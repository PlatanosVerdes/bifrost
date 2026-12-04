// Package acelive tells whether an AceStream content id is on air with plain HTTP, never opening it:
// it resolves the id to its infohash on AceStream's gettorrent mirrors, once, and looks that up in
// Ace's index of live channels. The protocol is as documented by aceclient
// (https://github.com/donmerendolo/aceclient).
package acelive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	DefaultIndexURL = "https://api.acestream.me/all?api_version=1&api_key=test_api_key"

	hostTimeout  = 8 * time.Second
	indexTimeout = 30 * time.Second
	indexFor     = 5 * time.Minute // one download serves a whole retest pass
	unknownFor   = 6 * time.Hour   // a content id no mirror knows is asked about again after this
	outageFirst  = 10 * time.Minute
	outageMax    = 2 * time.Hour
)

var ErrUnknown = errors.New("no AceStream server knows this content id")

type Config struct {
	File     string   // the content id -> infohash cache
	Hosts    []string // the gettorrent mirrors, host[:port]; nil uses AceStream's
	IndexURL string   // empty uses DefaultIndexURL
}

type Checker struct {
	file     string
	hosts    []string
	indexURL string
	client   *http.Client

	mu         sync.Mutex // held through each Listed, so one request at a time
	infohashes map[string]string
	unknown    map[string]time.Time // content id -> when to ask about it again
	index      map[string]bool      // the infohashes Ace lists live
	indexAt    time.Time
	first      int // the host to ask first: the last one that answered
	resolving  backoff
	indexing   backoff
}

func New(cfg Config) *Checker {
	c := &Checker{file: cfg.File, hosts: cfg.Hosts, indexURL: cfg.IndexURL, client: &http.Client{},
		infohashes: map[string]string{}, unknown: map[string]time.Time{}}
	if c.hosts == nil {
		c.hosts = defaultHosts()
	}
	if c.indexURL == "" {
		c.indexURL = DefaultIndexURL
	}
	if b, err := os.ReadFile(c.file); err == nil {
		if err := json.Unmarshal(b, &c.infohashes); err != nil {
			log.Printf("[acelive] %s: %v, resolving again", c.file, err)
			c.infohashes = map[string]string{}
		}
	}
	return c
}

// Listed says whether Ace's index lists the content id live. ErrUnknown when no server knows the
// id; any other error leaves nothing known, and an outage holds further requests back.
func (c *Checker) Listed(ctx context.Context, id string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ih, err := c.infohash(ctx, strings.ToLower(id))
	if err != nil {
		return false, err
	}
	index, err := c.liveIndex(ctx)
	if err != nil {
		return false, err
	}
	return index[ih], nil
}

// infohash never changes for a content id, so a resolved one is kept for good; c.mu is held.
func (c *Checker) infohash(ctx context.Context, id string) (string, error) {
	if ih := c.infohashes[id]; ih != "" {
		return ih, nil
	}
	if until, ok := c.unknown[id]; ok {
		if time.Now().Before(until) {
			return "", ErrUnknown
		}
		delete(c.unknown, id)
	}
	if err := c.resolving.wait("resolving content ids"); err != nil {
		return "", err
	}
	ih, err := c.resolve(ctx, id)
	c.resolving.record(ctx, err)
	switch {
	case errors.Is(err, ErrUnknown):
		c.unknown[id] = time.Now().Add(unknownFor)
		return "", err
	case err != nil:
		return "", fmt.Errorf("resolving %s: %w", id, err)
	}
	c.infohashes[id] = ih
	c.save()
	return ih, nil
}

// liveIndex is downloaded whole, so Ace does not learn which channel bifrost asks about; c.mu is held.
func (c *Checker) liveIndex(ctx context.Context) (map[string]bool, error) {
	if c.index != nil && time.Since(c.indexAt) < indexFor {
		return c.index, nil
	}
	if err := c.indexing.wait("reading Ace's index"); err != nil {
		return nil, err
	}
	b, err := c.get(ctx, c.indexURL, indexTimeout, 16<<20)
	var entries []struct {
		Infohash string `json:"infohash"`
	}
	if err == nil {
		err = json.Unmarshal(b, &entries)
	}
	if err == nil && len(entries) == 0 {
		err = errors.New("no live channels")
	}
	c.indexing.record(ctx, err)
	if err != nil {
		return nil, fmt.Errorf("reading Ace's index: %w", err)
	}
	c.index, c.indexAt = make(map[string]bool, len(entries)), time.Now()
	for _, e := range entries {
		c.index[strings.ToLower(e.Infohash)] = true
	}
	return c.index, nil
}

// save is called with c.mu held.
func (c *Checker) save() {
	b, err := json.Marshal(c.infohashes)
	if err == nil {
		tmp := c.file + ".tmp"
		if err = os.WriteFile(tmp, b, 0o644); err == nil {
			err = os.Rename(tmp, c.file)
		}
	}
	if err != nil {
		log.Printf("[acelive] saving %s: %v", c.file, err)
	}
}

// backoff holds requests to a service that failed: twice as long after each failure in a row, or
// as long as the service asked.
type backoff struct {
	until    time.Time
	failures int
}

func (b *backoff) wait(doing string) error {
	if left := time.Until(b.until); left > 0 {
		return fmt.Errorf("%s held back %s after failures", doing, left.Round(time.Second))
	}
	return nil
}

// record counts an answer, even one that does not know the id, as the service working again; a
// cancelled request counts for nothing.
func (b *backoff) record(ctx context.Context, err error) {
	switch {
	case err == nil || errors.Is(err, ErrUnknown):
		b.failures = 0
	case ctx.Err() == nil:
		b.failures++
		b.until = time.Now().Add(max(retryAfter(err), min(outageFirst<<min(b.failures-1, 8), outageMax)))
	}
}

func retryAfter(err error) time.Duration {
	var busy *busyError
	var o *outage
	switch {
	case errors.As(err, &busy):
		return busy.retryAfter
	case errors.As(err, &o):
		return o.retryAfter
	}
	return 0
}
