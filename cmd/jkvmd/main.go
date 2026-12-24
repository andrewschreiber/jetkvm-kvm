// jkvmd: a JetKVM as a Mac's eye and hands, served on loopback HTTP.
//
// It holds ONE WebRTC session to the device, and only on demand: the device allows one session AND one
// login token (each login replaces it, web.go handleLogin), so a jkvmd that reconnected by itself threw
// a person's browser out and logged it out. It connects at the first request, and after the session
// ends (a browser took it, the device restarted) at the next one. The H.264 video track is
// decoded by ffmpeg into one PNG that is overwritten a few times a second; keyboard and absolute
// mouse go over the "rpc" data channel as the web UI sends them.
//
//	jkvmd -host 192.168.1.198 -password-file ~/.state/secrets/jetkvm-test.txt [-listen 127.0.0.1:8611]
//
//	GET  /frame.png[?fresh=1]      the latest frame; fresh=1 waits for one decoded after the request,
//	                               and wakes a dark screen first (wakeHost and a Shift tap; -autowake=false to stop)
//	GET  /state                    connection, frame size and age, the device's getVideoState
//	POST /key?k=cmd+space          one combo (cmd ctrl alt shift + a key name or one character)
//	POST /type                     the body as US-layout keystrokes
//	POST /type-file?path=P[&enter=1]  a file's text (one trailing newline dropped); never logged
//	POST /click?x=X&y=Y[&button=right][&double=1]   frame pixel coordinates
//	POST /move?x=X&y=Y
//	POST /scroll?dy=N              wheel steps (negative = up)
//	POST /rpc?method=M             the body is the JSON params; prints the device's response
//
// Needs ffmpeg on PATH (an app launch adds Homebrew). Binds loopback only: anything local can drive the target.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

var (
	host     = flag.String("host", "", "JetKVM address")
	pwFile   = flag.String("password-file", "", "file with the device password (local auth mode password)")
	listen   = flag.String("listen", "127.0.0.1:8611", "HTTP listen address (keep it loopback)")
	frameDir = flag.String("dir", "", "where frame.png is written (default: a temp dir)")
	fps      = flag.Float64("fps", 2, "frames per second written to frame.png")
	autoWake = flag.Bool("autowake", true, "on /frame.png?fresh=1 with no video signal, wake the host (USB remote wakeup, then a Shift tap) and wait up to 25 s")
)

type session struct {
	pc     *webrtc.PeerConnection
	dc     *webrtc.DataChannel
	ws     *websocket.Conn
	cancel context.CancelFunc
	nextID atomic.Int64
	mu     sync.Mutex
	wait   map[int64]chan json.RawMessage
	ssrc   atomic.Uint32
	done   chan struct{}
}

var (
	cur     atomic.Pointer[session]
	hidMu   sync.Mutex // one HID sequence at a time (a click must not interleave with typing)
	frameW  atomic.Int64
	frameH  atomic.Int64
	framePt string
	lastUse atomic.Int64 // when the last HTTP request came in (Unix ns)
)

func main() {
	// Launched as jkvmd.app (the macOS Local Network grant needs a signed bundle launched in the GUI
	// session, which passes no arguments): take the flags from ~/Library/Application Support/jkvmd/args.
	if len(os.Args) == 1 {
		if home, err := os.UserHomeDir(); err == nil {
			if b, err := os.ReadFile(filepath.Join(home, "Library", "Application Support", "jkvmd", "args")); err == nil {
				os.Args = append(os.Args, strings.Fields(string(b))...)
			}
		}
		if _, err := exec.LookPath("ffmpeg"); err != nil { // an app's PATH has no Homebrew
			os.Setenv("PATH", "/opt/homebrew/bin:/usr/local/bin:"+os.Getenv("PATH"))
		}
	}
	flag.Parse()
	if *host == "" {
		log.Fatal("jkvmd: -host is required")
	}
	if *frameDir == "" {
		d, err := os.MkdirTemp("", "jkvmd-")
		if err != nil {
			log.Fatal(err)
		}
		*frameDir = d
	}
	framePt = filepath.Join(*frameDir, "frame.png")
	go connectLoop()
	http.HandleFunc("/frame.png", hFrame)
	http.HandleFunc("/state", hState)
	http.HandleFunc("/key", post(hKey))
	http.HandleFunc("/type", post(hType))
	http.HandleFunc("/type-file", post(hTypeFile))
	http.HandleFunc("/click", post(hClick))
	http.HandleFunc("/move", post(hMove))
	http.HandleFunc("/scroll", post(hScroll))
	http.HandleFunc("/rpc", post(hRPC))
	log.Printf("jkvmd: %s -> http://%s (frames in %s)", *host, *listen, *frameDir)
	log.Fatal(http.ListenAndServe(*listen, onDemand(http.DefaultServeMux)))
}

