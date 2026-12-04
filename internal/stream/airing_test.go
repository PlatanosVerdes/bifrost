package stream

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/onair"
)

var off = onair.Status{Verdict: onair.Off}

func liveAt(a float64) onair.Status { return onair.Status{Availability: a, Verdict: onair.Live} }

func TestOrderRanksByTheCatalogueWithinTheRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		air     map[string]onair.Status // absent is unknown
		good    string
		failed  []string
		looping []string
		silent  []string
		want    string
	}{
		{name: "catalogue unreadable keeps the playlist order", want: "abcd"},
		{name: "catalogue unreadable keeps the last good first", good: "c", failed: []string{"a"}, want: "cbda"},
		{name: "live by availability, then unknown, then off", air: map[string]onair.Status{"b": liveAt(0.8), "c": liveAt(1), "d": off}, want: "cbad"},
		{name: "the last good stays first while live or unknown", good: "d", air: map[string]onair.Status{"a": liveAt(1)}, want: "dabc"},
		{name: "the last good goes last once off air", good: "a", air: map[string]onair.Status{"a": off, "c": liveAt(0.9)}, want: "cbda"},
		{name: "a failed source the catalogue lists goes before an off one", failed: []string{"a"}, air: map[string]onair.Status{"a": liveAt(1), "b": off}, want: "cdab"},
		{name: "a looping live source stays after unknown ones", looping: []string{"a"}, air: map[string]onair.Status{"a": liveAt(1)}, want: "bcda"},
		{name: "off air goes after a silent one", silent: []string{"b"}, air: map[string]onair.Status{"a": off}, want: "cdba"},
		{name: "every source off keeps the rules among them", good: "c", failed: []string{"b"},
			air: map[string]onair.Status{"a": off, "b": off, "c": off, "d": off}, want: "abcd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHub("http://engine")
			h.onAirStatus = func(id string) onair.Status { return tc.air[id] }
			h.lastGood["ch"] = tc.good
			for _, id := range tc.failed {
				h.noteOutcome(id, "failed")
			}
			for _, id := range tc.looping {
				h.noteSource(id, func(f *SourceFacts) { f.Loops, f.LoopedAt = 1, time.Now() })
			}
			for _, id := range tc.silent {
				h.noteSource(id, func(f *SourceFacts) { f.Height = 1080 })
			}
			if got := strings.Join(h.ordered("ch", []string{"a", "b", "c", "d"}), ""); got != tc.want {
				t.Errorf("order %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeCandidatesFollowTheCatalogue(t *testing.T) {
	t.Parallel()
	air := map[string]onair.Status{"b": off, "c": liveAt(0.8), "d": liveAt(1), "low2": liveAt(1)}
	pool := slices.Concat(byAiring([]string{"a", "b", "c", "d"}, air), byAiring([]string{"low1", "low2"}, air))
	if want := []string{"d", "c", "a", "b", "low2", "low1"}; !slices.Equal(pool, want) {
		t.Errorf("pool %v, want the channel's own sources by the catalogue before its lower versions", pool)
	}
	for _, tc := range []struct {
		name    string
		current string
		probed  []string
		want    string
	}{
		{name: "the most available first", current: "a", want: "d"},
		{name: "then the next live one", current: "a", probed: []string{"d"}, want: "c"},
		{name: "an off-air source is skipped while another is left", current: "a", probed: []string{"d", "c", "low2", "low1"}, want: "d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			at := map[string]time.Time{}
			for i, id := range tc.probed {
				at[id] = time.Unix(int64(i), 0)
			}
			avoid := map[string]bool{"b": true}
			if got := nextCandidate(pool, tc.current, at, avoid); got != tc.want {
				t.Errorf("candidate %q, want %q", got, tc.want)
			}
		})
	}
	if got := nextCandidate([]string{"a", "b"}, "a", nil, map[string]bool{"b": true}); got != "b" {
		t.Errorf("candidate %q, want the off-air one when it is the only other", got)
	}
}

func TestChannelsShowWhatTheCatalogueSays(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	h.table.Set([]string{"zeta-uno-1080p"}, map[string]*catalog.Group{"zeta-uno-1080p": entry("Zeta Uno 1080p", "zeta", "a", "b", "c")})
	h.onAirStatus = func(id string) onair.Status { return map[string]onair.Status{"a": liveAt(0.75), "b": off}[id] }
	b, err := json.Marshal(h.Channels()[0].Sources)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"id":"a","n":1,"availability":0.75,"live":true},{"id":"b","n":2,"live":false},{"id":"c","n":3}]`; string(b) != want {
		t.Errorf("sources %s, want %s", b, want)
	}
}
