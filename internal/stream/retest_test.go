package stream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/acelive"
	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/onair"
)

// fakeListed answers Listed from a table, recording the ids asked about.
type fakeListed struct {
	mu      sync.Mutex
	answers map[string]error // nil error: listed when in live
	live    map[string]bool
	asked   []string
	during  func(id string)
}

func (f *fakeListed) listed(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	f.asked = append(f.asked, id)
	f.mu.Unlock()
	if f.during != nil {
		f.during(id)
	}
	return f.live[id], f.answers[id]
}

// retestHub's engine is nil to fail the test if anything reaches it.
func retestHub(t *testing.T, engine http.Handler, ids ...string) *Hub {
	t.Helper()
	if engine == nil {
		engine = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("a retest asked the engine for %s", r.URL)
		})
	}
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	h := newHub(srv.URL)
	h.tune(shortWaits)
	h.table.Set([]string{"nzad-agilal-1080p"}, map[string]*catalog.Group{"nzad-agilal-1080p": entry("NZAD agiLaL 1080p", "nzad", ids...)})
	return h
}

func testThumbs(t *testing.T) *thumbs {
	return &thumbs{dir: t.TempDir(), ffmpeg: "false", taken: map[string]time.Time{}, tried: map[string]time.Time{}}
}

// sessionCounter records the most engine sessions open at once.
type sessionCounter struct {
	http.Handler
	mu        sync.Mutex
	open, max int
}

func (c *sessionCounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/ace/r/") {
		c.mu.Lock()
		c.open++
		c.max = max(c.max, c.open)
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			c.open--
			c.mu.Unlock()
		}()
	}
	c.Handler.ServeHTTP(w, r)
}

