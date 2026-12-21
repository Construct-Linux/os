package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ssh's own words, as it exits 255, for a connection that never reached the guest are retried; a
// connection lost while a command ran is not. A command's own status is TestACommandThatRanRunsOnce's.
func TestNotConnected(t *testing.T) {
	ssh := exec.Command("sh", "-c", "exit 255").Run()
	for stderr, want := range map[string]bool{
		"Connection timed out during banner exchange\r\nConnection to UNKNOWN port 0 timed out":                                    true,
		"kex_exchange_identification: read: Connection reset by peer\r\nConnection reset by UNKNOWN port 0 during banner exchange": true,
		"ssh: connect to host vsock/4207 port 22: Connection refused":                                                              true,
		"ssh: connect to host vsock/4207 port 22: Connection timed out":                                                            true,
		"Timeout, server UNKNOWN not responding.":                                                                                  false,
		"cat: /run/user/1000/construct-test/keyd.txt: No such file or directory":                                                   false,
		"": false,
	} {
		if got := notConnected(ssh, stderr); got != want {
			t.Errorf("notConnected(%q) = %v, want %v", stderr, got, want)
		}
	}
}

// A command that ran in the guest and failed, its own stderr naming a refused connection (a curl,
// an nc), is not taken for ssh never having connected: it runs once, not three times 15 s apart.
func TestACommandThatRanRunsOnce(t *testing.T) {
	bin := t.TempDir()
	runs := filepath.Join(bin, "runs")
	// As ssh comes back from a command that ran: its status, 7, not ssh's own 255.
	script := "#!/bin/sh\necho ran >> " + runs + "\necho 'curl: (7) Failed to connect to 10.0.2.2 port 80 after 0 ms: Connection refused' >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := (&guest{cid: 1}).run("curl http://10.0.2.2/", ""); err == nil {
		t.Error("a command that failed answered no error")
	}
	b, _ := os.ReadFile(runs)
	if n := strings.Count(string(b), "ran"); n != 1 {
		t.Errorf("the guest ran the command %d times; it ran and failed once", n)
	}
}

// fakeMachine writes into a directory, put first on PATH by imageCommand, a qemu-system-x86_64
// that writes its process id where QMP's socket goes and runs, an ssh whose guest answers true and
// runs anything else until it is killed, and a docker without the harness's image.
func fakeMachine(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	for name, script := range map[string]string{
		"qemu-system-x86_64": "#!/bin/sh\nfor a; do case $a in unix:*) s=${a#unix:}; echo $$ > \"${s%%,*}\";; esac; done\nexec sleep 30\n",
		"ssh":                "#!/bin/sh\nfor a; do last=$a; done\n[ \"$last\" = true ] && exit 0\nexec sleep 30\n",
		"docker":             "#!/bin/sh\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

// imageCommand is the image command with args, in the checkout co with the fakes in bin, in a
// process group of its own, killed with what it started when the test ends.
func imageCommand(t *testing.T, ctx context.Context, co, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Dir = co
	cmd.Env = append(os.Environ(), "IMAGE_ARGS="+strings.Join(args, " "), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait() // fails only when it was waited for already
		}
	})
	return cmd
}

// Two machines from one checkout broke each other: the second's Start took the first's QMP socket
// away, and its stick was copied over the one the first had open. A second command that starts a
// machine where one runs fails at once, saying which process holds it, and touches nothing.
func TestASecondMachineInACheckoutIsRefused(t *testing.T) {
	for _, second := range [][]string{{"run", "--", "true"}, {"run", "-usb", "--", "true"}} {
		t.Run(strings.Join(second, " "), func(t *testing.T) {
			co, bin := t.TempDir(), fakeMachine(t)
			usb := filepath.Join(co, out, "usb")
			if err := os.MkdirAll(usb, 0o755); err != nil {
				t.Fatal(err)
			}
			stick := filepath.Join(usb, "stick.raw")
			for file, data := range map[string]string{stick: "the running machine's stick", filepath.Join(usb, "disk.raw"): "a fresh image"} {
				if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			first := imageCommand(t, t.Context(), co, bin, "run", "--", "hold")
			if err := first.Start(); err != nil {
				t.Fatal(err)
			}
			qmp := filepath.Join(co, out, "qmp.sock")
			var running []byte
			for range 100 {
				if b, err := os.ReadFile(qmp); err == nil && len(b) > 0 {
					running = b
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			if running == nil {
				t.Fatal("the first machine never started")
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			msg, err := imageCommand(t, ctx, co, bin, second...).CombinedOutput()
			if err == nil || ctx.Err() != nil {
				t.Errorf("a second machine in the checkout was not refused at once (%v): %s", err, msg)
			} else if !strings.Contains(string(msg), "process "+strconv.Itoa(first.Process.Pid)) {
				t.Errorf("the refusal does not say which process holds the checkout's machine: %s", msg)
			}
			if b, _ := os.ReadFile(qmp); string(b) != string(running) {
				t.Errorf("the running machine's QMP socket was taken: %q, then %q", running, b)
			}
			if b, _ := os.ReadFile(stick); string(b) != "the running machine's stick" {
				t.Errorf("the stick was written over: %q", b)
			}
		})
	}
}
