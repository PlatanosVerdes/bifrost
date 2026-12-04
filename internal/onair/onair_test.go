package onair

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
)

// engine serves pages of /search and translates infohashes "h<x>" to content ids "c<x>".
type engine struct {
	pages     [][]string // raw JSON of each page's results
	total     int
	failing   atomic.Bool
	translate atomic.Int32
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/search":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if e.failing.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		var results []string
		if page < len(e.pages) {
			results = e.pages[page]
		}
		fmt.Fprintf(w, `{"result":{"total":%d,"results":[%s]}}`, e.total, strings.Join(results, ","))
	case "/server/api":
		e.translate.Add(1)
		h := r.URL.Query().Get("infohash")
		if e.failing.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if strings.HasPrefix(h, "y") {
			fmt.Fprint(w, `{"error": {"code": 0, "message": "Cannot load transport file"}}`)
			return
		}
		if h == "" || h[0] != 'h' {
			fmt.Fprint(w, `{"result":null,"error":"unknown infohash"}`)
			return
		}
		fmt.Fprintf(w, `{"result":{"content_id":"c%s"}}`, h[1:])
	default:
		http.NotFound(w, r)
	}
}

func broadcast(name string, items ...string) string {
	var list []map[string]any
	for _, h := range items {
		list = append(list, map[string]any{"infohash": h, "availability": 0.9, "bitrate": 100000, "categories": []string{"sport"}})
	}
	b, _ := json.Marshal(map[string]any{"name": json.RawMessage(name), "items": list})
	return string(b)
}

func newCatalogue(t *testing.T, e *engine, channels ...string) *Catalogue {
	t.Helper()
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	c := New(Config{Engine: srv.URL, File: filepath.Join(t.TempDir(), "infohashes.json"),
		Channels: func() []string { return channels }})
	c.pause = 0
	return c
}

func TestReadPagesThroughTheCatalogue(t *testing.T) {
	t.Parallel()
	first := make([]string, searchPage)
	for i := range first {
		first[i] = broadcast(fmt.Sprintf(`"Kanal %d"`, i), fmt.Sprintf("h%d", i))
	}
	e := &engine{total: searchPage + 2, pages: [][]string{first, {broadcast("24", "hlast"), broadcast(`"Zeta Uno"`, "hz")}}}
	c := newCatalogue(t, e)
	entries, err := c.read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != searchPage+2 {
		t.Fatalf("read %d broadcasts, want %d over two pages", len(entries), searchPage+2)
	}
	if last := entries[searchPage]; last.name != "24" || last.items[0].infohash != "hlast" || last.items[0].availability != 0.9 {
		t.Errorf("a numeric name read as %+v, want the name 24", last)
	}
}

func TestStatusTellsLiveUnknownAndOff(t *testing.T) {
	t.Parallel()
	read := []entry{{name: "NZAD agiLaL 1080p", items: []item{{"ha", 0.8}, {"hb", 1}}}, {name: "Zeta", items: []item{{"hx", 0.75}}}}
	for _, tc := range []struct {
		name     string
		ids      map[string]string
		failed   []string
		entries  []entry
		readAgo  time.Duration
		disabled bool
		want     map[string]Status
	}{
		{name: "partly translated", ids: map[string]string{"ha": "ca", "hb": "cb", "hgone": "cgone"}, entries: read,
			want: map[string]Status{"ca": {0.8, Live}, "cb": {1, Live}, "cgone": {Verdict: Off}, "cnew": {}, "": {}}},
		{name: "every broadcast translated", ids: map[string]string{"ha": "ca", "hb": "cb", "hx": "cx"}, entries: read,
			want: map[string]Status{"ca": {0.8, Live}, "cx": {0.75, Live}, "cnew": {Verdict: Off}}},
		{name: "a failed translation counts as done", ids: map[string]string{"ha": "ca", "hb": "cb"}, failed: []string{"hx"}, entries: read,
			want: map[string]Status{"cb": {1, Live}, "cnew": {Verdict: Off}}},
		{name: "catalogue failed", ids: map[string]string{"ha": "ca", "hgone": "cgone"},
			want: map[string]Status{"ca": {}, "cgone": {}}},
		{name: "stale read", ids: map[string]string{"ha": "ca", "hgone": "cgone"}, entries: read, readAgo: time.Hour,
			want: map[string]Status{"ca": {}, "cgone": {}}},
		{name: "disabled", ids: map[string]string{"ha": "ca", "hgone": "cgone"}, entries: read, disabled: true,
			want: map[string]Status{"ca": {}, "cgone": {}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			settings := config.Default()
			settings.Catalogue.Enabled = !tc.disabled
			c := New(Config{Settings: func() *config.Config { return settings }})
			c.entries, c.readAt = tc.entries, time.Now().Add(-tc.readAgo)
			for h, id := range tc.ids {
				c.remember(h, id)
			}
			for _, h := range tc.failed {
				c.failed[h] = time.Now()
			}
			c.judge()
			for id, want := range tc.want {
				if got := c.Status(id); got != want {
					t.Errorf("Status(%q) = %+v, want %+v", id, got, want)
				}
			}
		})
	}
}

func TestCompareRanksLiveThenUnknownThenOff(t *testing.T) {
	t.Parallel()
	list := []Status{{Verdict: Off}, {}, {0.8, Live}, {1, Live}}
	slices.SortStableFunc(list, Status.Compare)
	if want := []Status{{1, Live}, {0.8, Live}, {}, {Verdict: Off}}; !slices.Equal(list, want) {
		t.Errorf("sorted %+v, want %+v", list, want)
	}
	for _, tc := range []struct {
		s    Status
		want string
	}{{Status{}, `{}`}, {Status{1, Live}, `{"availability":1,"live":true}`}, {Status{Verdict: Off}, `{"live":false}`}} {
		if got, _ := json.Marshal(tc.s.Airing()); string(got) != tc.want {
			t.Errorf("%+v.Airing() = %s, want %s", tc.s, got, tc.want)
		}
	}
}

