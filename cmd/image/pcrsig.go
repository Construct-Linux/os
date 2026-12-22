package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Construct-Linux/os/internal/sign"
)

// The kernel image's PCR 11 policy, signed offline. An installed machine's /var is sealed in the
// TPM to whatever PCR 11 policy the PCR key signed (cmd/construct makeVar), so a kernel image this
// key did not sign never opens it. The key is RSA-2048 - the one exception to Ed25519: a TPM cannot
// verify Ed25519, and systemd verifies a PCR policy's signature as RSA only (RSASSA, SHA-256) - and
// like the release key it never enters a container: ukify computes the policy's digests in
// build/tools' container (image usb), the host signs them here (image sign-pcr) with the key in a
// file or in KMS (internal/sign), and ukify joins the signature to the kernel image (image
// usb-join).

// Where the stage holds the policy between those steps.
const (
	pcrDigests   = "pcr-digests.json"
	pcrSignature = "pcr-signature.json"
	pcrPublic    = "pcr-public.pem"
)

// pcrPinned is the release PCR key's public half, pinned as the keys machines hold are
// (heldKeys): what installed machines' TPMs hold /var's key to.
const pcrPinned = "keys/pcr-public.pem"

// signPCR signs the digests the last image usb left in its stage with the key in args.
func signPCR(args []string) error {
	fl := flag.NewFlagSet("sign-pcr", flag.ExitOnError)
	ref := fl.String("key", "", "the PCR key, RSA-2048: a PEM file, or kms:<key>")
	_ = fl.Parse(args)
	stage := filepath.Join(out, "usb")
	if _, err := buildToSign(*ref, ""); err != nil {
		return err
	}
	// PCRPolicy holds the key to the half the kernel image carries; a release's image carries
	// the pinned one, so that a release's key is the one machines' TPMs know, whatever its alias
	// names or the image was given.
	if sign.IsKMS(*ref) {
		carried, err := os.ReadFile(filepath.Join(stage, pcrPublic))
		if err != nil {
			return err
		}
		pinned, err := os.ReadFile(pcrPinned)
		if err != nil {
			return err
		}
		if !bytes.Equal(carried, pinned) {
			return fmt.Errorf("the kernel image carries a PCR key that is not %s, the one installed machines hold /var's key to: it is never signed with a release's key (%s)", pcrPinned, *ref)
		}
	}
	key, err := sign.OpenRSA(context.Background(), *ref)
	if err != nil {
		return err
	}
	digests, err := os.ReadFile(filepath.Join(stage, pcrDigests))
	if err != nil {
		return err
	}
	pub, err := os.ReadFile(filepath.Join(stage, pcrPublic))
	if err != nil {
		return err
	}
	signed, err := sign.PCRPolicy(digests, key, pub)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stage, pcrSignature), signed, 0o644)
}
