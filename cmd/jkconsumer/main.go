// jkconsumer: real volume keys for the host Mac through the JetKVM.
//
// RigValet's walker mutes the target first (16 Volume Down taps), so Setup Assistant and VoiceOver
// do not speak in the room. The JetKVM keyboard sends those as KEYBOARD-page usages (0x81), and
// macOS ignores them from this device: on mes-m6 (macOS 27.0, 2026-12-06) three of them left
// `output volume:71`. macOS takes volume from the CONSUMER page (0xE9/0xEA/0xE2), and the JetKVM
// has no consumer-control function. This tool adds one (its own HID function, one IN endpoint),
// keeps it linked when the JetKVM app reconfigures the gadget, and presses keys on request:
//
//	jkconsumer serve [-listen 127.0.0.1:8612]   # foreground; reach it with ssh -L from the helper
//	  POST /press?key=voldown|volup|mute|wake[&n=16&gap_ms=300]  -> "ok pressed N"
//	  GET  /state                                           -> linked, device, UDC state
//	jkconsumer press voldown [n]                # one-shot on the device
//	jkconsumer down                             # remove the function
//
// Boot: /userdata/init.d/S06jkconsumer starts `serve` in the background, so it survives the
// JetKVM's reboots (it is bus-powered from the Mac and reboots when the Mac restarts).
//
//	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -o jkconsumer ./cmd/jkconsumer
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	gadget = "/sys/kernel/config/usb_gadget/jetkvm"
	fn     = "hid.consumer"
)

// One byte, one bit per key: press = the bit, release = 0. Bit 0 is not ours to choose: the stock app's
// wakeHost (the web UI's wake button) writes 1 then 0 to the fixed path /dev/hidg3, which this function
// holds. As System Wake Up that also lights the display of a Mac that is awake; the app's own wake
// function is a vendor usage, which only ends a full sleep.
var reportDesc = []byte{
	0x05, 0x0C, // Usage Page (Consumer)
	0x09, 0x01, // Usage (Consumer Control)
	0xA1, 0x01, // Collection (Application)
	0x15, 0x00, //   Logical Minimum (0)
	0x25, 0x01, //   Logical Maximum (1)
	0x75, 0x01, //   Report Size (1)
	0x05, 0x01, //   Usage Page (Generic Desktop)
	0x09, 0x83, //   Usage (System Wake Up)
	0x95, 0x01, //   Report Count (1)
	0x81, 0x02, //   Input (Data, Variable, Absolute)
	0x05, 0x0C, //   Usage Page (Consumer)
	0x09, 0xE2, //   Usage (Mute)
	0x09, 0xE9, //   Usage (Volume Increment)
	0x09, 0xEA, //   Usage (Volume Decrement)
	0x95, 0x03, //   Report Count (3)
	0x81, 0x02, //   Input (Data, Variable, Absolute)
	0x95, 0x04, //   Report Count (4)
	0x81, 0x03, //   Input (Constant): padding
	0xC0, // End Collection
}

var keys = map[string]byte{"wake": 1 << 0, "mute": 1 << 1, "volup": 1 << 2, "voldown": 1 << 3}

var mu sync.Mutex // one writer, one (re)link at a time

func write(p, v string) error { return os.WriteFile(p, []byte(v), 0644) }
func read(p string) string    { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }

func configDir() (string, error) {
	m, _ := filepath.Glob(filepath.Join(gadget, "configs", "*.*"))
	if len(m) == 0 {
		return "", errors.New("no gadget config")
	}
	return m[0], nil
}

func linked() bool {
	c, err := configDir()
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(c, fn))
	return err == nil
}

func udcName() string {
	if u := read(filepath.Join(gadget, "UDC")); u != "" {
		return u
	}
	m, _ := filepath.Glob("/sys/class/udc/*")
	if len(m) == 0 {
		return ""
	}
	return filepath.Base(m[0])
}