// ---- the session --------------------------------------------------------------------------

// connectWait stays under the 5 s that reset-mac.sh and RigValet give GET /state.
const connectWait = 4 * time.Second

// onDemand notes the request, which lets connectLoop connect, and gives a missing session a moment to
// come up. The handlers report "not connected" themselves when it does not.
func onDemand(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastUse.Store(time.Now().UnixNano())
		for t0 := time.Now(); cur.Load() == nil && time.Since(t0) < connectWait; {
			time.Sleep(50 * time.Millisecond)
		}
		h.ServeHTTP(w, r)
	})
}

func waitForUse(since time.Time) {
	for lastUse.Load() <= since.UnixNano() {
		time.Sleep(100 * time.Millisecond)
	}
}

func connectLoop() {
	// Back off on failure, doubling to 2 min: the device answers HTTP 429 to repeated logins, and a
	// fixed short retry keeps it limited forever (2026-12-02).
	wait := 3 * time.Second
	ended := time.Now()
	for {
		waitForUse(ended)
		_ = os.Remove(framePt) // the last session's picture: never serve it as this one's
		s, err := connect()
		if err != nil {
			ended = time.Now()
			log.Printf("connect: %v (next try after %s, on a request)", err, wait)
			time.Sleep(wait)
			if wait *= 2; wait > 2*time.Minute {
				wait = 2 * time.Minute
			}
			continue
		}
		wait = 3 * time.Second
		cur.Store(s)
		<-s.done
		ended = time.Now()
		cur.CompareAndSwap(s, nil)
		s.close()
		log.Printf("session ended; the next request connects again")
	}
}

func (s *session) close() {
	s.cancel()
	_ = s.pc.Close()
	_ = s.ws.Close(websocket.StatusNormalClosure, "")
}

func login() (http.Header, error) {
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	base := "http://" + *host
	if *pwFile != "" {
		b, err := os.ReadFile(*pwFile)
		if err != nil {
			return nil, err
		}
		body, _ := json.Marshal(map[string]string{"password": strings.TrimRight(string(b), "\r\n")})
		resp, err := hc.Post(base+"/auth/login-local", "application/json", strings.NewReader(string(body)))
		if err != nil {
			return nil, fmt.Errorf("login: %w", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("login: HTTP %d", resp.StatusCode)
		}
	}
	u, _ := url.Parse(base)
	hdr := http.Header{}
	for _, c := range jar.Cookies(u) {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	return hdr, nil
}

func h264Only() *webrtc.MediaEngine {
	m := &webrtc.MediaEngine{}
	fb := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}
	for i, fmtp := range []string{
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640032",
		"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f",
	} {
		_ = m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: fmtp, RTCPFeedback: fb},
			PayloadType:        webrtc.PayloadType(102 + 2*i),
		}, webrtc.RTPCodecTypeVideo)
	}
	return m
}

