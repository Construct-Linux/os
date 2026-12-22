package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeVM plays the machine the lifecycle's steps drive, so that their code runs without a VM:
// ssh and qemu-system-x86_64 on PATH are this test binary run again (TestFakeProcess), which hands
// every guest command and every QMP command to the test. Nothing boots: the test's guest says what
// the machine answers. Waits are a step's own, so a test runs it in a synctest bubble, whose clock
// moves only while the step sleeps.
type fakeVM struct {
	mu sync.Mutex
	// guest answers a shell command run in the machine as root: what it prints, and its exit status.
	// 255 is ssh's own failure, which says why on stderr.
	guest func(script string) (stdout string, code int)
	// guestIn, when set, answers in guest's place, with what the command read on its standard
	// input: GNOME Shell's Eval takes its JavaScript there.
	guestIn func(script, stdin string) (stdout string, code int)
	// boots is a machine the step starts: its sshd answers only while its QEMU runs, so a step
	// that asks before the QEMU it started is up hears nothing, as from a machine still booting.
	boots bool
	// started and sent, when set, hear of each QEMU started and of each QMP command it was sent, as
	// the guest would: what it boots with, what is plugged in.
	started func(args []string)
	sent    func(cmd map[string]any)
	// qmp are the QMP commands each QEMU was sent, but for the negotiation, in order.
	qmp []map[string]any
	// starts are the arguments of each QEMU started.
	starts [][]string
	// running is the connection of the QEMU that runs, closed to end it, as its guest powering off
	// does.
	running net.Conn
	conns   []net.Conn
	// bin holds the fake programs, and cut when QEMU is to end as a power cut ends it.
	bin string
}

// fakeCall is what a fake process asks the test.
type fakeCall struct {
	SSH   []string       `json:",omitempty"`
	Stdin string         `json:",omitempty"`
	QEMU  []string       `json:",omitempty"`
	QMP   map[string]any `json:",omitempty"`
}

// fakeReply is the test's answer: a guest command's output and status.
type fakeReply struct {
	Stdout, Stderr string
	Code           int
}

// connectionRefused is ssh's own words for a guest whose sshd is not there.
const connectionRefused = "ssh: connect to host vsock/3 port 22: Connection refused"

func newFakeVM(t *testing.T, guest func(string) (string, int)) *fakeVM {
	t.Helper()
	fm := &fakeVM{guest: guest}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	fm.bin = bin
	scripts := map[string]string{
		"ssh": "#!/bin/sh\nFAKE_AS=ssh exec \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\"\n",
		// QEMU's process ends as it starts, and the machine runs on in the fake: qemu.VM waits for
		// its process on a goroutine, which, in a system call for the machine's life, would hold a
		// synctest bubble's clock still. What it is asked to print, it prints before it ends.
		"qemu-system-x86_64": "#!/bin/sh\n[ \"$*\" = \"-device help\" ] && FAKE_AS=qemu exec \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\"\n" +
			"FAKE_AS=qemu \"$FAKE_EXE\" -test.run='^TestFakeProcess$' -- \"$@\" </dev/null >/dev/null 2>&1 &\n" +
			"[ -e \"${0%/*}/cut\" ] && exit 9\nexit 0\n",
		// No harness image: QEMU is the host's, which is the fake above.
		"docker": "#!/bin/sh\nexit 1\n",
	}
	for name, body := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_MACHINE", l.Addr().String())
	t.Setenv("FAKE_EXE", exe)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			fm.mu.Lock()
			fm.conns = append(fm.conns, c)
			fm.mu.Unlock()
			wg.Go(func() { fm.serve(c) })
		}
	})
	t.Cleanup(func() {
		_ = l.Close()
		fm.mu.Lock()
		for _, c := range fm.conns {
			_ = c.Close()
		}
		fm.mu.Unlock()
		wg.Wait()
	})
	return fm
}

