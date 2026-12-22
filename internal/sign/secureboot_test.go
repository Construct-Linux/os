package sign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/foxboron/go-uefi/efi/signature"
	"github.com/foxboron/go-uefi/pkcs7"
	"golang.org/x/crypto/cryptobyte"
)

// rsaKeys are eight throwaway RSA-2048 keys, made once and side by side for the package's tests:
// one takes ~75 ms to make, and the tests asked for some thirty. 0-2 are one Secure Boot key set's,
// 3-5 another's, 6 and 7 PCR keys. No two are one key, so a test that needs a key other than the
// one it holds has one.
var rsaKeys = sync.OnceValues(func() ([8]*rsa.PrivateKey, error) {
	var keys [8]*rsa.PrivateKey
	var errs [8]error
	var wg sync.WaitGroup
	for i := range keys {
		wg.Go(func() { keys[i], errs[i] = rsa.GenerateKey(rand.Reader, 2048) })
	}
	wg.Wait()
	return keys, errors.Join(errs[:]...)
})

func rsaKey(t *testing.T, i int) *rsa.PrivateKey {
	t.Helper()
	keys, err := rsaKeys()
	if err != nil {
		t.Fatal(err)
	}
	return keys[i]
}

// testKeys are three throwaway RSA-2048 keys with their certificates: PK, KEK and db. Set 0 is a
// test's own; set 1 is another's, none of whose keys is set 0's.
func testKeys(t *testing.T, set int) (pk, kek, db SecureBootKey) {
	t.Helper()
	keys := []*SecureBootKey{&pk, &kek, &db}
	for i, name := range []string{"Construct PK", "Construct KEK", "Construct db"} {
		k := rsaKey(t, 3*set+i)
		c, err := SecureBootCertificate(name, k)
		if err != nil {
			t.Fatal(err)
		}
		*keys[i] = SecureBootKey{Key: k, Cert: c}
	}
	return pk, kek, db
}

// testKeySet is a key set from testKeys' set, and db's key with its certificate.
func testKeySet(t *testing.T, set int) (map[string][]byte, *rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	pk, kek, db := testKeys(t, set)
	vars, err := SecureBootKeySet(pk, kek, db)
	if err != nil {
		t.Fatal(err)
	}
	return vars, db.Key.(*rsa.PrivateKey), db.Cert
}

