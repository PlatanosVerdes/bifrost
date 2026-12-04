package stream

import (
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/onair"
)

func TestASourceThatFailedToOpenIsHidden(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outcome string
		age     time.Duration
		failing time.Duration // since its failures in a row began, when longer than age
		air     onair.Status
		hideFor time.Duration
		want    string // the sources an open tries, in order
	}{
		{name: "hidden after it failed to open", outcome: "failed", want: "bc"},
		{name: "hidden while off air", outcome: "failed", air: off, want: "bc"},
		{name: "a probe that kept the playing source is no failure", outcome: "probed", want: "abc"},
		{name: "a source that played stays", outcome: "played", want: "abc"},
		{name: "back once the catalogue lists it live", outcome: "failed", air: liveAt(0.9), want: "bca"},
		{name: "back after hide_failed_for", outcome: "failed", age: 25 * time.Hour, want: "abc"},
		{name: "back after hide_failed_for since the first of its failures", outcome: "failed", failing: 25 * time.Hour, want: "bca"},
		{name: "hide_failed_for 0 tries it last, as before", outcome: "failed", hideFor: -1, want: "bca"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHub("http://engine")
			if tc.hideFor < 0 {
				h.tune(func(c *config.Config) { c.Sources.HideFailedFor = 0 })
			}
			h.onAirStatus = func(id string) onair.Status {
				if id == "a" {
					return tc.air
				}
				return onair.Status{}
			}
			h.noteSource("a", func(f *SourceFacts) {
				f.Outcome, f.SeenAt, f.Failed = tc.outcome, time.Now().Add(-tc.age), time.Now().Add(-max(tc.age, tc.failing))
			})
			if got, _ := h.openOrder("ch", []string{"a", "b", "c"}); strings.Join(got, "") != tc.want {
				t.Errorf("tries %v, want %q", got, tc.want)
			}
		})
	}
}

func TestAChannelWhoseSourcesAllFailedStillTriesThem(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	h.table.Set([]string{"zeta-uno-1080p"}, map[string]*catalog.Group{"zeta-uno-1080p": entry("Zeta Uno 1080p", "zeta", "a", "b", "c")})
	h.noteOutcome("b", "failed")
	h.noteOutcome("a", "failed")
	h.noteOutcome("c", "failed")
	h.noteSource("c", func(f *SourceFacts) { f.SeenAt = time.Now().Add(-failedLastFor - time.Minute) })
	p, ok := h.planFor(httptest.NewRequest("GET", "/channel/zeta-uno-1080p", nil))
	if got := strings.Join(p.sources, ""); !ok || got != "cab" {
		t.Errorf("plan %q (%t), want every source, the one that failed longest ago first", got, ok)
	}
	c := h.Channels()[0]
	if len(c.Sources) != 3 || c.Hidden != 0 {
		t.Errorf("page shows %d sources and %d hidden, want all three to pick from", len(c.Sources), c.Hidden)
	}
	for _, s := range c.Sources {
		if !s.Hidden {
			t.Errorf("source %s is not marked hidden although it is shown only because all are", s.ID)
		}
	}
}

func TestChannelsLeaveOutHiddenSourcesAndCountThem(t *testing.T) {
	ids := []string{"a000000000000000000000000000000000000000", "b000000000000000000000000000000000000000",
		"c000000000000000000000000000000000000000"}
	srv, h := newStatusProxy(t, &perIDEngine{}, ids...)
	h.noteOutcome(ids[0], "failed")
	var ch struct {
		Channels []ChannelInfo `json:"channels"`
	}
	getJSON(t, srv.URL+"/api/channels", &ch)
	c := ch.Channels[0]
	var shown []string
	var numbers []int
	for _, s := range c.Sources {
		shown, numbers = append(shown, s.ID), append(numbers, s.N)
		if s.Hidden {
			t.Errorf("source %s is marked hidden though it is shown in its own right", s.ID)
		}
	}
	if !slices.Equal(shown, ids[1:]) || !slices.Equal(c.IDs, ids[1:]) || c.Hidden != 1 {
		t.Errorf("sources %v, ids %v, hidden %d; want the two that did not fail and one hidden", shown, c.IDs, c.Hidden)
	}
	if !slices.Equal(numbers, []int{2, 3}) {
		t.Errorf("numbers %v, want each source's place in the playlist", numbers)
	}
}

func TestAHiddenSourceStaysHiddenAcrossARestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sources.json")
	before := newHub("http://engine")
	before.noteOutcome("dead", "failed")
	if err := before.saveFacts(path); err != nil {
		t.Fatal(err)
	}
	after := newHub("http://engine")
	after.LoadFacts(path)
	if got, _ := after.openOrder("ch", []string{"dead", "live"}); !slices.Equal(got, []string{"live"}) {
		t.Errorf("after a restart %v is shown, want only the source that never failed", got)
	}
}

func TestAProbePassesOverAHiddenSource(t *testing.T) {
	const hidden = "h000000000000000000000000000000000000000"
	engine := newSourceEngine(map[string]int{slowSource: 100, hidden: 4000, fastSource: 4000})
	srv, h := newSwitchingProxy(t, engine, slowSource, hidden, fastSource)
	h.noteOutcome(hidden, "failed")

	markers := watch(t, srv.URL+"/channel/channel-a-1080p", 5*time.Second, func(m string) bool { return strings.HasSuffix(m, "f") })
	if markers != "sf" {
		t.Errorf("played %q, want the slow source then the fast one", markers)
	}
	if n := engine.count(engine.opened, hidden); n != 0 {
		t.Errorf("the hidden source was opened %d times, want none while another is left", n)
	}
}

func TestARetestThatFailsKeepsTheFirstFailureOfAnOldRecord(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	first := time.Now().Add(-time.Hour)
	h.noteSource("a", func(f *SourceFacts) { f.Outcome, f.SeenAt = "failed", first })
	h.noteOutcome("a", "failed")
	if f := h.sourcesOf([]string{"a"})[0]; !f.Failed.Equal(first) || !f.SeenAt.After(first) {
		t.Errorf("facts %+v, want hidden since %s and tried now", f, first)
	}
}

func TestAFailureAfterTheHideRanOutHidesTheSourceAgain(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	long := time.Now().Add(-25 * time.Hour)
	h.noteSource("a", func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", long, long })
	h.noteOutcome("a", "failed")
	if got, _ := h.openOrder("ch", []string{"a", "b"}); !slices.Equal(got, []string{"b"}) {
		t.Errorf("tries %v, want the source hidden again by its new failure", got)
	}
}
