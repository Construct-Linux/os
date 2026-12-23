package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
)

// A channel's index (<updates>/<channel>/SHA256SUMS, cmd/image channel.go) is signed with the one
// release key every channel's is, so the signature alone says neither which channel it is for nor
// whether it is still the channel's: one copied to another channel's place, or put back from
// before, verifies as well. It says both in what the key signs, in markers: names no transfer's
// MatchPattern matches, each with the digest of an empty file. BEST-BEFORE-<day> is
// systemd-sysupdate's own (sysupdate.d(5)), which it refuses an index past at each read of it;
// CONSTRUCT-CHANNEL-<channel> is ours, which CheckChannel holds a machine to before
// systemd-sysupdate reads the index again, since sysupdate has no way to bind an index to its
// place but file names, which the CDN's redirects of a channel's files (infra updates/redirect.js)
// would have to know.
const (
	channelMarker    = "CONSTRUCT-CHANNEL-"
	bestBeforeMarker = "BEST-BEFORE-"
	// EmptySum is the SHA-256 of nothing, a marker's digest.
	EmptySum  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	dayLayout = "2006-01-02"
)

// IndexLife is how long an index stays current once signed: 30 days, so that what whoever may
// write the bucket can put back is a month old at most, while the channel signed most rarely so
// far - testing, at each release, at most twelve days apart - stays current between releases even
// before anything signs it again on a schedule (channel-index -refresh, which a weekly job in
// infra is to run). A machine offline longer only finds the index current again when it is back.
const IndexLife = 30 * 24 * time.Hour

// Markers are what a channel's index says of itself.
type Markers struct {
	Channel string
	// BestBefore is the day the index stops being current, at its start in UTC; zero for none.
	BestBefore time.Time
}

// MarkersAt are the markers of channel's index signed at now: current for IndexLife.
func MarkersAt(channel string, now time.Time) Markers {
	return Markers{channel, now.UTC().Add(IndexLife).Truncate(24 * time.Hour)}
}

// Lines are the markers as the index's lines.
func (m Markers) Lines() string {
	return EmptySum + "  " + channelMarker + m.Channel + "\n" +
		EmptySum + "  " + bestBeforeMarker + m.BestBefore.Format(dayLayout) + "\n"
}

// TakeMarkers takes the markers out of an index's sums (ParseSums), leaving its files' lines, and
// answers them. A marker with a file's digest, of a channel releases are not offered on, of a day
// that is none, or a second one of a kind, is refused: what the key signed is read one way only.
func TakeMarkers(sums map[string]string) (Markers, error) {
	var m Markers
	for name, sum := range sums {
		ch, isChannel := strings.CutPrefix(name, channelMarker)
		day, isDay := strings.CutPrefix(name, bestBeforeMarker)
		if !isChannel && !isDay {
			continue
		}
		delete(sums, name)
		if sum != EmptySum {
			return Markers{}, fmt.Errorf("update: %s's marker %s has a file's digest", SumsFile, name)
		}
		if isChannel {
			if !slices.Contains(Channels, ch) || m.Channel != "" {
				return Markers{}, fmt.Errorf("update: %s does not name its one channel: %s", SumsFile, name)
			}
			m.Channel = ch
			continue
		}
		t, err := time.Parse(dayLayout, day)
		if err != nil || !m.BestBefore.IsZero() {
			return Markers{}, fmt.Errorf("update: %s does not name its one best-before day: %s", SumsFile, name)
		}
		m.BestBefore = t
	}
	return m, nil
}

// What CheckChannel refuses an index for, besides its signature and its form.
var (
	ErrOtherChannel = errors.New("update: the index is not the channel's")
	ErrStale        = errors.New("update: the index is past its best-before day")
)

// CheckChannel is nil when the index fetch reads is channel's and current at now: signed by keys,
// naming channel, and before its best-before day. An index naming no channel or no day, as every
// one signed before indexes named them, is refused: whoever may write the bucket can put those
// back for ever.
func CheckChannel(ctx context.Context, fetch Fetch, keys openpgp.KeyRing, channel string, now time.Time) error {
	sums, err := readSmall(ctx, fetch, SumsFile, maxSums)
	if err != nil {
		return err
	}
	sig, err := readSmall(ctx, fetch, SignatureFile, maxSignature)
	if err != nil {
		return err
	}
	if err := Verify(keys, sums, sig); err != nil {
		return err
	}
	list, err := ParseSums(sums)
	if err != nil {
		return err
	}
	m, err := TakeMarkers(list)
	if err != nil {
		return err
	}
	if m.Channel != channel {
		return fmt.Errorf("%w: it names %q, and the machine follows %s", ErrOtherChannel, m.Channel, channel)
	}
	if !now.Before(m.BestBefore) {
		return fmt.Errorf("%w: %q, and it is %s", ErrStale, m.BestBefore.Format(dayLayout), now.UTC().Format(dayLayout))
	}
	return nil
}

// URLFetch reads a release's files from base, a channel's place at the update CDN, with client.
func URLFetch(client *http.Client, base string) Fetch {
	return func(ctx context.Context, name string) (io.ReadCloser, int64, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+name, nil)
		if err != nil {
			return nil, 0, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, 0, fmt.Errorf("update: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, 0, fmt.Errorf("update: %s: %s", req.URL, resp.Status)
		}
		return resp.Body, resp.ContentLength, nil
	}
}
