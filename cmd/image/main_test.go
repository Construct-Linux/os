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
		os.Exit(0)
	}
	goleak.VerifyTestMain(m)
}
