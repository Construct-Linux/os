package main

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A person's own PCR key signs each phase's policy the stage left, under the public half the
// kernel image carries; without the digests, without that half, or under another key's half,
// nothing is signed and nothing is written.
func TestSignPCRSignsTheStagesDigests(t *testing.T) {
	key := newRSA(t)
	const policy = "1f57dc340c0b47209355ffd30eece9b2f478732c3905614cd06477bd6c4e0a48"
	digests := []byte(`{"sha256":[{"pcrs":[11],"pkfp":"ab","pol":"` + policy + `"}]}`)
	stage := func(t *testing.T, files map[string][]byte) {
		inOutput(t, built{Version: "20261004.1", Release: true, RootHash: testRootHash})
		for name, b := range files {
			writeFile(t, filepath.Join(out, "usb", name), b)
		}
	}
	for name, files := range map[string]map[string][]byte{
		"no digests":         {pcrPublic: publicPEM(t, key)},
		"no public half":     {pcrDigests: digests},
		"another key's half": {pcrDigests: digests, pcrPublic: publicPEM(t, newRSA(t))},
	} {
		t.Run(name, func(t *testing.T) {
			stage(t, files)
			was := filesUnder(t, out)
			if err := signPCR([]string{"-key", keyFile(t, key)}); err == nil {
				t.Error("signed")
			}
			if got := filesUnder(t, out); !slices.Equal(got, was) {
				t.Errorf("wrote %q", got)
			}
		})
	}
	stage(t, map[string][]byte{pcrDigests: digests, pcrPublic: publicPEM(t, key)})
	if err := signPCR([]string{"-key", keyFile(t, key)}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(out, "usb", pcrSignature))
	if err != nil {
		t.Fatal(err)
	}
	var signed map[string][]struct{ Pol, Sig string }
	if err := json.Unmarshal(b, &signed); err != nil || len(signed["sha256"]) != 1 || signed["sha256"][0].Pol != policy {
		t.Fatalf("%s: %s, %v", pcrSignature, b, err)
	}
	pol, _ := hex.DecodeString(policy)
	sig, _ := base64.StdEncoding.DecodeString(signed["sha256"][0].Sig)
	h := sha256.Sum256(pol)
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, h[:], sig); err != nil {
		t.Errorf("the policy's signature does not verify: %v", err)
	}
}