func rebind() error {
	udc := udcName()
	if udc == "" {
		return errors.New("no UDC")
	}
	// Unbind, and SEE it unbound: binding a still-bound gadget is EBUSY (seen 2026-12-06 at serve start).
	for i := 0; i < 10 && read(filepath.Join(gadget, "UDC")) != ""; i++ {
		_ = write(filepath.Join(gadget, "UDC"), "\n")
		time.Sleep(200 * time.Millisecond)
	}
	var err error
	for i := 0; i < 6; i++ {
		time.Sleep(300 * time.Millisecond)
		if err = write(filepath.Join(gadget, "UDC"), udc); err == nil {
			return nil
		}
		// EBUSY while the gadget reads bound: the JetKVM app saw the unbind and bound it again
		// itself (about 1 in 2 tries on 2026-12-06), with every linked function, ours included.
		if read(filepath.Join(gadget, "UDC")) == udc {
			return nil
		}
	}
	return err
}

func link() error {
	f := filepath.Join(gadget, "functions", fn)
	if _, err := configDir(); err != nil {
		return errors.New("the JetKVM app has not built its gadget yet (boot): waiting")
	}
	if _, err := os.Stat(f); err != nil {
		if err := os.Mkdir(f, 0755); err != nil {
			// f_hid has 4 minors (HIDG_MINORS) and the JetKVM uses all 4. The relative mouse
			// (hid.usb2) is the one the walker never uses: with it OFF in the app (setUsbDevices
			// relative_mouse:false) its folder is unlinked and the app does not touch it
			// (config_tx.go DisableGadgetItemConfig), so removing the folder frees a minor.
			// Turning the relative mouse back on needs `jkconsumer down` first.
			c, _ := configDir()
			if _, lerr := os.Lstat(filepath.Join(c, "hid.usb2")); lerr == nil {
				return fmt.Errorf("mkdir %s: %v; all 4 HID minors in use and the relative mouse is on: turn it off (setUsbDevices relative_mouse:false)", f, err)
			}
			if rerr := os.Remove(filepath.Join(gadget, "functions", "hid.usb2")); rerr != nil {
				return fmt.Errorf("mkdir %s: %v; freeing hid.usb2 failed: %v", f, err, rerr)
			}
			log.Printf("freed the relative mouse's HID minor (hid.usb2 removed; the app recreates it only when relative_mouse is turned on)")
			if err := os.Mkdir(f, 0755); err != nil {
				return fmt.Errorf("mkdir %s: %w", f, err)
			}
		}
		for k, v := range map[string]string{"protocol": "0", "subclass": "0", "report_length": "1", "no_out_endpoint": "1"} {
			if err := write(filepath.Join(f, k), v); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		}
		if err := os.WriteFile(filepath.Join(f, "report_desc"), reportDesc, 0644); err != nil {
			return fmt.Errorf("report_desc: %w", err)
		}
		// A write to a suspended bus sends a USB remote wakeup first. Also load-bearing for the stock app:
		// its wakeHost writes the fixed path /dev/hidg3, which this function holds (2026-12-07 report).
		if err := write(filepath.Join(f, "wakeup_on_write"), "1"); err != nil {
			log.Printf("wakeup_on_write: %v (kernel without it: no wake from this function)", err)
		}
	}
	c, err := configDir()
	if err != nil {
		return err
	}
	if !linked() {
		if err := os.Symlink(f, filepath.Join(c, fn)); err != nil {
			return fmt.Errorf("link: %w", err)
		}
	}
	if err := rebind(); err != nil {
		// Never leave the gadget unbound: the keyboard and mouse go with it.
		_ = os.Remove(filepath.Join(c, fn))
		if err2 := rebind(); err2 != nil {
			return fmt.Errorf("bind with %s: %v; rebinding without it ALSO failed: %v (reboot the JetKVM)", fn, err, err2)
		}
		return fmt.Errorf("bind with %s failed (%v): removed, keyboard and mouse rebound (no endpoint left? turn off audio or serial)", fn, err)
	}
	return nil
}

func unlink() error {
	if c, err := configDir(); err == nil && linked() {
		if err := os.Remove(filepath.Join(c, fn)); err != nil {
			return err
		}
		if err := rebind(); err != nil {
			return err
		}
	}
	_ = os.Remove(filepath.Join(gadget, "functions", fn))
	return nil
}

// device finds the /dev/hidgN of our function from its major:minor.
func device() (string, error) {
	mm := read(filepath.Join(gadget, "functions", fn, "dev"))
	parts := strings.Split(mm, ":")
	if len(parts) != 2 {
		return "", errors.New("function has no device yet")
	}
	return "/dev/hidg" + parts[1], nil
}

