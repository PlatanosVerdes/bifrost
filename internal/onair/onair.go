// Package onair reads the engine's catalogue of live broadcasts, so bifrost knows which of its sources
// are on air before it spends a wait on one that is not.
package onair

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/guide"
)

type Verdict int8

// In the order Compare ranks them, with Unknown the zero value.
const (
	Live    Verdict = iota - 1
	Unknown         // not translated yet, or the catalogue could not be read
	Off             // the catalogue leaves it out
)

// Status is what the catalogue says of one source.
type Status struct {
	Availability float64
	Verdict      Verdict
}

// Compare puts live sources first, the most available first, then unknown ones, then those off air.
func (s Status) Compare(o Status) int {
	return cmp.Or(cmp.Compare(s.Verdict, o.Verdict), cmp.Compare(o.Availability, s.Availability))
}

// Airing is a Status as the API shows it: Live is absent while nothing is known.
type Airing struct {
	Availability float64 `json:"availability,omitempty"`
	Live         *bool   `json:"live,omitempty"`
}

func (s Status) Airing() Airing {
	if s.Verdict == Unknown {
		return Airing{}
	}
	live := s.Verdict == Live
	return Airing{Availability: s.Availability, Live: &live}
}

type entry struct {
	name  string
	items []item
}

type item struct {
	infohash     string
	availability float64
}

const (
	retryFailed  = 30 * time.Minute // an infohash the engine cannot translate, or the engine after three failed requests in a row, waits this long
	failedInARow = 3
	saveEvery    = 25 // content ids learnt between two writes of the cache
	searchPage   = 1000
	searchPages  = 50
	// The engine gives up on an infohash it cannot load after 30 s and says so; waiting less took that
	// answer for an engine that is down.
	clientTimeout = 60 * time.Second
)

// errNoContentID is the engine's own answer that it cannot translate an infohash, unlike a request
// that failed on the way.
var errNoContentID = errors.New("get_content_id has no content id")

type Config struct {
	Engine   string
	File     string                // the infohash -> content id cache
	Settings func() *config.Config // nil reads the defaults
	Channels func() []string       // the channel names bifrost carries, translated first
}

// Catalogue keys the engine's live broadcasts by infohash, and bifrost knows content ids: it asks the
// engine for each one's content id in the background, once, and keeps them on disk.
type Catalogue struct {
	base     string
	file     string
	client   *http.Client
	settings func() *config.Config
	channels func() []string
	pause    time.Duration // between two translations, so a cold start does not flood the engine
	wake     chan struct{}

	mu      sync.Mutex
	entries []entry // the last read; nil when it failed
	readAt  time.Time
	readErr string
	ids     map[string]string    // infohash -> content id; they never change
	known   map[string]bool      // every content id in ids, kept by remember
	failed  map[string]time.Time // infohashes the engine answered it cannot translate, and when
	onAir   map[string]float64   // infohash -> availability, from entries
	live    map[string]float64   // content id -> availability, from entries
	pending int                  // broadcasts in entries with no content id that the engine has not refused one
}

func New(cfg Config) *Catalogue {
	c := &Catalogue{base: cfg.Engine, file: cfg.File, client: &http.Client{Timeout: clientTimeout},
		settings: cfg.Settings, channels: cfg.Channels, pause: time.Second, wake: make(chan struct{}, 1),
		ids: map[string]string{}, known: map[string]bool{}, failed: map[string]time.Time{}}
	if c.settings == nil {
		c.settings = config.Default
	}
	if c.channels == nil {
		c.channels = func() []string { return nil }
	}
	var cached map[string]string
	if b, err := os.ReadFile(c.file); err == nil {
		if err := json.Unmarshal(b, &cached); err != nil {
			log.Printf("[onair] %s: %v, translating again", c.file, err)
		}
	}
	for h, id := range cached {
		c.remember(h, id)
	}
	return c
}

