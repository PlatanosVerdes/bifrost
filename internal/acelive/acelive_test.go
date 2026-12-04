package acelive

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The expected hashes were computed apart from this package, from the protocol as aceclient documents it.
func fixtureDict() map[string]any {
	return map[string]any{"name": "NZAD agiLaL 1080p", "authmethod": "None", "piece_length": int64(1048576),
		"chunk_length": int64(16384), "bitrate": int64(500000), "premium": int64(0), "commerce": int64(0),
		"provider_key": "pk", "provider_sid": "sid", "sharing": int64(1), "private": int64(0),
		"trackers": []any{"udp://tracker.example:80/announce"}}
}

const (
	fixtureInfohash           = "5a1cd7a15be3bcf3e38b829398ff45506fc475dd"
	fixtureInfohashWithoutSid = "a823780e36e8ead84e3f7061738b27e99ac5050a"
)

func transportFile(t *testing.T, dict map[string]any) []byte {
	t.Helper()
	var buf bytes.Buffer
	bencode(&buf, dict)
	pad := aes.BlockSize - buf.Len()%aes.BlockSize
	plain := append(buf.Bytes(), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(transportKey)
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, transportIV).CryptBlocks(out, plain)
	return append(append([]byte(nil), transportMagic...), out...)
}

func TestReadTransportHashesTheKeysInOrderIncludingProviderSid(t *testing.T) {
	t.Parallel()
	s, err := readTransport(transportFile(t, fixtureDict()))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Infohash; got != fixtureInfohash {
		t.Errorf("infohash %s, want %s (without provider_sid it would be %s)", got, fixtureInfohash, fixtureInfohashWithoutSid)
	}
}

func TestReadTransportRejectsWhatIsNoTransportFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "no magic", raw: []byte("hello")},
		{name: "magic only", raw: transportMagic},
		{name: "not whole blocks", raw: append(append([]byte(nil), transportMagic...), 1, 2, 3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := readTransport(tc.raw); !errors.Is(err, errTransport) {
				t.Errorf("error %v, want errTransport", err)
			}
		})
	}
}

func TestTheSecretsSignAsTheServersExpect(t *testing.T) {
	t.Parallel()
	q := url.Values{"_n": {engineVersion}, "_p": {"linux"}, "_r": {"12345"}, "_v": {engineCode},
		"pid": {"0123456789abcdef0123456789abcdef01234567"}}
	if got, want := sign(q), "5a1e34f9ff25e8b120cbec92bac4c5715c941e6a"; got != want {
		t.Errorf("request signature %s, want %s", got, want)
	}
	body := `<?xml version="1.0"?><response r="12345"><torrent>AAAA</torrent></response>`
	sum := sha1.Sum([]byte(body + responseSecret))
	if got, want := hex.EncodeToString(sum[:]), "5838051f141dd649bbe02e2a536ac010a9adf936"; got != want {
		t.Errorf("response signature %s, want %s", got, want)
	}
}

func TestTrackersAreFlattenedOnceEachInOrder(t *testing.T) {
	t.Parallel()
	dict := fixtureDict()
	dict["trackers"] = []any{"udp://a.example:1/announce http://b.example/announce", []any{"udp://c.example:3", "udp://a.example:1/announce"}}
	s, err := readTransport(transportFile(t, dict))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"udp://a.example:1/announce", "http://b.example/announce", "udp://c.example:3"}
	if !slices.Equal(s.Trackers, want) {
		t.Errorf("trackers %v, want %v", s.Trackers, want)
	}
	if got := udpTrackers(s.Trackers); !slices.Equal(got, []string{"a.example:1", "c.example:3"}) {
		t.Errorf("udp trackers %v", got)
	}
	if s.Infohash != fixtureInfohash {
		t.Errorf("the trackers changed the infohash to %s", s.Infohash)
	}
}

// fakeAce serves gettorrent, counting the requests.
type fakeAce struct {
	raw      []byte
	answer   string // signed, hashed (unsigned, the file hashes to the id), forged, empty, busy
	torrents atomic.Int32
}

