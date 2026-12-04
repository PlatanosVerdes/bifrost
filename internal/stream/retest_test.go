package stream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/catalog"
	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/onair"
)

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

func retestHub(t *testing.T, engine http.Handler, ids ...string) *Hub {
	t.Helper()
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	h := newHub(srv.URL)
	h.tune(shortWaits)
	h.table.Set([]string{"nzad-agilal-1080p"}, map[string]*catalog.Group{"nzad-agilal-1080p": entry("NZAD agiLaL 1080p", "nzad", ids...)})
	return h
}

func TestRetestShowsASourceThatGivesVideoAndKeepsADeadOneHidden(t *testing.T) {
	engine := newSourceEngine(map[string]int{slowSource: 100, fastSource: 100})
	engine.dead[slowSource] = true
	counter := &sessionCounter{Handler: engine}
	h := retestHub(t, counter, "v000000000000000000000000000000000000000", slowSource, fastSource)
	h.onAirStatus = func(id string) onair.Status {
		if id == slowSource {
			return off
		}
		return onair.Status{}
	}
	firstFailed := time.Now().Add(-time.Hour)
	for _, id := range []string{slowSource, fastSource} {
		h.noteSource(id, func(f *SourceFacts) { f.Outcome, f.SeenAt, f.Failed = "failed", firstFailed, firstFailed })
	}
	if got := h.hiddenSources(); len(got) != 2 || got[0].id != fastSource {
		t.Fatalf("retests %v, want the source the catalogue cannot tell about before the one off air", got)
	}

	h.retestHidden()
	settings := h.settings()
	h.mu.Lock()
	fast, slow, retesting := *h.facts[fastSource], *h.facts[slowSource], h.retesting
	h.mu.Unlock()
	if fast.hidden(settings.Sources.HideFailedFor, onair.Status{}) || fast.Outcome != "probed" {
		t.Errorf("the source that gave video is %+v, want it shown again", fast)
	}
	if !slow.hidden(settings.Sources.HideFailedFor, off) || !slow.SeenAt.After(firstFailed) || !slow.Failed.Equal(firstFailed) {
		t.Errorf("the dead source is %+v, want it still hidden, tried now and hidden since its first failure", slow)
	}
	if counter.max != 1 || retesting {
		t.Errorf("%d sessions at once, retesting %t after the pass; want one at a time and the engine released", counter.max, retesting)
	}
}

func TestRetestLeavesTheEngineToEverythingElse(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		busy func(h *Hub)
	}{
		{name: "retest_hidden_every 0", busy: func(h *Hub) { h.tune(func(c *config.Config) { c.Sources.RetestHiddenEvery = 0 }) }},
		{name: "a probe or a pick is running", busy: func(h *Hub) { h.probing = "other" }},
		{name: "a check is running", busy: func(h *Hub) { h.surveys["other"] = &SurveyState{Slug: "other"} }},
		{name: "a channel is looking for its first video", busy: func(h *Hub) { h.streams["channel:other"] = &stream{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := newSourceEngine(map[string]int{fastSource: 100})
			h := retestHub(t, engine, slowSource, fastSource)
			h.noteOutcome(fastSource, "failed")
			tc.busy(h)
			h.retestHidden()
			if n := engine.count(engine.opened, fastSource); n != 0 {
				t.Errorf("the hidden source was opened %d times, want none", n)
			}
		})
	}
}

func TestCheckSourcesSkipsHiddenOnes(t *testing.T) {
	t.Parallel()
	h := newHub("http://127.0.0.1:1")
	h.thumbs = &thumbs{dir: t.TempDir(), ffmpeg: "false", taken: map[string]time.Time{}, tried: map[string]time.Time{}}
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
	h := retestHub(t, newSourceEngine(nil), slowSource, fastSource)
	h.noteOutcome(slowSource, "failed")
	h.noteOutcome(fastSource, "failed")
	if got := h.hiddenSources(); len(got) != 2 {
		t.Errorf("retests %v, want both sources of a channel whose every source is hidden", got)
	}
}

func TestARetestIsCutShortWhenAProbeStarts(t *testing.T) {
	engine := newSourceEngine(nil)
	engine.dead[fastSource] = true
	h := retestHub(t, engine, slowSource, fastSource)
	h.tune(func(c *config.Config) { c.Waits.Source = 5 * time.Second })
	h.noteOutcome(fastSource, "failed")
	tried := h.sourcesOf([]string{fastSource})[0].SeenAt
	time.AfterFunc(300*time.Millisecond, func() {
		h.mu.Lock()
		h.probing = "other"
		h.mu.Unlock()
	})
	start := time.Now()
	h.retestHidden()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("the retest held the engine %s after the probe started", took)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if f := h.facts[fastSource]; !f.SeenAt.Equal(tried) || h.retesting {
		t.Errorf("facts %+v, retesting %t; want nothing recorded of a cut retest and the engine released", f, h.retesting)
	}
}
