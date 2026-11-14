// jkrpc: call a JetKVM's JSON-RPC from a terminal.
//
// It logs in over HTTP, opens the local WebRTC signaling websocket, creates the
// "rpc" data channel the web UI uses, sends one JSON-RPC request and prints the
// response. Use it for settings that are reachable only through the RPC channel
// (Developer Mode, the SSH key, and so on).
//
//	JKVM_PASSWORD=... go run ./cmd/jkrpc -host 192.168.1.198 getDevModeState
//	go run ./cmd/jkrpc -host ... setDevModeState '{"enabled":true}'
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/webrtc/v4"
)

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "jkrpc: "+format+"\n", a...)
	os.Exit(1)
}

func main() {
	host := flag.String("host", "", "JetKVM address")
	timeout := flag.Duration("timeout", 20*time.Second, "overall timeout")
	flag.Parse()
	if *host == "" || flag.NArg() < 1 {
		die("usage: jkrpc -host H method [json-params]")
	}
	method := flag.Arg(0)
	params := json.RawMessage(`{}`)
	if flag.NArg() > 1 {
		params = json.RawMessage(flag.Arg(1))
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	base := "http://" + *host
	if pw := os.Getenv("JKVM_PASSWORD"); pw != "" {
		body, _ := json.Marshal(map[string]string{"password": pw})
		resp, err := hc.Post(base+"/auth/login-local", "application/json", strings.NewReader(string(body)))
		if err != nil {
			die("login: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			die("login: HTTP %d", resp.StatusCode)
		}
	}

	u, _ := url.Parse(base)
	hdr := http.Header{}
	for _, c := range jar.Cookies(u) {
		hdr.Add("Cookie", c.Name+"="+c.Value)
	}
	ws, _, err := websocket.Dial(ctx, "ws://"+*host+"/webrtc/signaling/client", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		die("signaling: %v", err)
	}
	defer ws.Close(websocket.StatusNormalClosure, "")

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		die("peer: %v", err)
	}
	defer pc.Close()
	// The device adds a video track to its answer; offer to receive one.
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		die("transceiver: %v", err)
	}
	dc, err := pc.CreateDataChannel("rpc", nil)
	if err != nil {
		die("datachannel: %v", err)
	}
	result := make(chan []byte, 1)
	dc.OnOpen(func() {
		req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err := dc.SendText(string(req)); err != nil {
			die("send: %v", err)
		}
	})
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		var probe struct {
			ID any `json:"id"`
		}
		if json.Unmarshal(m.Data, &probe) == nil && probe.ID != nil {
			result <- m.Data
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c != nil {
			_ = wsjson.Write(ctx, ws, map[string]any{"type": "new-ice-candidate", "data": c.ToJSON()})
		}
	})

	offer, err := pc.CreateOffer(nil)
	if err != nil {
		die("offer: %v", err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		die("local desc: %v", err)
	}
	sdJSON, _ := json.Marshal(pc.LocalDescription())
	if err := wsjson.Write(ctx, ws, map[string]any{"type": "offer",
		"data": map[string]string{"sd": base64.StdEncoding.EncodeToString(sdJSON)}}); err != nil {
		die("send offer: %v", err)
	}

	go func() {
		for {
			var msg struct {
				Type string          `json:"type"`
				Data json.RawMessage `json:"data"`
			}
			if err := wsjson.Read(ctx, ws, &msg); err != nil {
				return
			}
			switch msg.Type {
			case "answer":
				var b64 string
				if json.Unmarshal(msg.Data, &b64) != nil {
					die("answer: not a string")
				}
				raw, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					die("answer: %v", err)
				}
				var sd webrtc.SessionDescription
				if err := json.Unmarshal(raw, &sd); err != nil {
					die("answer: %v", err)
				}
				if err := pc.SetRemoteDescription(sd); err != nil {
					die("remote desc: %v", err)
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
	case r := <-result:
		fmt.Println(string(r))
	case <-ctx.Done():
		die("timed out waiting for the RPC response")
	}
}
