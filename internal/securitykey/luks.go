package securitykey

import (
	"github.com/Construct-Linux/os/internal/fsx"
	"github.com/Construct-Linux/os/internal/program"

	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Encrypted says whether the running /var is LUKS2: whether systemd-cryptsetup opened it as
// mapper/var under dev (/dev), as the units that run only on an installed machine ask. Anyone may
// ask it; which partition it was opened from only root may (VarPartition).
func Encrypted(dev string) (bool, error) {
	_, err := os.Stat(filepath.Join(dev, "mapper", "var"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// VarPartition is the encrypted partition the running /var is opened from, or "" when /var is not
// encrypted (a stick). dev is /dev.
func VarPartition(ctx context.Context, dev string) (string, error) {
	if encrypted, err := Encrypted(dev); !encrypted {
		return "", err
	}
	var out bytes.Buffer
	if err := (program.With{Stdout: &out}).Run(ctx, "cryptsetup", "status", "var"); err != nil {
		return "", err
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && k == "device" {
			return strings.TrimSpace(v), nil
		}
	}
	return "", errors.New("cryptsetup status var names no device")
}

// Lock waits until no other process changes the security keys - the slots their tokens open in
// /var's header, and the record - and holds them for this one until the function it answers is
// called: an flock under run (/run). A key added or removed holds it from reading the record to
// writing it again.
func Lock(ctx context.Context, run string) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(run, "construct", "security-keys.lock"))
}

// Enroll adds a slot to partition's LUKS2 header that the key at device opens with pin and a touch
// (systemd-cryptenroll's FIDO2 token, which the initrd's var-key reads), unlocked for it by the
// person's password, and answers the slot; failing, it takes back a slot it wrote: any slot new
// since it began, which is its own while no other enrollment runs - on a disk in use, its caller
// holds Lock. A new key is given pin first. It asks to be touched. run is /run, where the PIN is
// held for systemd-cryptenroll.
func Enroll(ctx context.Context, run, partition, password, device, pin string) (int, error) {
	if err := ensurePIN(ctx, device, pin); err != nil {
		return 0, err
	}
	before, err := ReadHeader(ctx, partition)
	if err != nil {
		return 0, err
	}
	// systemd-cryptenroll takes the password from $PASSWORD but a FIDO2 PIN only as the credential
	// cryptenroll.fido2-pin (it asks a terminal otherwise): a credentials directory of the one
	// file, root's alone and gone once enrolled.
	creds, err := os.MkdirTemp(run, "construct-key-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(creds)
	if err := os.WriteFile(filepath.Join(creds, "cryptenroll.fido2-pin"), []byte(pin), 0o600); err != nil {
		return 0, err
	}
	err = (program.With{Env: []string{"PASSWORD=" + password, "CREDENTIALS_DIRECTORY=" + creds}}).Run(ctx,
		"systemd-cryptenroll", "--fido2-device="+device, "--fido2-with-client-pin=yes",
		"--fido2-with-user-presence=yes", partition)
	// An interrupt can end systemd-cryptenroll after it wrote the slot, or Enroll just after
	// systemd-cryptenroll finished: the header is read on a context the interrupt did not cancel,
	// so that the slot is answered, or wiped when systemd-cryptenroll did not finish, since an
	// error names no slot for the caller to take back. It is read until it can be, for the minute
	// that context lasts: only the header says which slot is new, and one neither answered nor
	// wiped opens the disk with a key nothing lists or removes.
	cctx, cancel := program.Cleanup(ctx)
	defer cancel()
	after, aerr := ReadHeader(cctx, partition)
	for aerr != nil && cctx.Err() == nil {
		select {
		case <-cctx.Done():
		case <-time.After(250 * time.Millisecond):
			after, aerr = ReadHeader(cctx, partition)
		}
	}
	if err != nil {
		// Every slot that was not there before, its token's or not: systemd-cryptenroll writes the
		// slot before the token that names it, and can be ended between the two.
		if aerr == nil {
			for s := range after.Keyslots {
				if _, ok := before.Keyslots[s]; ok {
					continue
				}
				if werr := (program.With{Env: []string{"PASSWORD=" + password}}).Run(cctx, "systemd-cryptenroll", "--wipe-slot="+s, partition); werr != nil {
					return 0, fmt.Errorf("%w; and its slot %s, which stays in the disk's header: %v", err, s, werr)
				}
			}
		}
		return 0, notTouched(err)
	}
	if aerr != nil {
		return 0, fmt.Errorf("the key's slot is written, and the disk's header, which says which slot it is, cannot be read: %w; the slot stays in the header", aerr)
	}
	was, err := before.fido2Slots()
	if err != nil {
		return 0, err
	}
	now, err := after.fido2Slots()
	if err != nil {
		return 0, err
	}
	return newSlot(was, now)
}

// Wipe removes slot from partition's header, only when a security key's token opens it: a slot
// the record names is never the password's.
func Wipe(ctx context.Context, partition, password string, slot int) error {
	slots, err := tokenSlots(ctx, partition)
	if err != nil {
		return err
	}
	if !slices.Contains(slots, slot) {
		return nil
	}
	return (program.With{Env: []string{"PASSWORD=" + password}}).Run(ctx, "systemd-cryptenroll", "--wipe-slot="+strconv.Itoa(slot), partition)
}

// Header is a LUKS2 header by kinds: its keyslots, its tokens and the slots each token opens.
// Nothing in it is secret - no salt, digest or wrapped key is read.
type Header struct {
	Keyslots map[string]Keyslot `json:"keyslots"`
	Tokens   map[string]Token   `json:"tokens"`
}

// Keyslot is a slot's kind (luks2).
type Keyslot struct {
	Type string `json:"type"`
}

// Token is what opens slots without the password: systemd-tpm2, systemd-fido2, systemd-recovery.
type Token struct {
	Type     string   `json:"type"`
	Keyslots []string `json:"keyslots"`
}

// ReadHeader reads partition's LUKS2 header.
func ReadHeader(ctx context.Context, partition string) (Header, error) {
	var out bytes.Buffer
	if err := (program.With{Stdout: &out}).Run(ctx, "cryptsetup", "luksDump", "--dump-json-metadata", partition); err != nil {
		return Header{}, err
	}
	var h Header
	err := json.Unmarshal(out.Bytes(), &h)
	return h, err
}

// tokenSlots are the LUKS2 keyslots of partition that a systemd-fido2 token opens.
func tokenSlots(ctx context.Context, partition string) ([]int, error) {
	h, err := ReadHeader(ctx, partition)
	if err != nil {
		return nil, err
	}
	return h.fido2Slots()
}

// fido2Slots are the keyslots a systemd-fido2 token opens, in order.
func (h Header) fido2Slots() ([]int, error) {
	var slots []int
	for _, t := range h.Tokens {
		if t.Type != "systemd-fido2" {
			continue
		}
		for _, s := range t.Keyslots {
			n, err := strconv.Atoi(s)
			if err != nil {
				return nil, fmt.Errorf("keyslot %q: %w", s, err)
			}
			slots = append(slots, n)
		}
	}
	slices.Sort(slots)
	return slots, nil
}

// newSlot is the one slot in after that was not in before.
func newSlot(before, after []int) (int, error) {
	var added []int
	for _, s := range after {
		if !slices.Contains(before, s) {
			added = append(added, s)
		}
	}
	if len(added) != 1 {
		return 0, fmt.Errorf("%d new security key slots, want 1", len(added))
	}
	return added[0], nil
}
