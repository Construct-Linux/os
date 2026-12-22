package main

import (
	"os"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

// The harness runs a film's screenshots, a dev VM's wait and the lifecycle's update CDN on
// goroutines: one still running after the tests is a server, a VM or a ticker nothing stopped.
// With IMAGE_ARGS the test binary is the image command, for a test that runs one beside another.
func TestMain(m *testing.M) {
	if args := os.Getenv("IMAGE_ARGS"); args != "" {
		os.Args = append([]string{"image"}, strings.Fields(args)...)
		main()
	}
	goleak.VerifyTestMain(m)
}

// The command says how it is used when it is given none, and fails a command it does not know
// or one it was given wrongly, saying why; each with its own exit status.
func TestTheCommandSaysWhatWentWrong(t *testing.T) {
	for _, c := range []struct {
		args []string
		code int
		says string
	}{
		{nil, 2, "usage: image <command> [flags]"},
		{[]string{"nonesuch"}, 1, `image: unknown command "nonesuch"`},
		{[]string{"check-lock"}, 1, "image: check-lock rootfs.tar|initrd.tar\n"},
	} {
		var stderr strings.Builder
		if code := command(c.args, &stderr); code != c.code || !strings.HasPrefix(stderr.String(), c.says) {
			t.Errorf("image %q: status %d, said %q; want %d and %q", c.args, code, stderr.String(), c.code, c.says)
		}
	}
}
