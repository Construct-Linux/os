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
	"testing/synctest"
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
		"qemu-system-x86_64": "#!/bin/sh\nfor a; do case $a in unix:*) s=${a#unix:}; echo $$ > \"${s%%,*}\";; esac; done\nexec sleep 300\n",
		"ssh":                "#!/bin/sh\nfor a; do last=$a; done\n[ \"$last\" = true ] && exit 0\nexec sleep 300\n",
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

// runImage runs the image command with args in the checkout co, and answers what it printed and
// how it ended.
func runImage(t *testing.T, co string, args ...string) (string, error) {
	t.Helper()
	b, err := imageCommand(t, t.Context(), co, t.TempDir(), args...).CombinedOutput()
	return string(b), err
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
			running := []byte(strconv.Itoa(machineUp(t, co)) + "\n")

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

// machineUp waits for the fake QEMU in the checkout co to run, and answers its process id, which
// it writes where QMP's socket goes.
func machineUp(t *testing.T, co string) int {
	t.Helper()
	return pidIn(t, filepath.Join(co, out, "qmp.sock"))
}

// pidIn waits for a fake to write its process id in file.
func pidIn(t *testing.T, file string) int {
	t.Helper()
	for range 100 {
		if b, err := os.ReadFile(file); err == nil && strings.HasSuffix(string(b), "\n") {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("nothing wrote a process id in %s", file)
	return 0
}

// ends says whether the process pid has ended within d: gone, or a zombie its new parent has not
// reaped yet.
func ends(pid int, d time.Duration) bool {
	return until(d, 100*time.Millisecond, func() bool {
		b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return true
		}
		// pid (comm) state ...: comm may hold spaces, so the state is after its last parenthesis.
		s := string(b)
		return strings.HasPrefix(strings.TrimSpace(s[strings.LastIndexByte(s, ')')+1:]), "Z")
	})
}

// A harness killed outright - by timeout(1), a closed session, the OOM killer - took nothing with
// it: its QEMU ran on, holding its memory, KVM and the vsock address the next run's machine needs.
func TestAKilledHarnessTakesItsMachine(t *testing.T) {
	co, bin := t.TempDir(), fakeMachine(t)
	harness := imageCommand(t, t.Context(), co, bin, "run", "--", "hold")
	if err := harness.Start(); err != nil {
		t.Fatal(err)
	}
	qemu := machineUp(t, co)
	_ = harness.Process.Kill()
	_ = harness.Wait()
	if !ends(qemu, 5*time.Second) {
		t.Error("the killed harness's QEMU still runs")
	}
}

// fakeContainers writes into a directory, put first on PATH by imageCommand, a docker with the
// harness's QEMU, whose container runs on past its client's end until it is removed, as docker's
// does, and writes its process id where QMP's socket goes; and the ssh fakeMachine has.
func fakeContainers(t *testing.T) string {
	t.Helper()
	bin := fakeMachine(t)
	docker := `#!/bin/sh
state=` + bin + `
case $1 in
image) exit 0 ;;
rm) [ -f "$state/$3.pid" ] && kill -9 "$(cat "$state/$3.pid")"; rm -f "$state/$3.pid"; exit 0 ;;
run)
	name=unnamed prev=
	for a; do [ "$prev" = --name ] && name=$a; prev=$a; done
	sleep 300 </dev/null >/dev/null 2>&1 &
	echo $! > "$state/$name.pid"
	for a; do case $a in unix:*) s=${a#unix:}; echo $! > "${s%%,*}";; esac; done
	echo $$ > "$state/client.pid"
	wait ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// docker's client ends and leaves its container running: a harness killed outright with its client
// left its machine running in one, which the next run's machine, wanting its vsock address, could
// not remove, and a machine Stop killed was its client alone. The next machine in the directory
// removes what one left so, and a machine's end is its container's.
func TestAMachinesContainerEndsWithIt(t *testing.T) {
	co, bin := t.TempDir(), fakeContainers(t)
	harness := imageCommand(t, t.Context(), co, bin, "run", "--", "hold")
	if err := harness.Start(); err != nil {
		t.Fatal(err)
	}
	left := machineUp(t, co)
	client := pidIn(t, filepath.Join(bin, "client.pid"))
	_ = harness.Process.Kill()
	_ = harness.Wait()
	_ = syscall.Kill(client, syscall.SIGKILL)

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if msg, err := imageCommand(t, ctx, co, bin, "run", "--", "true").CombinedOutput(); err != nil {
		t.Fatalf("the next machine in the directory: %v: %s", err, msg)
	}
	if !ends(left, 0) {
		t.Error("the container a killed harness left still runs after the next machine started")
	}
	if next := machineUp(t, co); next == left || !ends(next, 5*time.Second) {
		t.Errorf("the container of a machine that ended still runs (%d)", next)
	}
}

// image run -poweroff is the check that a shutdown left the disks clean (AGENTS.md), so it fails
// when the machine did not end as a guest's power-off ends QEMU: a QEMU killed is a power cut, and
// the disks are what one leaves. The fake QEMU ends on SIGUSR1 as QEMU ends on a power-off, by
// itself and with status 0, and the fake ssh sends it what the power-off brings.
func TestRunPoweroffFailsWithoutAPowerOff(t *testing.T) {
	for _, c := range []struct {
		signal     string
		poweredOff bool
	}{{"USR1", true}, {"KILL", false}} {
		t.Run(c.signal, func(t *testing.T) {
			co, bin := t.TempDir(), fakeMachine(t)
			for name, script := range map[string]string{
				"qemu-system-x86_64": "#!/bin/sh\nfor a; do case $a in unix:*) s=${a#unix:}; echo $$ > \"${s%%,*}\";; esac; done\n" +
					"trap 'kill $!; exit 0' USR1\nsleep 300 </dev/null >/dev/null 2>&1 & wait\n",
				"ssh": "#!/bin/sh\nfor a; do last=$a; done\ncase $last in *poweroff*) kill -" + c.signal + " \"$(cat " + filepath.Join(out, "qmp.sock") + ")\";; esac\nexit 0\n",
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			msg, err := imageCommand(t, ctx, co, bin, "run", "-poweroff", "--", "true").CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("run -poweroff had not ended after 30 s: %s", msg)
			}
			if (err == nil) != c.poweredOff {
				t.Errorf("run -poweroff: %v, the machine powered off: %v: %s", err, c.poweredOff, msg)
			}
		})
	}
}

// eval answers what the shell's Eval returned, as gdbus prints it in GVariant text: between single
// quotes, or double quotes when it holds a single one - a window's title can - each escaped
// with a backslash, as backslashes are. A false is an error.
func TestEvalReadsTheShellsAnswer(t *testing.T) {
	for printed, want := range map[string]string{
		`(true, '"plain"')`:                `"plain"`,
		`(true, "\"it's\"")`:               `"it's"`,
		`(true, '"back\\\\slash"')`:        `"back\\slash"`,
		`(true, "\"both ' and \\\"\"")`:    `"both ' and \""`,
		`(true, '"á"')`:                    `"á"`,
		`(true, '')`:                       ``,
		`(false, "SyntaxError: it's bad")`: `SyntaxError: it's bad`,
	} {
		bin := t.TempDir()
		answer := filepath.Join(bin, "answer")
		if err := os.WriteFile(answer, []byte(printed+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\ncat "+answer+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		got, err := (&guest{cid: 1}).eval("x")
		if got != want || (err == nil) != strings.HasPrefix(printed, "(true") {
			t.Errorf("gdbus printed %s: eval = %q, %v; want %q", printed, got, err, want)
		}
	}
}

// until asks again every tick until its condition holds, gives up once d has passed - asking a
// last time then, so a condition that came true in the last tick is not missed - and with a d of
// 0 asks once, without a tick. The clock is synctest's: a busy host stretches a real tick, and
// fewer asks fit in d.
func TestUntil(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		asked := 0
		if !until(time.Second, time.Millisecond, func() bool { asked++; return asked == 3 }) || asked != 3 {
			t.Errorf("a condition true at the third ask: asked %d times", asked)
		}
		asked = 0
		start := time.Now()
		if until(50*time.Millisecond, 10*time.Millisecond, func() bool { asked++; return false }) {
			t.Error("a condition never true held")
		}
		if took := time.Since(start); took != 50*time.Millisecond || asked != 6 {
			t.Errorf("gave up after %v and %d asks, want 50 ms and 6: one a tick and one at its end", took, asked)
		}
		asked = 0
		if until(0, time.Hour, func() bool { asked++; return false }) || asked != 1 {
			t.Errorf("a d of 0 asked %d times", asked)
		}
	})
}