// Status is Unknown unless the catalogue was read lately: with no catalogue bifrost behaves as it did.
func (c *Catalogue) Status(id string) Status {
	s := c.settings().Catalogue
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" || !s.Enabled || c.entries == nil || time.Since(c.readAt) > 2*s.Refresh {
		return Status{}
	}
	if a, ok := c.live[id]; ok {
		return Status{Availability: a, Verdict: Live}
	}
	// A content id that was never translated may be one of the broadcasts not translated yet.
	if c.known[id] || c.pending == 0 {
		return Status{Verdict: Off}
	}
	return Status{}
}

// Summary is the last read for /api/status.
type Summary struct {
	ReadAt     time.Time `json:"read_at,omitzero"`
	Error      string    `json:"error,omitempty"`
	Broadcasts int       `json:"broadcasts"`
	Translated int       `json:"translated"` // of them, those whose content id is known
}

func (c *Catalogue) Summary() Summary {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := Summary{ReadAt: c.readAt, Error: c.readErr}
	for _, e := range c.entries {
		for _, it := range e.items {
			out.Broadcasts++
			if c.ids[it.infohash] != "" {
				out.Translated++
			}
		}
	}
	return out
}

// Run reads the catalogue every catalogue.refresh while it is enabled, and translates in the background.
func (c *Catalogue) Run(ctx context.Context) {
	go c.translate(ctx)
	for {
		s := c.settings().Catalogue
		if s.Enabled {
			c.refresh(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Refresh):
		}
	}
}

func (c *Catalogue) refresh(ctx context.Context) {
	entries, err := c.read(ctx)
	if err == nil && len(entries) == 0 {
		err = errors.New("no live broadcasts")
	}
	if err != nil {
		log.Printf("[onair] reading the catalogue: %v", err)
	}
	c.mu.Lock()
	c.entries, c.readAt, c.readErr = entries, time.Now(), ""
	if err != nil {
		c.entries, c.readErr = nil, err.Error()
	}
	c.judge()
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// judge rebuilds what Status answers from after a read; c.mu is held.
func (c *Catalogue) judge() {
	c.onAir, c.live, c.pending = map[string]float64{}, map[string]float64{}, 0
	for _, e := range c.entries {
		for _, it := range e.items {
			c.onAir[it.infohash] = max(c.onAir[it.infohash], it.availability)
		}
	}
	for h, a := range c.onAir {
		if id := c.ids[h]; id != "" {
			c.live[id] = max(c.live[id], a)
		} else if _, failed := c.failed[h]; !failed {
			c.pending++
		}
	}
	if c.entries != nil {
		maps.DeleteFunc(c.failed, func(h string, _ time.Time) bool { _, ok := c.onAir[h]; return !ok })
	}
}

// learn takes one translation into what judge built, without a rebuild; c.mu is held. A request that
// failed on the way leaves the broadcast pending, so a live source is never judged off for it.
func (c *Catalogue) learn(h, id string, err error) {
	if err != nil && !errors.Is(err, errNoContentID) {
		return
	}
	_, failedBefore := c.failed[h]
	a, inRead := c.onAir[h]
	if inRead && !failedBefore && c.ids[h] == "" {
		c.pending--
	}
	if err != nil {
		c.failed[h] = time.Now()
		return
	}
	delete(c.failed, h)
	c.remember(h, id)
	if inRead {
		c.live[id] = max(c.live[id], a)
	}
}

func (c *Catalogue) remember(h, id string) {
	c.ids[h], c.known[id] = id, true
}

// missing lists the infohashes still to translate: those named like a channel bifrost carries first.
func (c *Catalogue) missing() []string {
	names := map[string]bool{}
	for _, n := range c.channels() {
		names[guide.NormName(n, false)] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var named, rest []string
	queued := map[string]bool{}
	for _, e := range c.entries {
		mine := names[guide.NormName(e.name, false)]
		for _, it := range e.items {
			if c.ids[it.infohash] != "" || queued[it.infohash] || time.Since(c.failed[it.infohash]) < retryFailed {
				continue
			}
			queued[it.infohash] = true
			if mine {
				named = append(named, it.infohash)
			} else {
				rest = append(rest, it.infohash)
			}
		}
	}
	return slices.Concat(named, rest)
}

func (c *Catalogue) translate(ctx context.Context) {
	var resting time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		}
		if time.Now().Before(resting) || !c.settings().Catalogue.Enabled {
			continue
		}
		if !c.translateMissing(ctx) {
			log.Printf("[onair] the engine failed %d translations in a row, resting %s", failedInARow, retryFailed)
			resting = time.Now().Add(retryFailed)
		}
	}
}

