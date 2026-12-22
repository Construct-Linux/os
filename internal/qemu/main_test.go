package qemu

import (
	"os"
	"testing"

	"go.uber.org/goleak"
)

// A VM and swtpm are each waited for on a goroutine: one still running after the tests is a QEMU
// or swtpm that nothing stopped, which on the harness keeps a disk and a port held. With FAKE_SWTPM
// the test binary is the swtpm fakeSwtpm puts on PATH.
func TestMain(m *testing.M) {
	if makes := os.Getenv("FAKE_SWTPM"); makes != "" {
		fakeSwtpmMain(makes)
	}
	goleak.VerifyTestMain(m)
}