func (f *fakeAce) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.torrents.Add(1)
	q := r.URL.Query()
	want := q.Get("_s")
	q.Del("_s")
	if r.URL.Path != "/gettorrent" || sign(q) != want {
		http.Error(w, "bad request", http.StatusForbidden)
		return
	}
	torrent := base64.StdEncoding.EncodeToString(f.raw)
	switch f.answer {
	case "busy":
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusServiceUnavailable)
	case "empty":
	case "signed":
		body := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><response r="%s"><torrent>%s</torrent></response>`, q.Get("_r"), torrent)
		sum := sha1.Sum([]byte(body + responseSecret))
		fmt.Fprint(w, strings.Replace(body, "<response", fmt.Sprintf(`<response sig="%x"`, sum), 1))
	case "hashed", "forged":
		fmt.Fprintf(w, `<response r="0"><torrent>%s</torrent></response>`, torrent)
	}
}

// fakeTracker answers BEP 15 connect and scrape with the seeders of each infohash; a silent one never
// answers, a refusing one answers every scrape with an error.
type fakeTracker struct {
	addr    string
	scrapes atomic.Int32
}

func newFakeTracker(t *testing.T, seeders map[string]uint32, kind string) *fakeTracker {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	f := &fakeTracker{addr: pc.LocalAddr().String()}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if kind == "silent" || n < 16 {
				continue
			}
			action, tid := binary.BigEndian.Uint32(buf[8:12]), buf[12:16]
			resp := binary.BigEndian.AppendUint32(nil, action)
			resp = append(resp, tid...)
			switch action {
			case actionConnect:
				resp = binary.BigEndian.AppendUint64(resp, 42)
			case actionScrape:
				f.scrapes.Add(1)
				if kind == "refuses" {
					resp = append(append(binary.BigEndian.AppendUint32(nil, actionError), tid...), "unregistered torrent"...)
					break
				}
				for i := 16; i+20 <= n; i += 20 {
					resp = binary.BigEndian.AppendUint32(resp, seeders[hex.EncodeToString(buf[i:i+20])])
					resp = binary.BigEndian.AppendUint32(resp, 0)
					resp = binary.BigEndian.AppendUint32(resp, 99)
				}
			}
			pc.WriteTo(resp, from)
		}
	}()
	return f
}

// fakeSource is a content id whose transport file lists the trackers given.
func fakeSource(t *testing.T, name string, trackers ...*fakeTracker) (id, infohash string, raw []byte) {
	t.Helper()
	dict := fixtureDict()
	dict["name"] = name
	var list []any
	for _, tr := range trackers {
		list = append(list, "udp://"+tr.addr+"/announce")
	}
	dict["trackers"] = list
	raw = transportFile(t, dict)
	s, err := readTransport(raw)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(raw)
	return hex.EncodeToString(sum[:]), s.Infohash, raw
}

func fakeChecker(t *testing.T, f http.Handler, file string) *Checker {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	c := New(Config{File: file, Hosts: []string{host, host, host}})
	c.trackerTimeout = 300 * time.Millisecond
	return c
}

func TestResolve(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		answer       string
		forgeID      bool
		wantErr      error // nil: none; errAny: some error other than ErrUnknown
		wantTorrents int32
		backingOff   bool
	}{
		{name: "signed", answer: "signed", wantTorrents: 1},
		{name: "unsigned but hashing to the id", answer: "hashed", wantTorrents: 1},
		{name: "an answer with no proof is a failed host", answer: "forged", forgeID: true, wantErr: errAny, wantTorrents: 3, backingOff: true},
		{name: "two empty answers mean an unknown id", answer: "empty", wantErr: ErrUnknown, wantTorrents: 2},
		{name: "busy hosts hold resolving back", answer: "busy", wantErr: errAny, wantTorrents: 3, backingOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			id, ih, raw := fakeSource(t, "NZAD agiLaL 1080p")
			if tc.forgeID {
				id = strings.Repeat("ab", 20)
			}
			f := &fakeAce{raw: raw, answer: tc.answer}
			c := fakeChecker(t, f, filepath.Join(t.TempDir(), "ids.json"))
			c.mu.Lock()
			defer c.mu.Unlock()
			s, err := c.swarm(context.Background(), id)
			switch {
			case tc.wantErr == nil && (err != nil || s.Infohash != ih),
				tc.wantErr == ErrUnknown && !errors.Is(err, ErrUnknown),
				tc.wantErr == errAny && (err == nil || errors.Is(err, ErrUnknown)):
				t.Fatalf("swarm %+v, error %v; want %v", s, err, tc.wantErr)
			}
			if n := f.torrents.Load(); n != tc.wantTorrents {
				t.Errorf("%d gettorrent requests, want %d", n, tc.wantTorrents)
			}
			if tc.answer == "busy" && time.Until(c.resolving.until) < time.Hour {
				t.Errorf("held back until %s, want the two hours the hosts asked for", c.resolving.until)
			}
			c.swarm(context.Background(), id)
			if again := f.torrents.Load() - tc.wantTorrents; again != 0 {
				t.Errorf("asking again made %d gettorrent requests, want none: resolved, unknown and backing off are all remembered", again)
			}
			if (c.resolving.wait("") != nil) != tc.backingOff {
				t.Errorf("backing off %t, want %t", c.resolving.wait("") != nil, tc.backingOff)
			}
		})
	}
}

var errAny = errors.New("any error but ErrUnknown")

func TestSeeded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		trackers    []string // per tracker: silent, refuses, none (0 seeders) or seeds
		want        string   // seeded, unseeded, or empty when unknown
		wantErr     bool
		wantScrapes int32
	}{
		{name: "seeders on a tracker", trackers: []string{"none", "seeds"}, want: "seeded", wantScrapes: 2},
		{name: "none on every tracker that answers", trackers: []string{"silent", "none", "none"}, want: "unseeded", wantScrapes: 2},
		{name: "no more than three answering trackers", trackers: []string{"none", "none", "none", "seeds"}, want: "unseeded", wantScrapes: 3},
		{name: "a refusal is no answer", trackers: []string{"refuses", "none"}, want: "unseeded", wantScrapes: 2},
		{name: "no tracker answers", trackers: []string{"silent", "silent"}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var trs []*fakeTracker
			for _, kind := range tc.trackers {
				seeders := map[string]uint32{}
				if kind == "seeds" {
					seeders[fixtureInfohash] = 5
				}
				trs = append(trs, newFakeTracker(t, seeders, kind))
			}
			id, _, raw := fakeSource(t, fixtureDict()["name"].(string), trs...)
			c := fakeChecker(t, &fakeAce{raw: raw, answer: "hashed"}, filepath.Join(t.TempDir(), "ids.json"))
			got, err := c.Seeded(context.Background(), []string{id})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error %v, want one %t", err, tc.wantErr)
			}
			verdict := map[bool]string{true: "seeded", false: "unseeded"}
			if v, ok := got[id]; ok && verdict[v] != tc.want || !ok && tc.want != "" {
				t.Errorf("seeded %v, want %q", got, tc.want)
			}
			var scrapes int32
			for _, tr := range trs {
				scrapes += tr.scrapes.Load()
			}
			if scrapes != tc.wantScrapes {
				t.Errorf("%d scrapes, want %d", scrapes, tc.wantScrapes)
			}
			for i, kind := range tc.trackers {
				if held := c.trackers[trs[i].addr]; held != nil && (held.wait("") != nil) != (kind == "silent") {
					t.Errorf("tracker %d (%s) held back %t, want only a silent one", i, kind, held.wait("") != nil)
				}
			}
			start := time.Now()
			c.Seeded(context.Background(), []string{id})
			if took := time.Since(start); took > c.trackerTimeout {
				t.Errorf("the next pass took %s, want the silent trackers left out", took)
			}
		})
	}
}

func TestOneScrapeAsksForEverySourceOfATrackerAndTheFileIsKept(t *testing.T) {
	t.Parallel()
	_, ihA, _ := fakeSource(t, "NZAD agiLaL 1080p")
	tr := newFakeTracker(t, map[string]uint32{ihA: 3}, "none")
	idA, _, rawA := fakeSource(t, "NZAD agiLaL 1080p", tr)
	idB, _, rawB := fakeSource(t, "Kanal Uno 720p", tr)
	byID := map[string][]byte{idA: rawA, idB: rawB}
	var torrents atomic.Int32
	mirror := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		torrents.Add(1)
		fmt.Fprintf(w, `<response r="0"><torrent>%s</torrent></response>`, base64.StdEncoding.EncodeToString(byID[r.URL.Query().Get("pid")]))
	})
	file := filepath.Join(t.TempDir(), "ids.json")
	got, err := fakeChecker(t, mirror, file).Seeded(context.Background(), []string{idA, idB})
	if err != nil || !got[idA] || got[idB] || len(got) != 2 {
		t.Fatalf("seeded %v, %v; want the first seeded and the second not", got, err)
	}
	if n := tr.scrapes.Load(); n != 1 {
		t.Errorf("%d scrapes, want one for both sources", n)
	}
	if _, err := fakeChecker(t, mirror, file).Seeded(context.Background(), []string{idA, idB}); err != nil || torrents.Load() != 2 {
		t.Errorf("%d gettorrent requests after a restart (%v), want the two of the first pass only", torrents.Load(), err)
	}
}
