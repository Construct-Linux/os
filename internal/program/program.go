// Package program runs the programs the desktop's commands lean on - cryptsetup, systemd's, mkfs,
// the FIDO2 tools - and says what failed: the program, its arguments and the last line it wrote
// to standard error, never what it was given in its environment, which holds the password.
package program

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Cleanup is a context for undoing what a command did: ctx's values without its cancel. A signal
// cancels the command's context (main's NotifyContext), which is when undoing matters most and
// when a program run on that context never starts. It ends by itself after a minute, many times
// the slowest undoing takes (systemd-cryptenroll deriving the password's key to wipe a slot),
// since a second Ctrl-C is caught too and would not end a program that hangs.
func Cleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}

// Run runs name with args, its output on construct's standard error.
func Run(ctx context.Context, name string, args ...string) error {
	return With{}.Run(ctx, name, args...)
}

// With is what a program is given besides its arguments: its standard input, variables added to
// construct's environment, and where its standard output and standard error go, each construct's
// standard error without. Its error has the last line of its standard error wherever that went.
type With struct {
	Stdin          []byte
	Env            []string
	Stdout, Stderr io.Writer
}

// Run runs name with args as w says.
func (w With) Run(ctx context.Context, name string, args ...string) error {
	c := exec.CommandContext(ctx, name, args...)
	if w.Stdin != nil {
		c.Stdin = bytes.NewReader(w.Stdin)
	}
	c.Env = append(os.Environ(), w.Env...)
	var said bytes.Buffer
	stdout, stderr := io.Writer(os.Stderr), io.Writer(os.Stderr)
	if w.Stdout != nil {
		stdout = w.Stdout
	}
	if w.Stderr != nil {
		stderr = w.Stderr
	}
	c.Stdout, c.Stderr = stdout, io.MultiWriter(stderr, &said)
	if err := c.Run(); err != nil {
		err = fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		if said := strings.TrimSpace(said.String()); said != "" {
			err = fmt.Errorf("%w: %s", err, said[strings.LastIndex(said, "\n")+1:])
		}
		return err
	}
	return nil
}
