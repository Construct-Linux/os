package update

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

const indexFiles = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  construct_20261004.1.efi\n"

// The markers a channel's index is signed with read back as they were made, the files' lines left
// as they were; a marker read two ways is refused.
func TestAnIndexsMarkersReadOneWay(t *testing.T) {
	now := time.Date(2026, 12, 23, 18, 30, 0, 0, time.FixedZone("ART", -3*3600))
	made := MarkersAt("stable", now)
	if want := time.Date(2027, 1, 22, 0, 0, 0, 0, time.UTC); !made.BestBefore.Equal(want) {
		t.Errorf("signed at %s, current until %s, want %s", now, made.BestBefore, want)
	}
	sums, err := ParseSums([]byte(indexFiles + made.Lines()))
	must(t, err)
	if got, err := TakeMarkers(sums); err != nil || got != made {
		t.Errorf("read back: %+v %v, made %+v", got, err, made)
	}
	if len(sums) != 1 || sums["construct_20261004.1.efi"] == "" {
		t.Errorf("the files' lines left: %v", sums)
	}
	for what, lines := range map[string]string{
		"two channels":       EmptySum + "  CONSTRUCT-CHANNEL-testing\n" + EmptySum + "  CONSTRUCT-CHANNEL-stable\n",
		"no such channel":    EmptySum + "  CONSTRUCT-CHANNEL-nightly\n",
		"a channel's digest": indexFiles[:64] + "  CONSTRUCT-CHANNEL-testing\n",
		"two days":           EmptySum + "  BEST-BEFORE-2027-01-01\n" + EmptySum + "  BEST-BEFORE-2027-02-01\n",
		"a day that is none": EmptySum + "  BEST-BEFORE-2027-13-01\n",
		"a day's digest":     indexFiles[:64] + "  BEST-BEFORE-2027-01-01\n",
	} {
		sums, err := ParseSums([]byte(indexFiles + lines))
		must(t, err)
		if _, err := TakeMarkers(sums); err == nil {
			t.Errorf("an index with %s: taken", what)
		}
	}
}

// A machine reads the index from the CDN and takes it only signed by the key it trusts, naming its
// channel, and up to the start of its best-before day in UTC.
func TestCheckChannelReadsTheIndexFromItsPlace(t *testing.T) {
	served := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := served[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	m := Markers{"testing", time.Date(2027, 1, 22, 0, 0, 0, 0, time.UTC)}
	serve := func(by *openpgp.Entity) {
		sums := []byte(indexFiles + m.Lines())
		served["/testing/"+SumsFile], served["/testing/"+SignatureFile] = sums, sign(t, by, sums)
	}
	keys := openpgp.EntityList{signer()}
	check := func(at time.Time) error {
		return CheckChannel(context.Background(), URLFetch(srv.Client(), srv.URL+"/testing"), keys, "testing", at)
	}
	if err := check(m.BestBefore); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("no index at its place: %v", err)
	}
	serve(signer())
	if err := check(m.BestBefore.Add(-time.Second)); err != nil {
		t.Errorf("a second before its day: %v", err)
	}
	if err := check(m.BestBefore); !errors.Is(err, ErrStale) {
		t.Errorf("at its day: %v", err)
	}
	delete(served, "/testing/"+SignatureFile)
	if err := check(m.BestBefore.Add(-time.Second)); err == nil {
		t.Error("no signature: taken")
	}
	serve(otherKey())
	if err := check(m.BestBefore.Add(-time.Second)); err == nil || errors.Is(err, ErrStale) || errors.Is(err, ErrOtherChannel) {
		t.Errorf("signed by a key the machine does not trust: %v", err)
	}
}