// translateMissing asks for each missing content id in turn; false when the engine failed too many in a row.
func (c *Catalogue) translateMissing(ctx context.Context) bool {
	learnt, inARow := 0, 0
	defer func() {
		if learnt > 0 {
			c.save()
		}
	}()
	for _, h := range c.missing() {
		if ctx.Err() != nil || !c.settings().Catalogue.Enabled {
			return true
		}
		id, err := c.contentID(ctx, h)
		c.mu.Lock()
		c.learn(h, id, err)
		c.mu.Unlock()
		switch {
		case errors.Is(err, errNoContentID):
			inARow = 0
		case err != nil:
			log.Printf("[onair] translating %s: %v", h, err)
			if inARow++; inARow == failedInARow {
				return false
			}
		default:
			inARow = 0
			if learnt++; learnt%saveEvery == 0 {
				c.save()
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(c.pause):
		}
	}
	return true
}

func (c *Catalogue) save() {
	c.mu.Lock()
	b, err := json.Marshal(c.ids)
	c.mu.Unlock()
	if err == nil {
		tmp := c.file + ".tmp"
		if err = os.WriteFile(tmp, b, 0o644); err == nil {
			err = os.Rename(tmp, c.file)
		}
	}
	if err != nil {
		log.Printf("[onair] saving %s: %v", c.file, err)
	}
}

// read pages through the engine's search, which lists every live broadcast.
func (c *Catalogue) read(ctx context.Context) ([]entry, error) {
	var out []entry
	total := -1
	for page := 0; total < 0 || len(out) < total; page++ {
		if page == searchPages {
			return nil, fmt.Errorf("read %d of %d broadcasts in %d pages", len(out), total, page)
		}
		var body struct {
			Result *struct {
				Total   int `json:"total"`
				Results []struct {
					Name  text `json:"name"`
					Items []struct {
						Infohash     string  `json:"infohash"`
						Availability float64 `json:"availability"`
					} `json:"items"`
				} `json:"results"`
			} `json:"result"`
			Error string `json:"error"`
		}
		if err := c.get(ctx, fmt.Sprintf("/search?page_size=%d&page=%d", searchPage, page), &body); err != nil {
			return nil, err
		}
		if body.Result == nil {
			return nil, fmt.Errorf("search: %s", body.Error)
		}
		total = body.Result.Total
		// The engine may hand out fewer than page_size, so only an empty page ends the read early.
		if len(body.Result.Results) == 0 {
			break
		}
		for _, r := range body.Result.Results {
			e := entry{name: string(r.Name)}
			for _, it := range r.Items {
				if it.Infohash != "" && it.Availability > 0 {
					e.items = append(e.items, item{infohash: it.Infohash, availability: it.Availability})
				}
			}
			out = append(out, e)
		}
	}
	return out, nil
}

func (c *Catalogue) contentID(ctx context.Context, infohash string) (string, error) {
	var body struct {
		Result *struct {
			ContentID string `json:"content_id"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := c.get(ctx, "/server/api?api_version=3&method=get_content_id&infohash="+url.QueryEscape(infohash), &body); err != nil {
		return "", err
	}
	if body.Result == nil || body.Result.ContentID == "" {
		return "", fmt.Errorf("%w: %s", errNoContentID, engineError(body.Error))
	}
	return body.Result.ContentID, nil
}

// engineError reads the engine's error, a string or {"code": 0, "message": "..."}.
func engineError(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	return string(raw)
}

func (c *Catalogue) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// text takes a JSON string or number: the engine sends a channel called "24" as 24.
type text string

func (t *text) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = text(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*t = text(n.String())
	return nil
}