func connect() (*session, error) {
	hdr, err := login()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
	defer dcancel()
	ws, _, err := websocket.Dial(dctx, "ws://"+*host+"/webrtc/signaling/client", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("signaling: %w", err)
	}
	ws.SetReadLimit(4 << 20)
	api := webrtc.NewAPI(webrtc.WithMediaEngine(h264Only()))
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		cancel()
		return nil, err
	}
	s := &session{pc: pc, ws: ws, cancel: cancel, wait: map[int64]chan json.RawMessage{}, done: make(chan struct{})}
	var once sync.Once
	end := func(why string) { once.Do(func() { log.Printf("end: %s", why); close(s.done) }) }

	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		s.close()
		return nil, err
	}
	dc, err := pc.CreateDataChannel("rpc", nil)
	if err != nil {
		s.close()
		return nil, err
	}
	s.dc = dc
	opened := make(chan struct{})
	dc.OnOpen(func() { close(opened) })
	dc.OnClose(func() { end("data channel closed") })
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var probe struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(m.Data, &probe) != nil {
			return
		}
		if probe.ID == nil {
			if probe.Method == "otherSessionConnected" {
				end("another session took the device")
			}
			return
		}
		s.mu.Lock()
		ch := s.wait[*probe.ID]
		delete(s.wait, *probe.ID)
		s.mu.Unlock()
		if ch != nil {
			ch <- m.Data
		}
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		log.Printf("peer: %s", st)
		if st == webrtc.PeerConnectionStateFailed || st == webrtc.PeerConnectionStateClosed || st == webrtc.PeerConnectionStateDisconnected {
			end("peer " + st.String())
		}
	})
	pc.OnTrack(func(t *webrtc.TrackRemote, r *webrtc.RTPReceiver) {
		log.Printf("track: %s ssrc=%d", t.Codec().MimeType, t.SSRC())
		s.ssrc.Store(uint32(t.SSRC()))
		go func() { // drain RTCP
			for {
				if _, _, err := r.ReadRTCP(); err != nil {
					return
				}
			}
		}()
		go s.decode(ctx, t)
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			_ = wsjson.Write(ctx, ws, map[string]any{"type": "new-ice-candidate", "data": c.ToJSON()})
		}
	})
	offer, err := pc.CreateOffer(nil)
	if err == nil {
		err = pc.SetLocalDescription(offer)
	}
	if err != nil {
		s.close()
		return nil, err
	}
	sdJSON, _ := json.Marshal(pc.LocalDescription())
	if err := wsjson.Write(ctx, ws, map[string]any{"type": "offer",
		"data": map[string]string{"sd": base64.StdEncoding.EncodeToString(sdJSON)}}); err != nil {
		s.close()
		return nil, err
	}
	go func() {
		for {
			var msg struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if err := wsjson.Read(ctx, ws, &msg); err != nil {
				end("signaling closed: " + err.Error())
				return
			}
			switch msg.Type {
			case "answer":
				var b64 string
				if json.Unmarshal(msg.Data, &b64) != nil {
					end("answer: not a string")
					return
				}
				raw, err := base64.StdEncoding.DecodeString(b64)
				var sd webrtc.SessionDescription
				if err == nil {
					err = json.Unmarshal(raw, &sd)
				}
				if err == nil {
					err = pc.SetRemoteDescription(sd)
				}
				if err != nil {
					end("answer: " + err.Error())
					return
				}
			case "new-ice-candidate":
				var c webrtc.ICECandidateInit
				if json.Unmarshal(msg.Data, &c) == nil && c.Candidate != "" {
					_ = pc.AddICECandidate(c)
				}
			}
		}
	}()
	select {
	case <-opened:
		log.Printf("connected to %s", *host)
		return s, nil
	case <-s.done:
		s.close()
		return nil, errors.New("ended before the data channel opened")
	case <-time.After(20 * time.Second):
		s.close()
		return nil, errors.New("data channel did not open in 20 s")
	}
}

// decode pipes the track's H.264 (Annex B) into ffmpeg, which overwrites frame.png.
func (s *session) decode(ctx context.Context, t *webrtc.TrackRemote) {
	args := []string{"-hide_banner", "-loglevel", "error", "-fflags", "nobuffer", "-flags", "low_delay"}
	if runtime.GOOS == "darwin" { // ffmpeg goes on in software by itself when VideoToolbox refuses
		args = append(args, "-hwaccel", "videotoolbox")
	}
	// A 1080p60 test clip on an M1 Max (2026-12-22), CPU per second of video: software decode with
	// ffmpeg's default PNG level 1.1 s, hardware 0.63 s, hardware with PNG level 1 0.16 s.
	args = append(args, "-f", "h264", "-i", "pipe:0", "-vf", fmt.Sprintf("fps=%g", *fps),
		"-compression_level", "1", "-f", "image2", "-update", "1", "-atomic_writing", "1", "-y", framePt)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	in, err := cmd.StdinPipe()
	if err != nil {
		log.Printf("ffmpeg: %v", err)
		return
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Printf("ffmpeg: %v", err)
		return
	}
	defer func() { in.Close(); _ = cmd.Wait() }()
	s.pli()
	go func() { // keyframes until the first frame lands, then a slow refresh
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			if _, err := os.Stat(framePt); err != nil || i%5 == 0 {
				s.pli()
			}
		}
	}()
	var depack codecs.H264Packet
	for {
		p, _, err := t.ReadRTP()
		if err != nil {
			return
		}
		b, err := depack.Unmarshal(p.Payload)
		if err != nil || len(b) == 0 {
			continue
		}
		if _, err := in.Write(b); err != nil {
			log.Printf("ffmpeg stdin: %v", err)
			return
		}
	}
}