func TestTranslationTakesChannelNamesFirstAndIsCached(t *testing.T) {
	t.Parallel()
	e := &engine{total: 3, pages: [][]string{{broadcast(`"Other"`, "h1"), broadcast(`"NZAD agiLaL HD"`, "h2", "h3")}}}
	c := newCatalogue(t, e, "NZAD agiLaL 1080p")
	c.refresh(context.Background())
	if got := c.missing(); !slices.Equal(got, []string{"h2", "h3", "h1"}) {
		t.Errorf("translates %v first, want the channel's broadcasts before the rest", got)
	}
	if !c.translateMissing(context.Background()) {
		t.Fatal("the translation rested with an engine that answers")
	}
	if got := c.Status("c2"); got != (Status{0.9, Live}) {
		t.Errorf("Status(c2) = %+v, want live", got)
	}
	if got := c.Status("cdead"); got.Verdict != Off {
		t.Errorf("Status(cdead) = %+v, want off once every broadcast is translated", got)
	}

	again := New(Config{File: c.file})
	if again.ids["h1"] != "c1" || !again.known["c3"] {
		t.Errorf("after a restart the cache holds %v, want the three translations", again.ids)
	}
	if s := c.Summary(); s.Broadcasts != 3 || s.Translated != 3 || s.Error != "" {
		t.Errorf("summary %+v, want 3 of 3 translated", s)
	}
}

func TestTranslationRestsAfterFailuresInARow(t *testing.T) {
	t.Parallel()
	e := &engine{total: 5, pages: [][]string{{broadcast(`"A"`, "h1", "h2", "h3", "h4", "h5")}}}
	c := newCatalogue(t, e)
	c.refresh(context.Background())
	e.failing.Store(true)
	if c.translateMissing(context.Background()) {
		t.Error("kept translating against an engine that fails every call")
	}
	if got := e.translate.Load(); got != failedInARow {
		t.Errorf("asked the engine %d times, want %d before resting", got, failedInARow)
	}
	if got := c.missing(); !slices.Equal(got, []string{"h1", "h2", "h3", "h4", "h5"}) {
		t.Errorf("still to translate %v, want every one, a failed request settles nothing", got)
	}
	if _, err := os.Stat(c.file); !os.IsNotExist(err) {
		t.Errorf("the cache was written with nothing learnt: %v", err)
	}
}

func TestAFailedReadKnowsNothing(t *testing.T) {
	t.Parallel()
	e := &engine{total: 1, pages: [][]string{{broadcast(`"A"`, "h1")}}}
	c := newCatalogue(t, e)
	c.refresh(context.Background())
	c.translateMissing(context.Background())
	if got := c.Status("c1"); got.Verdict != Live {
		t.Fatalf("Status(c1) = %+v, want live", got)
	}
	e.failing.Store(true)
	c.refresh(context.Background())
	if got := c.Status("c1"); got != (Status{}) {
		t.Errorf("after a failed read Status(c1) = %+v, want unknown", got)
	}
	if s := c.Summary(); s.Error == "" {
		t.Error("the summary does not say the read failed")
	}
	e.failing.Store(false)
	e.pages = [][]string{{}}
	c.refresh(context.Background())
	if got := c.Status("c1"); got != (Status{}) {
		t.Errorf("after an empty read Status(c1) = %+v, want unknown", got)
	}
}

func TestAnInfohashTheEngineCannotTranslateIsSettled(t *testing.T) {
	t.Parallel()
	e := &engine{total: 5, pages: [][]string{{broadcast(`"A"`, "xbad1", "ybad1", "ybad2", "ybad3", "h1")}}}
	c := newCatalogue(t, e)
	c.refresh(context.Background())
	if !c.translateMissing(context.Background()) {
		t.Fatal("the engine's own answers that it cannot translate made the translation rest")
	}
	if got := c.missing(); len(got) != 0 {
		t.Errorf("still to translate %v, want the refused ones left for %s", got, retryFailed)
	}
	if got := c.Status("cother"); got.Verdict != Off {
		t.Errorf("Status(cother) = %+v, want off once every broadcast is translated or refused", got)
	}
}

func TestAFailedRequestLeavesTheBroadcastPending(t *testing.T) {
	t.Parallel()
	e := &engine{total: 2, pages: [][]string{{broadcast(`"A"`, "h1", "h2")}}}
	c := newCatalogue(t, e)
	c.refresh(context.Background())
	c.mu.Lock()
	c.learn("h1", "c1", nil)
	c.learn("h2", "", fmt.Errorf("timeout"))
	c.mu.Unlock()
	if got := c.Status("cother"); got != (Status{}) {
		t.Errorf("Status(cother) = %+v, want unknown while a broadcast could not be asked about", got)
	}
}

func TestReadGoesOnPastAShortPage(t *testing.T) {
	t.Parallel()
	e := &engine{total: 3, pages: [][]string{{broadcast(`"A"`, "h1"), broadcast(`"B"`, "h2")}, {broadcast(`"C"`, "h3")}}}
	entries, err := newCatalogue(t, e).read(context.Background())
	if err != nil || len(entries) != 3 {
		t.Errorf("read %d broadcasts (%v), want the three of both pages although the first was short", len(entries), err)
	}
}
