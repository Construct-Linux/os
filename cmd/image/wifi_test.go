package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/Construct-Linux/os/internal/qemu"
)

// evalGuest is a machine whose commands, and the JavaScript its shell is asked to run, the test
// answers: ssh is this test binary run again (TestFakeProcess), as for fakeVM, and each call reaches
// answer with the JavaScript an Eval sends on stdin decoded; QMP is a socket that takes every
// command and keeps the keys sent, and has no screen to dump. Scenarios that read the session run
// on it without a VM, in a synctest bubble, whose clock moves only while they sleep.
type evalGuest struct {
	g *guest
	v *qemu.VM
	// answer is given a shell command and, for the shell's Eval, its JavaScript ("" for any other
	// command); it answers what the command prints and its exit status.
	answer func(script, js string) (string, int)
	mu     sync.Mutex
	keys   [][]string
}

func newEvalGuest(t *testing.T, answer func(script, js string) (string, int)) *evalGuest {
	t.Helper()
	e := &evalGuest{g: &guest{cid: 3}, answer: answer}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	ssh := "#!/bin/sh\nFAKE_AS=ssh exec \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o755); err != nil {
		t.Fatal(err)
	}
	machine, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(bin, "qmp")
	monitor, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	e.v = qemu.Attach(sock, 3)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_MACHINE", machine.Addr().String())
	t.Setenv("FAKE_EXE", exe)
	var wg sync.WaitGroup
	for _, l := range []net.Listener{machine, monitor} {
		wg.Go(func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				wg.Go(func() {
					defer c.Close()
					if l == machine {
						e.serveSSH(c)
					} else {
						e.serveQMP(c)
					}
				})
			}
		})
	}
	t.Cleanup(func() {
		_ = machine.Close()
		_ = monitor.Close()
		wg.Wait()
	})
	return e
}

func (e *evalGuest) serveSSH(c net.Conn) {
	var call fakeCall
	if json.NewDecoder(c).Decode(&call) != nil || len(call.SSH) == 0 {
		return
	}
	script, js := call.SSH[len(call.SSH)-1], ""
	if script == evalScript {
		_, b64, _ := strings.Cut(call.Stdin, "base64_decode('")
		b64, _, _ = strings.Cut(b64, "')")
		raw, _ := base64.StdEncoding.DecodeString(b64)
		js = string(raw)
	}
	e.mu.Lock()
	out, code := e.answer(script, js)
	e.mu.Unlock()
	_ = json.NewEncoder(c).Encode(fakeReply{Stdout: out, Code: code})
}

func (e *evalGuest) serveQMP(c net.Conn) {
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	_ = enc.Encode(map[string]any{"QMP": map[string]any{}})
	for {
		var cmd struct {
			Execute   string `json:"execute"`
			Arguments struct {
				Keys []struct{ Data string } `json:"keys"`
			} `json:"arguments"`
		}
		if dec.Decode(&cmd) != nil {
			return
		}
		switch cmd.Execute {
		case "screendump":
			_ = enc.Encode(map[string]any{"error": map[string]any{"desc": "no screen"}})
			continue
		case "send-key":
			var keys []string
			for _, k := range cmd.Arguments.Keys {
				keys = append(keys, k.Data)
			}
			e.mu.Lock()
			e.keys = append(e.keys, keys)
			e.mu.Unlock()
		}
		_ = enc.Encode(map[string]any{"return": map[string]any{}})
	}
}

// evalReturns is what gdbus prints for the shell's Eval of an evalJSON body that returned v.
func evalReturns(v any) string {
	inner, _ := json.Marshal(v)
	return evalPrints(string(inner))
}

// evalPrints is what gdbus prints for an Eval whose value, before JSON.stringify, is the string s.
func evalPrints(s string) string {
	raw, _ := json.Marshal(s)
	return "(true, '" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(string(raw)) + "')\n"
}

// wifiAnswers is a session whose Wi-Fi radios come up, whose scan sees, at each ask, the networks
// seen gives, and whose shell measures the Wi-Fi menu as menu (raw JSON, or "" for an error).
type wifiAnswers struct {
	setup    string
	scans    int
	seen     func(scan int) int
	menu     string
	settings bool
}

func (w *wifiAnswers) answer(script, js string) (string, int) {
	switch {
	case strings.Contains(script, "modprobe mac80211_hwsim"):
		w.setup = script
		return "", 0
	case strings.Contains(script, "device wifi list ifname wlan0"):
		w.scans++
		var b strings.Builder
		for i := range w.seen(w.scans) {
			fmt.Fprintf(&b, "Harness network %d\n", i+1)
		}
		return b.String(), 0
	case strings.Contains(js, "NetworkItem"):
		if w.menu == "" {
			return "(false, 'TypeError: t is undefined')\n", 0
		}
		return evalPrints(w.menu), 0
	case strings.Contains(js, "gnome-control-center"):
		w.settings = true
	case strings.Contains(js, "request_quit"):
		w.settings = false
	case strings.Contains(js, "get_windows().length"):
		if w.settings {
			return evalReturns(1), 0
		}
		return evalReturns(0), 0
	}
	return evalPrints("true"), 0
}