func TestRetestShowsAListedSourceAndKeepsAnUnlistedOneHidden(t *testing.T) {
	t.Parallel()
	h := retestHub(t, nil, "v000000000000000000000000000000000000000", slowSource, fastSource)
	h.onAirStatus = func(id string) onair.Status {
		if id == slowSource {
			return off
		}
		return onair.Status{}
	}
	fake := &fakeListed{live: map[string]bool{fastSource: true}}
	h.listedLive = fake.listed
	firstFailed := time.Now().Add(-time.Hour)
	for _, id := range []string{slowSource, fastSource} {
		h.noteSource(id, func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", firstFailed, firstFailed })
	}
	if got := h.hiddenSources(); len(got) != 2 || got[0].id != fastSource {
		t.Fatalf("retests %v, want the source the catalogue cannot tell about before the one off air", got)
	}

	h.retestHidden(context.Background())
	settings := h.settings()
	h.mu.Lock()
	fast, slow := *h.facts[fastSource], *h.facts[slowSource]
	h.mu.Unlock()
	if fast.hidden(settings.Sources.HideFailedFor, onair.Status{}) || fast.Outcome != "listed" || fast.Height != 0 {
		t.Errorf("the listed source is %+v, want it shown again as listed, with no picture made up", fast)
	}
	if !slow.hidden(settings.Sources.HideFailedFor, off) || !slow.SeenAt.After(firstFailed) || !slow.Failed.Equal(firstFailed) {
		t.Errorf("the unlisted source is %+v, want it still hidden, tried now and hidden since its first failure", slow)
	}
}

func TestRetestLeavesSourcesAsTheyAre(t *testing.T) {
	t.Parallel()
	outage := errors.New("resolving content ids held back")
	for _, tc := range []struct {
		name      string
		off       bool
		answers   map[string]error
		played    string // a source that plays while it is being retested
		wantAsked []string
		wantFacts map[string]string // id -> outcome after the pass; SeenAt moves only for a changed one
	}{
		{name: "retest_hidden_every 0", off: true, wantFacts: map[string]string{slowSource: "failed", fastSource: "failed"}},
		{name: "an id no server knows is left and the pass goes on", answers: map[string]error{slowSource: acelive.ErrUnknown},
			wantAsked: []string{slowSource, fastSource}, wantFacts: map[string]string{slowSource: "failed", fastSource: "listed"}},
		{name: "an outage stops the pass", answers: map[string]error{slowSource: outage},
			wantAsked: []string{slowSource}, wantFacts: map[string]string{slowSource: "failed", fastSource: "failed"}},
		{name: "a source that played meanwhile keeps that", played: slowSource,
			wantAsked: []string{slowSource, fastSource}, wantFacts: map[string]string{slowSource: "played", fastSource: "listed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := retestHub(t, nil, slowSource, fastSource)
			if tc.off {
				h.tune(func(c *config.Config) { c.Sources.RetestHiddenEvery = 0 })
			}
			fake := &fakeListed{answers: tc.answers, live: map[string]bool{fastSource: true}}
			fake.during = func(id string) {
				if id == tc.played {
					h.noteOutcome(id, "played")
				}
			}
			h.listedLive = fake.listed
			tried := time.Now().Add(-time.Hour)
			h.noteSource(slowSource, func(f *SourceFacts) { f.Outcome, f.SeenAt = "failed", tried.Add(-time.Minute) })
			h.noteSource(fastSource, func(f *SourceFacts) { f.Outcome, f.SeenAt = "failed", tried })

			h.retestHidden(context.Background())
			if !slices.Equal(fake.asked, tc.wantAsked) {
				t.Errorf("asked about %v, want %v", fake.asked, tc.wantAsked)
			}
			for id, want := range tc.wantFacts {
				if got := h.sourcesOf([]string{id})[0]; got.Outcome != want {
					t.Errorf("%s is %+v, want %s", short(id), got, want)
				} else if want == "failed" && time.Since(got.SeenAt) < time.Minute {
					t.Errorf("%s was tried %s, want it untouched", short(id), got.SeenAt)
				}
			}
		})
	}
}

func TestCheckSourcesSkipsHiddenOnes(t *testing.T) {
	t.Parallel()
	h := newHub("http://127.0.0.1:1")
	h.thumbs = testThumbs(t)
	h.table.Set([]string{"one"}, map[string]*catalog.Group{"one": {Name: "One", IDs: []string{idA, idB}}})
	h.noteOutcome(idA, "failed")
	req := httptest.NewRequest(http.MethodPost, "/api/channels/one/survey", nil)
	req.SetPathValue("slug", "one")
	rec := httptest.NewRecorder()
	h.ServeSurvey(rec, req)
	var body struct{ Checking int }
	json.NewDecoder(rec.Body).Decode(&body)
	if body.Checking != 1 {
		t.Errorf("checking %d sources, want only the one that is not hidden", body.Checking)
	}
}

func TestEveryHiddenSourceIsRetestedEvenWhenAChannelHasNoOther(t *testing.T) {
	t.Parallel()
	h := retestHub(t, nil, slowSource, fastSource)
	h.noteOutcome(slowSource, "failed")
	h.noteOutcome(fastSource, "failed")
	if got := h.hiddenSources(); len(got) != 2 {
		t.Errorf("retests %v, want both sources of a channel whose every source is hidden", got)
	}
}

func TestAListedSourceGetsItsThumbnailOnlyWhenTheEngineIsFree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		dead        bool
		noFFmpeg    bool
		busy        func(h *Hub)
		wantOpened  int
		wantOutcome string
	}{
		{name: "it gives video", wantOpened: 1, wantOutcome: "probed"},
		{name: "it gives none and stays shown", dead: true, wantOpened: -1, wantOutcome: "listed"},
		{name: "no ffmpeg, no thumbnail", noFFmpeg: true, wantOutcome: "listed"},
		{name: "a probe or a pick is running", busy: func(h *Hub) { h.probing = "other" }, wantOutcome: "listed"},
		{name: "a check is running", busy: func(h *Hub) { h.surveys["other"] = &SurveyState{Slug: "other"} }, wantOutcome: "listed"},
		{name: "a channel is looking for its first video", busy: func(h *Hub) { h.streams["channel:other"] = &stream{} }, wantOutcome: "listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := newSourceEngine(map[string]int{fastSource: 100})
			engine.dead[fastSource] = tc.dead
			counter := &sessionCounter{Handler: engine}
			h := retestHub(t, counter, slowSource, fastSource)
			if !tc.noFFmpeg {
				h.thumbs = testThumbs(t)
			}
			h.listedLive = (&fakeListed{live: map[string]bool{fastSource: true}}).listed
			h.noteOutcome(fastSource, "failed")
			if tc.busy != nil {
				tc.busy(h)
			}
			h.retestHidden(context.Background())
			opened := engine.count(engine.opened, fastSource)
			if tc.wantOpened >= 0 && opened != tc.wantOpened || tc.wantOpened < 0 && opened == 0 {
				t.Errorf("opened %d times, want %d (-1: at least once)", opened, tc.wantOpened)
			}
			if got := h.sourcesOf([]string{fastSource})[0].Outcome; got != tc.wantOutcome {
				t.Errorf("outcome %q, want %q", got, tc.wantOutcome)
			}
			if counter.max > 1 || h.retesting {
				t.Errorf("%d sessions at once, retesting %t after the pass; want one at a time and the engine released", counter.max, h.retesting)
			}
		})
	}
}

func TestAThumbnailIsCutShortWhenAProbeStarts(t *testing.T) {
	t.Parallel()
	engine := newSourceEngine(nil)
	engine.dead[fastSource] = true
	h := retestHub(t, engine, slowSource, fastSource)
	h.tune(func(c *config.Config) { c.Waits.Source = 5 * time.Second })
	h.thumbs = testThumbs(t)
	h.listedLive = (&fakeListed{live: map[string]bool{fastSource: true}}).listed
	h.noteOutcome(fastSource, "failed")
	time.AfterFunc(300*time.Millisecond, func() {
		h.mu.Lock()
		h.probing = "other"
		h.mu.Unlock()
	})
	start := time.Now()
	h.retestHidden(context.Background())
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the thumbnail held the engine %s after the probe started", took)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := h.facts[fastSource]; f.Outcome != "listed" || h.retesting {
		t.Errorf("facts %+v, retesting %t; want it still shown as listed and the engine released", f, h.retesting)
	}
}

func TestARetestRecordsNothingOfASourceNoLongerHidden(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	past := time.Now().Add(-25 * time.Hour)
	h.noteSource(idA, func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", past, past })
	if h.noteRetest(idA, false) {
		t.Error("noted a retest of a source past hide_failed_for")
	}
	if f := h.sourcesOf([]string{idA})[0]; !f.Failed.Equal(past) || !f.SeenAt.Equal(past) {
		t.Errorf("facts %+v, want its first failure kept so it is not hidden for another hide_failed_for", f)
	}
}