func (s *session) pli() {
	if ssrc := s.ssrc.Load(); ssrc != 0 {
		_ = s.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
}

func (s *session) call(method string, params any) (json.RawMessage, error) {
	id := s.nextID.Add(1)
	ch := make(chan json.RawMessage, 1)
	s.mu.Lock()
	s.wait[id] = ch
	s.mu.Unlock()
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err := s.dc.SendText(string(req)); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		var e struct {
			Error *struct {
				Message string `json:"message"`
				Data    any    `json:"data"`
			} `json:"error"`
		}
		if json.Unmarshal(r, &e) == nil && e.Error != nil {
			return r, fmt.Errorf("%s: %s %v", method, e.Error.Message, e.Error.Data)
		}
		return r, nil
	case <-time.After(5 * time.Second):
		s.mu.Lock()
		delete(s.wait, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("%s: no response in 5 s", method)
	}
}

func rpc(method string, params any) (json.RawMessage, error) {
	s := cur.Load()
	if s == nil {
		return nil, errors.New("not connected to the JetKVM")
	}
	return s.call(method, params)
}

// ---- keyboard -----------------------------------------------------------------------------

const (
	modCtrl  = 0x01
	modShift = 0x02
	modAlt   = 0x04
	modCmd   = 0x08
)

var named = map[string]byte{
	"enter": 0x28, "return": 0x28, "esc": 0x29, "escape": 0x29, "backspace": 0x2a, "tab": 0x2b,
	"space": 0x2c, "capslock": 0x39, "delete": 0x4c, "home": 0x4a, "pageup": 0x4b, "end": 0x4d,
	"pagedown": 0x4e, "right": 0x4f, "left": 0x50, "down": 0x51, "up": 0x52,
	"f1": 0x3a, "f2": 0x3b, "f3": 0x3c, "f4": 0x3d, "f5": 0x3e, "f6": 0x3f, "f7": 0x40, "f8": 0x41,
	"f9": 0x42, "f10": 0x43, "f11": 0x44, "f12": 0x45,
}

// usage maps one US-layout character to (usage, needs shift).
func usage(r rune) (byte, bool, bool) {
	switch {
	case r >= 'a' && r <= 'z':
		return byte(0x04 + r - 'a'), false, true
	case r >= 'A' && r <= 'Z':
		return byte(0x04 + r - 'A'), true, true
	case r >= '1' && r <= '9':
		return byte(0x1e + r - '1'), false, true
	case r == '0':
		return 0x27, false, true
	}
	plain := map[rune]byte{'\n': 0x28, '\t': 0x2b, ' ': 0x2c, '-': 0x2d, '=': 0x2e, '[': 0x2f, ']': 0x30,
		'\\': 0x31, ';': 0x33, '\'': 0x34, '`': 0x35, ',': 0x36, '.': 0x37, '/': 0x38}
	if u, ok := plain[r]; ok {
		return u, false, true
	}
	shifted := map[rune]byte{'!': 0x1e, '@': 0x1f, '#': 0x20, '$': 0x21, '%': 0x22, '^': 0x23, '&': 0x24,
		'*': 0x25, '(': 0x26, ')': 0x27, '_': 0x2d, '+': 0x2e, '{': 0x2f, '}': 0x30, '|': 0x31, ':': 0x33,
		'"': 0x34, '~': 0x35, '<': 0x36, '>': 0x37, '?': 0x38}
	if u, ok := shifted[r]; ok {
		return u, true, true
	}
	return 0, false, false
}

func tap(mod byte, key byte) error {
	keys := []int{} // []int, not []byte: encoding/json writes a []byte as base64
	if key != 0 {
		keys = []int{int(key)}
	}
	if _, err := rpc("keyboardReport", map[string]any{"modifier": mod, "keys": keys}); err != nil {
		return err
	}
	time.Sleep(15 * time.Millisecond)
	_, err := rpc("keyboardReport", map[string]any{"modifier": 0, "keys": []int{}})
	time.Sleep(15 * time.Millisecond)
	return err
}

// parseCombo reads "cmd+shift+3", "enter", "cmd+Q" (an upper-case letter adds shift) or "cmd++".
func parseCombo(c string) (byte, byte, error) {
	if c == "" {
		return 0, 0, errors.New("k is required")
	}
	keyPart, modPart := c, ""
	if i := strings.LastIndex(c[:len(c)-1], "+"); i >= 0 {
		modPart, keyPart = c[:i], c[i+1:]
	}
	var mod byte
	if modPart != "" {
		for _, p := range strings.Split(strings.ToLower(modPart), "+") {
			switch p {
			case "cmd", "command", "gui", "win":
				mod |= modCmd
			case "ctrl", "control":
				mod |= modCtrl
			case "alt", "opt", "option":
				mod |= modAlt
			case "shift":
				mod |= modShift
			default:
				return 0, 0, fmt.Errorf("unknown modifier %q", p)
			}
		}
	}
	if u, ok := named[strings.ToLower(keyPart)]; ok {
		return mod, u, nil
	}
	if r := []rune(keyPart); len(r) == 1 {
		if u, sh, ok := usage(r[0]); ok {
			if sh {
				mod |= modShift
			}
			return mod, u, nil
		}
	}
	return 0, 0, fmt.Errorf("unknown key %q", keyPart)
}

func typeText(s string) error {
	for _, r := range s {
		if r == '\r' {
			continue
		}
		u, sh, ok := usage(r)
		if !ok {
			return fmt.Errorf("no US-layout key for %q", r)
		}
		var mod byte
		if sh {
			mod = modShift
		}
		if err := tap(mod, u); err != nil {
			return err
		}
	}
	return nil
}

// ---- mouse --------------------------------------------------------------------------------

func frameSize() (int, int, error) {
	if w, h := frameW.Load(), frameH.Load(); w > 0 && h > 0 {
		return int(w), int(h), nil
	}
	f, err := os.Open(framePt)
	if err != nil {
		return 0, 0, errors.New("no frame yet: the size is unknown")
	}
	defer f.Close()
	cfg, err := png.DecodeConfig(f)
	if err != nil {
		return 0, 0, err
	}
	frameW.Store(int64(cfg.Width))
	frameH.Store(int64(cfg.Height))
	return cfg.Width, cfg.Height, nil
}

func abs(x, y int, buttons uint8) error {
	w, h, err := frameSize()
	if err != nil {
		return err
	}
	hx := x * 32767 / max(w-1, 1)
	hy := y * 32767 / max(h-1, 1)
	_, err = rpc("absMouseReport", map[string]any{"x": min(max(hx, 0), 32767), "y": min(max(hy, 0), 32767), "buttons": buttons})
	return err
}

// ---- HTTP ---------------------------------------------------------------------------------

func post(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		hidMu.Lock()
		err := h(w, r)
		hidMu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprintln(w, "ok")
	}
}