// The Wi-Fi scenario puts a dozen networks in the air, one radio more for the machine's own, and
// waits up to a minute, asking every 3 s, for the machine to see them all; the shell's menu of them
// passes only when the toggle, its menu and the submenu are open and mapped, lists networks, and
// fits on the screen, its top at 0 or below and its bottom at the stage's or above.
func TestWifiScenario(t *testing.T) {
	const whole = `{"toggle":true,"open":true,"mapped":true,"submenu":true,"items":8,"y":0,"h":800,"stage":800}`
	all := func(int) int { return wifiAPs }
	// from is n networks seen until the ask at, and all of them from then on.
	from := func(at, n int) func(int) int {
		return func(scan int) int {
			if scan >= at {
				return wifiAPs
			}
			return n
		}
	}
	run := func(t *testing.T, w *wifiAnswers) *report {
		t.Helper()
		e := newEvalGuest(t, w.answer)
		r := &report{dir: t.TempDir()}
		synctest.Test(t, func(t *testing.T) {
			r.wifi(e.g, &lf{r: r, v: e.v, g: e.g})
		})
		return r
	}
	check := func(t *testing.T, r *report, name string) result {
		t.Helper()
		x, ok := checkOf(r, name)
		if !ok {
			t.Fatalf("no %q check: %+v", name, r.results)
		}
		return x
	}

	t.Run("radios", func(t *testing.T) {
		w := &wifiAnswers{seen: all, menu: whole}
		r := run(t, w)
		if !strings.Contains(w.setup, fmt.Sprintf("radios=%d", wifiAPs+1)) || !strings.Contains(w.setup, fmt.Sprintf("seq 1 %d", wifiAPs)) {
			t.Errorf("the radios set up by\n%s\nwant %d, the access points %d", w.setup, wifiAPs+1, wifiAPs)
		}
		if x := check(t, r, "wifi access points"); !x.ok {
			t.Errorf("radios that came up failed: %s", x.detail)
		}
	})
	t.Run("no radios", func(t *testing.T) {
		w := &wifiAnswers{seen: all, menu: whole}
		e := newEvalGuest(t, func(script, js string) (string, int) {
			if strings.Contains(script, "modprobe mac80211_hwsim") {
				return "modprobe: FATAL: Module mac80211_hwsim not found", 1
			}
			return w.answer(script, js)
		})
		r := &report{dir: t.TempDir()}
		synctest.Test(t, func(t *testing.T) { r.wifi(e.g, &lf{r: r, v: e.v, g: e.g}) })
		if x := check(t, r, "wifi access points"); x.ok || !strings.Contains(x.detail, "mac80211_hwsim not found") {
			t.Errorf("radios that did not come up: %+v", x)
		}
		if len(r.results) != 1 || w.scans != 0 {
			t.Errorf("without its radios the scenario went on: %d scans, %+v", w.scans, r.results)
		}
	})
	t.Run("scan", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			seen  func(int) int
			ok    bool
			scans int
		}{
			// All of them at the fourth ask, 9 s in.
			{"seen late", from(4, 3), true, 4},
			// One short until the minute is up: an ask each 3 s and a last one at its end. A scan that
			// came true by the 50th ask is one that did not wait between asks.
			{"one short", from(50, wifiAPs-1), false, 21},
		} {
			t.Run(c.name, func(t *testing.T) {
				w := &wifiAnswers{seen: c.seen, menu: whole}
				x := check(t, run(t, w), "wifi scan")
				if x.ok != c.ok || w.scans != c.scans {
					t.Errorf("%d scans, %+v; want %d, ok %v", w.scans, x, c.scans, c.ok)
				}
			})
		}
	})
	t.Run("menu", func(t *testing.T) {
		for menu, ok := range map[string]bool{
			whole: true,
			"":    false,
			// Decoded but for the field that would not, which stays 0.
			`{"toggle":true,"open":true,"mapped":true,"submenu":true,"items":8,"y":"top","h":800,"stage":800}`: false,
			`{"toggle":false,"open":true,"mapped":true,"submenu":true,"items":8,"y":0,"h":800,"stage":800}`:    false,
			`{"toggle":true,"open":false,"mapped":true,"submenu":true,"items":8,"y":0,"h":800,"stage":800}`:    false,
			`{"toggle":true,"open":true,"mapped":false,"submenu":true,"items":8,"y":0,"h":800,"stage":800}`:    false,
			`{"toggle":true,"open":true,"mapped":true,"submenu":false,"items":8,"y":0,"h":800,"stage":800}`:    false,
			`{"toggle":true,"open":true,"mapped":true,"submenu":true,"items":0,"y":0,"h":800,"stage":800}`:     false,
			`{"toggle":true,"open":true,"mapped":true,"submenu":true,"items":8,"y":-1,"h":400,"stage":800}`:    false,
			`{"toggle":true,"open":true,"mapped":true,"submenu":true,"items":8,"y":100,"h":750,"stage":800}`:   false,
		} {
			r := run(t, &wifiAnswers{seen: all, menu: menu})
			if x := check(t, r, "wifi menu"); x.ok != ok {
				t.Errorf("a menu measured %s: %+v, want ok %v", menu, x, ok)
			}
		}
	})
}