func (fm *fakeVM) serve(c net.Conn) {
	defer c.Close()
	var call fakeCall
	if err := json.NewDecoder(c).Decode(&call); err != nil {
		return
	}
	switch {
	case call.SSH != nil:
		fm.mu.Lock()
		out, code := connectionRefused, 255
		if !fm.boots || fm.running != nil {
			script := call.SSH[len(call.SSH)-1]
			if fm.guestIn != nil {
				out, code = fm.guestIn(script, call.Stdin)
			} else {
				out, code = fm.guest(script)
			}
		}
		fm.mu.Unlock()
		reply := fakeReply{Stdout: out, Code: code}
		if code == 255 {
			reply = fakeReply{Stderr: out, Code: code}
		}
		_ = json.NewEncoder(c).Encode(reply)
	case call.QEMU != nil:
		fm.mu.Lock()
		fm.starts = append(fm.starts, call.QEMU)
		fm.running = c
		if fm.started != nil {
			fm.started(call.QEMU)
		}
		fm.mu.Unlock()
		// QEMU runs until its connection closes, here or by its quit.
		_, _ = io.Copy(io.Discard, c)
	case call.QMP != nil:
		fm.mu.Lock()
		fm.qmp = append(fm.qmp, call.QMP)
		if fm.sent != nil {
			fm.sent(call.QMP)
		}
		fm.mu.Unlock()
		_ = json.NewEncoder(c).Encode(fakeReply{})
	}
}

// cutPower has each QEMU started after it end otherwise than a guest's power-off ends one, status
// 0, as a machine whose shutdown hung until its power was cut.
func (fm *fakeVM) cutPower(t *testing.T) {
	if err := os.WriteFile(filepath.Join(fm.bin, "cut"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// powerOff ends the QEMU that runs; the guest calls it, holding mu.
func (fm *fakeVM) powerOff() {
	if fm.running != nil {
		_ = fm.running.Close()
		fm.running = nil
	}
}

// executed are the QMP commands sent named execute, in order.
func (fm *fakeVM) executed(execute string) []map[string]any {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	var cmds []map[string]any
	for _, c := range fm.qmp {
		if c["execute"] == execute {
			cmds = append(cmds, c)
		}
	}
	return cmds
}

// TestFakeProcess is ssh or qemu-system-x86_64 when a fakeVM runs this test binary as one.
func TestFakeProcess(t *testing.T) {
	as, addr := os.Getenv("FAKE_AS"), os.Getenv("FAKE_MACHINE")
	if as == "" || addr == "" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	if as == "qemu" && slices.Equal(args, []string{"-device", "help"}) {
		// The harness's QEMU, which has CanoKey.
		_, _ = os.Stdout.WriteString("name \"canokey\", bus usb-bus, desc \"CanoKey QEMU\"\n")
		os.Exit(0)
	}
	c, err := net.Dial("tcp", addr)
	if err != nil {
		os.Exit(254)
	}
	if as == "ssh" {
		stdin, _ := io.ReadAll(os.Stdin)
		var r fakeReply
		if json.NewEncoder(c).Encode(fakeCall{SSH: args, Stdin: string(stdin)}) != nil || json.NewDecoder(c).Decode(&r) != nil {
			os.Exit(254)
		}
		_, _ = os.Stdout.WriteString(r.Stdout)
		_, _ = os.Stderr.WriteString(r.Stderr)
		os.Exit(r.Code)
	}
	fakeQEMU(c, addr, args)
}

// fakeQEMU serves QMP on the socket -qmp names, handing each command to the test, until the test
// ends it or it is sent quit.
func fakeQEMU(c net.Conn, addr string, args []string) {
	sock := ""
	for i, a := range args {
		if a == "-qmp" && i+1 < len(args) {
			sock = strings.TrimPrefix(strings.Split(args[i+1], ",")[0], "unix:")
		}
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		os.Exit(1)
	}
	if json.NewEncoder(c).Encode(fakeCall{QEMU: args}) != nil {
		os.Exit(1)
	}
	go func() {
		for {
			q, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer q.Close()
				enc, dec := json.NewEncoder(q), json.NewDecoder(bufio.NewReader(q))
				_ = enc.Encode(map[string]any{"QMP": map[string]any{}})
				for {
					var cmd map[string]any
					if dec.Decode(&cmd) != nil {
						return
					}
					if cmd["execute"] != "qmp_capabilities" {
						t, err := net.Dial("tcp", addr)
						if err != nil {
							os.Exit(1)
						}
						_ = json.NewEncoder(t).Encode(fakeCall{QMP: cmd})
						var r fakeReply
						_ = json.NewDecoder(t).Decode(&r)
						_ = t.Close()
					}
					_ = enc.Encode(map[string]any{"return": map[string]any{}})
					if cmd["execute"] == "quit" {
						_ = os.Remove(sock)
						os.Exit(0)
					}
				}
			}()
		}
	}()
	_, _ = io.Copy(io.Discard, c)
	_ = os.Remove(sock)
	os.Exit(0)
}