func press(key string, n int, gap time.Duration) (int, error) {
	bit, ok := keys[key]
	if !ok {
		return 0, fmt.Errorf("unknown key %q (voldown, volup, mute, wake)", key)
	}
	mu.Lock()
	defer mu.Unlock()
	if !linked() {
		if err := link(); err != nil {
			return 0, err
		}
		time.Sleep(1500 * time.Millisecond) // the host enumerates the new interface
	}
	if s := read("/sys/class/udc/" + udcName() + "/state"); s != "configured" {
		return 0, fmt.Errorf("host has not configured the gadget (udc state %q)", s)
	}
	dev, err := device()
	if err != nil {
		return 0, err
	}
	f, err := os.OpenFile(dev, os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	done := 0
	for i := 0; i < n; i++ {
		if _, err := f.Write([]byte{bit}); err != nil {
			return done, fmt.Errorf("press %d: %w", i+1, err)
		}
		time.Sleep(40 * time.Millisecond)
		if _, err := f.Write([]byte{0}); err != nil {
			return done, fmt.Errorf("release %d: %w", i+1, err)
		}
		done++
		if i < n-1 {
			time.Sleep(gap)
		}
	}
	return done, nil
}

// keyboardDev is the JetKVM's own boot keyboard (hid.usb0: protocol 1, 8-byte reports, no report ID).
const keyboardDev = "/dev/hidg0"

// typeKeys writes each (modifier, usage) as a key-down report and then an all-up report, with
// the timing kept HERE on the device. Over jkvmd each report is its own WebRTC message, and a
// late all-up leaves the key held long enough for macOS key repeat ('tail' arrived as 'taillllll'
// on the m6, 2026-12-17). Every pair ends all-up, so the app's own held state is never left down.
func typeKeys(pairs [][2]byte, hold, gap time.Duration) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	if s := read("/sys/class/udc/" + udcName() + "/state"); s != "configured" {
		return 0, fmt.Errorf("host has not configured the gadget (udc state %q)", s)
	}
	f, err := os.OpenFile(keyboardDev, os.O_WRONLY, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	up := make([]byte, 8)
	for i, p := range pairs {
		if _, err := f.Write([]byte{p[0], 0, p[1], 0, 0, 0, 0, 0}); err != nil {
			return i, fmt.Errorf("key %d down: %w", i+1, err)
		}
		time.Sleep(hold)
		if _, err := f.Write(up); err != nil {
			return i, fmt.Errorf("key %d up: %w", i+1, err)
		}
		time.Sleep(gap)
	}
	return len(pairs), nil
}

// parsePairs reads "mod usage" lines (decimal), one key per line; at most 4096.
func parsePairs(body string) ([][2]byte, error) {
	var out [][2]byte
	for i, l := range strings.Split(strings.TrimSpace(body), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		f := strings.Fields(l)
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want \"mod usage\"", i+1)
		}
		m, err1 := strconv.Atoi(f[0])
		u, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil || m < 0 || m > 255 || u <= 0 || u > 255 {
			return nil, fmt.Errorf("line %d: not a modifier and a usage", i+1)
		}
		out = append(out, [2]byte{byte(m), byte(u)})
		if len(out) > 4096 {
			return nil, errors.New("more than 4096 keys")
		}
	}
	return out, nil
}

// textPairs maps US-layout text to (modifier, usage) pairs, as jkvmd's usage(). '\r' is dropped.
func textPairs(t string) ([][2]byte, error) {
	plain := map[rune]byte{'\n': 0x28, '\t': 0x2b, ' ': 0x2c, '-': 0x2d, '=': 0x2e, '[': 0x2f, ']': 0x30,
		'\\': 0x31, ';': 0x33, '\'': 0x34, '`': 0x35, ',': 0x36, '.': 0x37, '/': 0x38}
	shifted := map[rune]byte{'!': 0x1e, '@': 0x1f, '#': 0x20, '$': 0x21, '%': 0x22, '^': 0x23, '&': 0x24,
		'*': 0x25, '(': 0x26, ')': 0x27, '_': 0x2d, '+': 0x2e, '{': 0x2f, '}': 0x30, '|': 0x31, ':': 0x33,
		'"': 0x34, '~': 0x35, '<': 0x36, '>': 0x37, '?': 0x38}
	var out [][2]byte
	for i, r := range t {
		switch {
		case r == '\r':
			continue
		case r >= 'a' && r <= 'z':
			out = append(out, [2]byte{0, byte(0x04 + r - 'a')})
		case r >= 'A' && r <= 'Z':
			out = append(out, [2]byte{0x02, byte(0x04 + r - 'A')})
		case r >= '1' && r <= '9':
			out = append(out, [2]byte{0, byte(0x1e + r - '1')})
		case r == '0':
			out = append(out, [2]byte{0, 0x27})
		default:
			if u, ok := plain[r]; ok {
				out = append(out, [2]byte{0, u})
			} else if u, ok := shifted[r]; ok {
				out = append(out, [2]byte{0x02, u})
			} else {
				return nil, fmt.Errorf("character %d has no US-layout key", i+1) // never the character: it may be a secret
			}
		}
		if len(out) > 4096 {
			return nil, errors.New("more than 4096 keys")
		}
	}
	return out, nil
}