// videoReady reports the device's getVideoState result.ready (false on any error).
func videoReady() bool {
	res, err := rpc("getVideoState", nil)
	if err != nil {
		return false
	}
	var v struct { // rpc returns the whole JSON-RPC envelope
		Result struct {
			Ready bool `json:"ready"`
		} `json:"result"`
	}
	return json.Unmarshal(res, &v) == nil && v.Result.Ready
}

// wake lights a dark screen. The stock wakeHost (USB remote wakeup) ends a full sleep, but it does nothing
// for a Mac that is awake with only its display off, and a pointer move is not reliable (2 of 3 failed): a
// locked Mac turns its display off after 30 s, so one that restarts on its own has no signal from then on
// (boldos-test1, 2026-12-24). A bare Shift lights it in about 1 s and types nothing. With our jkconsumer on
// the JetKVM wakeHost does too; a stock JetKVM has only the Shift.
func wake() {
	_, _ = rpc("wakeHost", nil)
	hidMu.Lock()
	defer hidMu.Unlock()
	_ = tap(modShift, 0)
}

func hFrame(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("fresh") == "1" {
		t0 := time.Now()
		wait := 6 * time.Second
		// No HDMI signal = the Mac sleeps or only its display does: wake() handles both. Retry it every
		// 5 s within the longer wait.
		// The first frames after the signal returns can still show the pre-sleep screen, so a woken
		// request takes only a frame from 1.5 s after the device reports video ready.
		waking, woke := false, time.Time{}
		if *autoWake && cur.Load() != nil && !videoReady() {
			log.Printf("frame: no video signal, waking the host")
			wake()
			waking, woke, wait = true, time.Now(), 25*time.Second
		}
		if s := cur.Load(); s != nil {
			s.pli()
		}
		deadline := time.Now().Add(wait)
		for {
			st, err := os.Stat(framePt)
			if !waking && err == nil && st.ModTime().After(t0.Add(300*time.Millisecond)) {
				break
			}
			if time.Now().After(deadline) {
				http.Error(w, fmt.Sprintf("no fresh frame in %s (video stalled or no signal)", wait), http.StatusGatewayTimeout)
				return
			}
			if waking {
				if videoReady() {
					waking, t0 = false, time.Now().Add(1500*time.Millisecond)
					if s := cur.Load(); s != nil {
						s.pli()
					}
				} else if time.Since(woke) > 5*time.Second {
					wake()
					woke = time.Now()
				}
				time.Sleep(400 * time.Millisecond)
				continue
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	b, err := os.ReadFile(framePt)
	if err != nil {
		http.Error(w, "no frame yet", http.StatusServiceUnavailable)
		return
	}
	if cfg, err := png.DecodeConfig(strings.NewReader(string(b))); err == nil {
		frameW.Store(int64(cfg.Width))
		frameH.Store(int64(cfg.Height))
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(b)
}

func hState(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{"host": *host, "connected": cur.Load() != nil, "frame": framePt}
	if st, err := os.Stat(framePt); err == nil {
		out["frameAgeSec"] = time.Since(st.ModTime()).Seconds()
	}
	if fw, fh, err := frameSize(); err == nil {
		out["width"], out["height"] = fw, fh
	}
	if v, err := rpc("getVideoState", nil); err == nil {
		out["video"] = json.RawMessage(v)
	} else {
		out["videoError"] = err.Error()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func hKey(_ http.ResponseWriter, r *http.Request) error {
	mod, key, err := parseCombo(r.URL.Query().Get("k"))
	if err != nil {
		return err
	}
	return tap(mod, key)
}

func hType(_ http.ResponseWriter, r *http.Request) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return err
	}
	return typeText(string(b))
}

func hTypeFile(_ http.ResponseWriter, r *http.Request) error {
	b, err := os.ReadFile(r.URL.Query().Get("path"))
	if err != nil {
		return errors.New("cannot read the file") // no path or content in the error
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if err := typeText(s); err != nil {
		return errors.New("typing failed (a character has no US-layout key, or the device did not answer)")
	}
	if r.URL.Query().Get("enter") == "1" {
		return tap(0, named["enter"])
	}
	return nil
}

func xy(r *http.Request) (int, int, error) {
	x, err1 := strconv.Atoi(r.URL.Query().Get("x"))
	y, err2 := strconv.Atoi(r.URL.Query().Get("y"))
	if err1 != nil || err2 != nil {
		return 0, 0, errors.New("x and y (frame pixels) are required")
	}
	return x, y, nil
}

func hClick(_ http.ResponseWriter, r *http.Request) error {
	x, y, err := xy(r)
	if err != nil {
		return err
	}
	var b uint8 = 1
	if r.URL.Query().Get("button") == "right" {
		b = 2
	}
	// A human-like approach: macOS ignores a press that lands at once on some protected controls (the
	// local-network alert, mes-m6 2026-12-05: a 60/40 ms click failed, this one allowed it).
	for _, d := range [][2]int{{-300, -200}, {-20, -10}, {0, 0}} {
		if err := abs(x+d[0], y+d[1], 0); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	n := 1
	if r.URL.Query().Get("double") == "1" {
		n = 2
	}
	for i := 0; i < n; i++ {
		if err := abs(x, y, b); err != nil {
			return err
		}
		time.Sleep(150 * time.Millisecond)
		if err := abs(x, y, 0); err != nil {
			return err
		}
		time.Sleep(60 * time.Millisecond)
	}
	return nil
}

func hMove(_ http.ResponseWriter, r *http.Request) error {
	x, y, err := xy(r)
	if err != nil {
		return err
	}
	return abs(x, y, 0)
}

func hScroll(_ http.ResponseWriter, r *http.Request) error {
	dy, err := strconv.Atoi(r.URL.Query().Get("dy"))
	if err != nil {
		return errors.New("dy is required")
	}
	step := int8(1)
	if dy < 0 {
		step, dy = -1, -dy
	}
	for i := 0; i < dy; i++ {
		if _, err := rpc("wheelReport", map[string]any{"wheelY": step, "wheelX": 0}); err != nil {
			return err
		}
		time.Sleep(30 * time.Millisecond)
	}
	return nil
}

func hRPC(w http.ResponseWriter, r *http.Request) error {
	var params any = map[string]any{}
	if b, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10)); len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &params); err != nil {
			return fmt.Errorf("params: %w", err)
		}
	}
	res, err := rpc(r.URL.Query().Get("method"), params)
	if err != nil {
		return err
	}
	_, _ = w.Write(append(res, '\n'))
	return nil
}
