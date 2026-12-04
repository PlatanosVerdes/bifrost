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

	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/config"
)

// fakeSeeded answers from a table, recording the ids asked about.
type fakeSeeded struct {
	seeded map[string]bool
	err    error
	asked  []string
}

func (f *fakeSeeded) check(_ context.Context, ids []string) (map[string]bool, error) {
	f.asked = append(f.asked, ids...)
	return f.seeded, f.err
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

func TestRetest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		seeded      map[string]bool
		err         error
		engine      bool // false: the test fails if anything reaches the engine
		dead        bool
		noFFmpeg    bool
		busy        func(h *Hub)
		wantOutcome string
		wantTried   bool // its last try moved
	}{
		{name: "seeded and gives video: shown again", seeded: map[string]bool{fastSource: true}, engine: true, wantOutcome: "probed", wantTried: true},
		{name: "no seeders: hidden, no engine", seeded: map[string]bool{fastSource: false}, wantOutcome: "failed", wantTried: true},
		{name: "seeded but no video: hidden", seeded: map[string]bool{fastSource: true}, engine: true, dead: true, wantOutcome: "failed", wantTried: true},
		{name: "no tracker answered: untouched", seeded: map[string]bool{}, wantOutcome: "failed"},
		{name: "the check failed: untouched", err: errors.New("scraping trackers held back"), wantOutcome: "failed"},
		{name: "seeded while a probe runs: untouched", seeded: map[string]bool{fastSource: true}, busy: func(h *Hub) { h.probing = "other" }, wantOutcome: "failed"},
		{name: "seeded while a check runs: untouched", seeded: map[string]bool{fastSource: true}, busy: func(h *Hub) { h.surveys["other"] = &SurveyState{Slug: "other"} }, wantOutcome: "failed"},
		{name: "seeded while a channel opens: untouched", seeded: map[string]bool{fastSource: true}, busy: func(h *Hub) { h.streams["channel:other"] = &stream{} }, wantOutcome: "failed"},
		{name: "seeded with no ffmpeg: untouched", seeded: map[string]bool{fastSource: true}, noFFmpeg: true, wantOutcome: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var engine http.Handler
			var counter *sessionCounter
			if tc.engine {
				e := newSourceEngine(map[string]int{fastSource: 100})
				e.dead[fastSource] = tc.dead
				counter = &sessionCounter{Handler: e}
				engine = counter
			}
			h := retestHub(t, engine, slowSource, fastSource)
			if !tc.noFFmpeg {
				h.thumbs = testThumbs(t)
			}
			fake := &fakeSeeded{seeded: tc.seeded, err: tc.err}
			h.seeded = fake.check
			firstFailed := time.Now().Add(-time.Hour)
			h.noteSource(fastSource, func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", firstFailed, firstFailed })
			if tc.busy != nil {
				tc.busy(h)
			}

			h.retestHidden(context.Background())
			if !slices.Equal(fake.asked, []string{fastSource}) {
				t.Errorf("asked about %v, want only the hidden source", fake.asked)
			}
			got := h.sourcesOf([]string{fastSource})[0]
			if got.Outcome != tc.wantOutcome || got.SeenAt.After(firstFailed) != tc.wantTried {
				t.Errorf("facts %+v, want outcome %s and tried now %t", got, tc.wantOutcome, tc.wantTried)
			}
			if got.Outcome == "failed" && !got.Failed.Equal(firstFailed) {
				t.Errorf("failing since %s, want its first failure kept", got.Failed)
			}
			if counter != nil && counter.max > 1 || h.retesting {
				t.Errorf("retesting %t after the pass, or more than one session at once", h.retesting)
			}
		})
	}
}

func TestARetestOpenIsCutShortWhenAProbeStarts(t *testing.T) {
	t.Parallel()
	engine := newSourceEngine(nil)
	engine.dead[fastSource] = true
	h := retestHub(t, engine, slowSource, fastSource)
	h.tune(func(c *config.Config) { c.Waits.Source = 5 * time.Second })
	h.thumbs = testThumbs(t)
	h.seeded = (&fakeSeeded{seeded: map[string]bool{fastSource: true}}).check
	h.noteOutcome(fastSource, "failed")
	tried := h.sourcesOf([]string{fastSource})[0].SeenAt
	time.AfterFunc(300*time.Millisecond, func() {
		h.mu.Lock()
		h.probing = "other"
		h.mu.Unlock()
	})
	start := time.Now()
	h.retestHidden(context.Background())
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the retest held the engine %s after the probe started", took)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := h.facts[fastSource]; !f.SeenAt.Equal(tried) || h.retesting {
		t.Errorf("facts %+v, retesting %t; want nothing recorded of a cut open and the engine released", f, h.retesting)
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

func TestARetestRecordsNothingOfASourceNoLongerHidden(t *testing.T) {
	t.Parallel()
	h := newHub("http://engine")
	past := time.Now().Add(-25 * time.Hour)
	h.noteSource(idA, func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", past, past })
	h.noteRetestFailed(idA)
	if f := h.sourcesOf([]string{idA})[0]; !f.Failed.Equal(past) || !f.SeenAt.Equal(past) {
		t.Errorf("facts %+v, want its first failure kept so it is not hidden for another hide_failed_for", f)
	}
}