func serve(addr string) {
	mu.Lock()
	if err := link(); err != nil {
		log.Printf("link: %v", err)
	}
	mu.Unlock()
	go func() { // watchdog: the JetKVM app drops unknown functions when it reconfigures the gadget
		for range time.Tick(5 * time.Second) {
			mu.Lock()
			if !linked() {
				log.Printf("watchdog: %s removed (app reconfigured the gadget); re-adding", fn)
				if err := link(); err != nil {
					log.Printf("watchdog: %v", err)
				}
			}
			mu.Unlock()
		}
	}()
	http.HandleFunc("/press", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if n <= 0 {
			n = 1
		}
		if n > 32 {
			n = 32
		}
		gap, _ := strconv.Atoi(r.URL.Query().Get("gap_ms"))
		if gap <= 0 {
			gap = 300
		}
		k := r.URL.Query().Get("key")
		got, err := press(k, n, time.Duration(gap)*time.Millisecond)
		if err != nil {
			log.Printf("press %s x%d: %d then %v", k, n, got, err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprintf(w, "ok pressed %d\n", got)
	})
	// POST /keys?hold_ms=20&gap_ms=20, body "mod usage" per line: typed text, keys never logged.
	http.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		ms := func(k string, def int) time.Duration {
			v, err := strconv.Atoi(r.URL.Query().Get(k))
			if err != nil || v < 5 || v > 500 {
				v = def
			}
			return time.Duration(v) * time.Millisecond
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairs, err := parsePairs(string(b))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got, err := typeKeys(pairs, ms("hold_ms", 20), ms("gap_ms", 20))
		if err != nil {
			log.Printf("keys: %d of %d then %v", got, len(pairs), err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprintf(w, "ok typed %d\n", got)
	})
	// POST /type?enter=1, body text (US layout): the same device-side timing as /keys. Secrets
	// come here (reset-mac.sh typefile): nothing of the body is ever logged or echoed.
	http.HandleFunc("/type", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST", http.StatusMethodNotAllowed)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 16<<10))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pairs, err := textPairs(string(b))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("enter") == "1" {
			pairs = append(pairs, [2]byte{0, 0x28})
		}
		got, err := typeKeys(pairs, 20*time.Millisecond, 20*time.Millisecond)
		if err != nil {
			log.Printf("type: %d of %d then %v", got, len(pairs), err)
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprintf(w, "ok typed %d\n", got)
	})
	http.HandleFunc("/state", func(w http.ResponseWriter, r *http.Request) {
		dev, _ := device()
		fmt.Fprintf(w, "{\"linked\":%v,\"device\":%q,\"udc\":%q}\n", linked(), dev, read("/sys/class/udc/"+udcName()+"/state"))
	})
	log.Printf("serving %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: jkconsumer serve [-listen addr] | press voldown|volup|mute|wake [n] | down")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		addr := fs.String("listen", "127.0.0.1:8612", "HTTP address (loopback: reach it with ssh -L)")
		_ = fs.Parse(os.Args[2:])
		serve(*addr)
	case "press":
		n := 1
		if len(os.Args) > 3 {
			n, _ = strconv.Atoi(os.Args[3])
		}
		got, err := press(os.Args[2], n, 300*time.Millisecond)
		if err != nil {
			log.Fatalf("press: %d then %v", got, err)
		}
		fmt.Printf("ok pressed %d\n", got)
	case "down":
		if err := unlink(); err != nil {
			log.Fatal(err)
		}
	default:
		os.Exit(2)
	}
}
