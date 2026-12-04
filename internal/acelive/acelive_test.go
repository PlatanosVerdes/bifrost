package acelive

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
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

func TestInfohashHashesTheKeysInOrderIncludingProviderSid(t *testing.T) {
	t.Parallel()
	got, err := infohash(transportFile(t, fixtureDict()))
	if err != nil {
		t.Fatal(err)
	}
	if got != fixtureInfohash {
		t.Errorf("infohash %s, want %s (without provider_sid it would be %s)", got, fixtureInfohash, fixtureInfohashWithoutSid)
	}
}

func TestInfohashRejectsWhatIsNoTransportFile(t *testing.T) {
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
			if _, err := infohash(tc.raw); !errors.Is(err, errTransport) {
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

// fakeAce serves gettorrent and the index, counting the requests to each.
type fakeAce struct {
	raw       []byte
	answer    string // signed, hashed (unsigned, the file hashes to the id), forged, empty, busy
	index     []string
	indexFail bool
	torrents  atomic.Int32
	indexes   atomic.Int32
}

func (f *fakeAce) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/gettorrent":
		f.torrents.Add(1)
		q := r.URL.Query()
		want := q.Get("_s")
		q.Del("_s")
		if sign(q) != want {
			http.Error(w, "bad signature", http.StatusForbidden)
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
	case "/all":
		f.indexes.Add(1)
		if f.indexFail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		var items []string
		for _, ih := range f.index {
			items = append(items, fmt.Sprintf(`{"infohash":%q,"availability":0.9,"name":"NZAD agiLaL 1080p"}`, ih))
		}
		fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
	default:
		http.NotFound(w, r)
	}
}

func fakeChecker(t *testing.T, f *fakeAce, file string) *Checker {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	return New(Config{File: file, Hosts: []string{host, host, host}, IndexURL: srv.URL + "/all"})
}

func TestListed(t *testing.T) {
	t.Parallel()
	const otherInfohash = "42e959bffd0dd0f138dd03abf387b4284ece7e30"
	for _, tc := range []struct {
		name         string
		answer       string
		index        []string
		indexFail    bool
		forgeID      bool
		want         bool
		wantErr      error // nil: none; errAny: some error other than ErrUnknown
		wantTorrents int32
		backingOff   bool
	}{
		{name: "signed and listed", answer: "signed", index: []string{otherInfohash, strings.ToUpper(fixtureInfohash)}, want: true, wantTorrents: 1},
		{name: "unsigned but hashing to the id", answer: "hashed", index: []string{fixtureInfohash}, want: true, wantTorrents: 1},
		{name: "resolved and not listed", answer: "signed", index: []string{otherInfohash}, wantTorrents: 1},
		{name: "an answer with no proof is a failed host", answer: "forged", forgeID: true, index: []string{fixtureInfohash}, wantErr: errAny, wantTorrents: 3, backingOff: true},
		{name: "two empty answers mean an unknown id", answer: "empty", wantErr: ErrUnknown, wantTorrents: 2},
		{name: "busy hosts hold resolving back", answer: "busy", wantErr: errAny, wantTorrents: 3, backingOff: true},
		{name: "the index failing leaves nothing known", answer: "signed", indexFail: true, wantErr: errAny, wantTorrents: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := transportFile(t, fixtureDict())
			sum := sha1.Sum(raw)
			id := hex.EncodeToString(sum[:])
			if tc.forgeID {
				id = strings.Repeat("ab", 20)
			}
			f := &fakeAce{raw: raw, answer: tc.answer, index: tc.index, indexFail: tc.indexFail}
			c := fakeChecker(t, f, filepath.Join(t.TempDir(), "ids.json"))
			got, err := c.Listed(context.Background(), id)
			switch {
			case tc.wantErr == nil && err != nil, tc.wantErr == ErrUnknown && !errors.Is(err, ErrUnknown),
				tc.wantErr == errAny && (err == nil || errors.Is(err, ErrUnknown)):
				t.Fatalf("error %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("listed %t, want %t", got, tc.want)
			}
			if n := f.torrents.Load(); n != tc.wantTorrents {
				t.Errorf("%d gettorrent requests, want %d", n, tc.wantTorrents)
			}
			if tc.answer == "busy" && time.Until(c.resolving.until) < time.Hour {
				t.Errorf("held back until %s, want the two hours the hosts asked for", c.resolving.until)
			}
			c.Listed(context.Background(), id)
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

func TestAResolvedIDIsKeptOnDiskAndTheIndexReadOncePerPass(t *testing.T) {
	t.Parallel()
	raw := transportFile(t, fixtureDict())
	sum := sha1.Sum(raw)
	id := hex.EncodeToString(sum[:])
	file := filepath.Join(t.TempDir(), "ids.json")
	f := &fakeAce{raw: raw, answer: "signed", index: []string{fixtureInfohash}}
	if _, err := fakeChecker(t, f, file).Listed(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	restarted := fakeChecker(t, f, file)
	for range 3 {
		if listed, err := restarted.Listed(context.Background(), id); err != nil || !listed {
			t.Fatalf("listed %t, %v after a restart; want true", listed, err)
		}
	}
	if n, m := f.torrents.Load(), f.indexes.Load(); n != 1 || m != 2 {
		t.Errorf("%d gettorrent and %d index requests, want 1 (the id cached on disk) and one index per checker", n, m)
	}
	restarted.indexAt = time.Now().Add(-indexFor)
	restarted.Listed(context.Background(), id)
	if m := f.indexes.Load(); m != 3 {
		t.Errorf("%d index requests, want the index read again once it is old", m)
	}
}