// Each variable is signed as the firmware checks it: PK by itself, KEK by PK, db by KEK - KEK
// holds Construct's certificate and Microsoft's two KEK CAs, db Construct's and Microsoft's two
// option ROM CAs, Construct's first in each. Signed again, the set is the same set: the
// certificates machines hold, so a machine that enrolled one enrolls the next. Under another
// key's certificate nothing is signed, and a variable its signer did not sign is refused.
func TestTheKeySetEnrollsAsTheFirmwareChecksIt(t *testing.T) {
	pk, kek, db := testKeys(t, 0)
	vars, err := SecureBootKeySet(pk, kek, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySecureBootKeySet(vars, pk.Cert, kek.Cert, db.Cert); err != nil {
		t.Error(err)
	}
	names := func(name string) (n []string) {
		b := bytes.NewBuffer(vars[name])
		if _, err := signature.ReadEFIVariableAuthencation2(b); err != nil {
			t.Fatal(err)
		}
		sd, err := signature.ReadSignatureDatabase(b)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range sd {
			for _, s := range l.Signatures {
				c, err := x509.ParseCertificate(s.Data)
				if err != nil {
					t.Fatal(err)
				}
				n = append(n, c.Subject.CommonName)
			}
		}
		return n
	}
	if got := names("KEK.auth"); !slices.Equal(got, []string{"Construct KEK", "Microsoft Corporation KEK CA 2011", "Microsoft Corporation KEK 2K CA 2023"}) {
		t.Errorf("KEK holds %v", got)
	}
	if got := names("db.auth"); !slices.Equal(got, []string{"Construct db", "Microsoft Corporation UEFI CA 2011", "Microsoft Option ROM UEFI CA 2023"}) {
		t.Errorf("db holds %v", got)
	}
	again, err := SecureBootKeySet(pk, kek, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifySecureBootKeySet(again, pk.Cert, kek.Cert, db.Cert); err != nil {
		t.Errorf("signed again: %v", err)
	}
	_, _, other := testKeys(t, 1)
	if err := VerifySecureBootKeySet(vars, pk.Cert, kek.Cert, other.Cert); err == nil {
		t.Error("a db of another certificate verified")
	}
	if _, err := SecureBootKeySet(pk, kek, SecureBootKey{Key: db.Key, Cert: other.Cert}); err == nil {
		t.Error("db's key under another's certificate: no error")
	}
	// Signed over the set's own list, by another PK or another KEK.
	otherPK, otherKEK, _ := testKeys(t, 1)
	for name, signers := range map[string][2]SecureBootKey{"KEK.auth": {otherPK, kek}, "db.auth": {pk, otherKEK}} {
		theirs, err := SecureBootKeySet(signers[0], signers[1], db)
		if err != nil {
			t.Fatal(err)
		}
		forged := maps.Clone(vars)
		forged[name] = theirs[name]
		if err := VerifySecureBootKeySet(forged, pk.Cert, kek.Cert, db.Cert); err == nil {
			t.Errorf("%s signed by another's key verified", name)
		}
	}
}

// A variable verifies only when its signature is over what the firmware checks it over: its name,
// GUID, attributes, its own time and the list laid after it. go-uefi's check of a signature
// stops at its signer for anything but Authenticode, so a signature its signer made over another
// list - another db certificate, another KEK - laid before the set's own list verified, and so
// did a variable whose time was not the one signed; the firmware refuses both.
func TestAVariablesSignatureIsOverItsOwnList(t *testing.T) {
	pk, kek, db := testKeys(t, 0)
	_, otherKEK, otherDB := testKeys(t, 1)
	own, err := SecureBootKeySet(pk, kek, db)
	if err != nil {
		t.Fatal(err)
	}
	// headerLen is how much of a variable is its authentication header, before its list.
	headerLen := func(raw []byte) int {
		b := bytes.NewBuffer(raw)
		if _, err := signature.ReadEFIVariableAuthencation2(b); err != nil {
			t.Fatal(err)
		}
		return len(raw) - b.Len()
	}
	// signedOver is name with the header of the set signed under keys, before own's list.
	signedOver := func(name string, pk, kek, db SecureBootKey) []byte {
		theirs, err := SecureBootKeySet(pk, kek, db)
		if err != nil {
			t.Fatal(err)
		}
		h := headerLen(theirs[name])
		return append(append([]byte(nil), theirs[name][:h]...), own[name][headerLen(own[name]):]...)
	}
	retimed := slices.Clone(own["db.auth"])
	retimed[0]++ // EFI_TIME's year, the header's first field
	// unattributed is db.auth signed by KEK's key over its list alone, with no signed attributes:
	// over none of the name, GUID, attributes and time the firmware checks it over.
	unattributed := func() []byte {
		b := bytes.NewBuffer(slices.Clone(own["db.auth"]))
		auth, err := signature.ReadEFIVariableAuthencation2(b)
		if err != nil {
			t.Fatal(err)
		}
		list := b.Bytes()
		der, err := pkcs7.SignPKCS7(kek.Key, kek.Cert, pkcs7.OIDData, list, pkcs7.NoAttr())
		if err != nil {
			t.Fatal(err)
		}
		// A variable's certificate data is the signed data, outside its ContentInfo.
		cs := cryptobyte.String(der)
		_, sig, err := pkcs7.ParseContentInfo(&cs)
		if err != nil {
			t.Fatal(err)
		}
		// Read, the header holds the bytes after it too, which writing it would write twice.
		auth.AuthInfo.Header.Certificate = nil
		auth.AuthInfo.Header.Length += uint32(len(sig)) - uint32(len(auth.AuthInfo.CertData))
		auth.AuthInfo.CertData = sig
		var out bytes.Buffer
		auth.Marshal(&out)
		out.Write(list)
		return out.Bytes()
	}()
	for name, forged := range map[string]map[string][]byte{
		"db.auth signed over another db":    {"db.auth": signedOver("db.auth", pk, kek, otherDB)},
		"KEK.auth signed over another KEK":  {"KEK.auth": signedOver("KEK.auth", pk, otherKEK, db)},
		"db.auth at another time":           {"db.auth": retimed},
		"db.auth over no signed attributes": {"db.auth": unattributed},
	} {
		t.Run(name, func(t *testing.T) {
			vars := maps.Clone(own)
			maps.Copy(vars, forged)
			for n, v := range forged {
				if bytes.Equal(v, own[n]) {
					t.Fatalf("%s is the set's own", n)
				}
			}
			if err := VerifySecureBootKeySet(vars, pk.Cert, kek.Cert, db.Cert); err == nil {
				t.Error("verified")
			}
		})
	}
}

// Microsoft's dbx update (secureboot_objects PostSignedObjects/DBX/amd64/DBXUpdate.bin, fcbc3fdc)
// is signed by a key whose certificate a CA in the KEK issued: the firmware takes it, so fwupd's
// revocations land. The chain is verified at the signing time: the 2011 CA's dates have passed,
// and firmware reads no dates. The signature itself is over the variable's name, GUID,
// attributes, time and data, which only the firmware has together.
func TestMicrosoftsDBXUpdateIsSignedUnderTheKEK(t *testing.T) {
	vars, _, _ := testKeySet(t, 0)
	b := bytes.NewBuffer(vars["KEK.auth"])
	if _, err := signature.ReadEFIVariableAuthencation2(b); err != nil {
		t.Fatal(err)
	}
	kek, err := signature.ReadSignatureDatabase(b)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	for _, l := range kek {
		for _, s := range l.Signatures {
			c, err := x509.ParseCertificate(s.Data)
			if err != nil {
				t.Fatal(err)
			}
			roots.AddCert(c)
		}
	}
	raw, err := os.ReadFile("testdata/DBXUpdate.bin")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := signature.ReadEFIVariableAuthencation2(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	p7, err := pkcs7.ParsePKCS7(auth.AuthInfo.CertData)
	if err != nil {
		t.Fatal(err)
	}
	var signer *x509.Certificate
	for _, c := range p7.Certs {
		if p7.HasCertificate(c) {
			signer = c
		}
	}
	if signer == nil {
		t.Fatal("the update carries no certificate of its signer")
	}
	inter := x509.NewCertPool()
	for _, c := range p7.Certs {
		inter.AddCert(c)
	}
	if _, err := signer.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, CurrentTime: signer.NotBefore.Add(time.Hour), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		t.Errorf("%s does not chain to the KEK: %v", signer.Subject.CommonName, err)
	}
}

// A binary db's key signs verifies against db's certificate, and against no other, nor unsigned;
// signing it twice is refused.
func TestABinaryIsSignedByDBsKey(t *testing.T) {
	_, key, cert := testKeySet(t, 0)
	raw, err := os.ReadFile("testdata/HelloWorld.efi")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := EFI(raw, key, cert)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyEFI(signed, cert); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
	_, _, other := testKeySet(t, 1)
	if err := VerifyEFI(signed, other); err == nil {
		t.Error("verified under another db certificate")
	}
	if err := VerifyEFI(raw, cert); err == nil {
		t.Error("an unsigned binary verified")
	}
	if _, err := EFI(signed, key, cert); err == nil {
		t.Error("signed a binary twice")
	}
}

// db's key and its certificate come as a pair: a key the certificate is not for is refused, since
// what it signed would boot nowhere.
func TestDBKeyRefusesAnotherKeysCertificate(t *testing.T) {
	_, key, cert := testKeySet(t, 0)
	dir := t.TempDir()
	keyFile, certFile := filepath.Join(dir, "db.pem"), filepath.Join(dir, "db.crt")
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dbKeyFiles(t, keyFile, certFile); err != nil {
		t.Fatalf("db's own certificate: %v", err)
	}
	_, _, other := testKeySet(t, 1)
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := dbKeyFiles(t, keyFile, certFile); err == nil {
		t.Error("another key's certificate: no error")
	}
}

// dbKeyFiles is DBKey with the certificate read from a file, as image usb-sign gives it.
func dbKeyFiles(t *testing.T, keyFile, certFile string) (crypto.Signer, *x509.Certificate, error) {
	t.Helper()
	b, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	return DBKey(context.Background(), keyFile, b)
}
