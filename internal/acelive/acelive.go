// Package acelive tells, without the engine, whether anyone seeds an AceStream content id: its transport
// file names the infohash and trackers (protocol as documented by github.com/donmerendolo/aceclient).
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
	hostTimeout    = 8 * time.Second
	trackerTimeout = 5 * time.Second
	trackersAsked  = 3             // per source, of those that answer
	unknownFor     = 6 * time.Hour // a content id no mirror knows is asked about again after this
	outageFirst    = 10 * time.Minute
	outageMax      = 2 * time.Hour
	askedMax       = 24 * time.Hour // the longest Retry-After honoured
)

var (
	ErrUnknown     = errors.New("no AceStream server knows this content id")
	errNoneAnswers = errors.New("no tracker answered")
)

type Config struct {
	File  string   // the content id -> swarm cache
	Hosts []string // the gettorrent mirrors, host[:port]; nil uses AceStream's
}

// swarm is what a content id's transport file says, which never changes.
type swarm struct {
	Infohash string   `json:"infohash"`
	Trackers []string `json:"trackers,omitempty"`
}

type Checker struct {
	file           string
	hosts          []string
	client         *http.Client
	trackerTimeout time.Duration

	mu        sync.Mutex // held through each Seeded, so one pass at a time
	swarms    map[string]swarm
	unknown   map[string]time.Time // content id -> when to ask about it again
	first     int                  // the host to ask first: the last one that answered
	dirty     bool                 // swarms holds what the file does not yet
	resolving backoff
	trackers  map[string]*backoff // host:port -> how long a tracker that did not answer is left out
}

func New(cfg Config) *Checker {
	c := &Checker{file: cfg.File, hosts: cfg.Hosts, client: &http.Client{}, trackerTimeout: trackerTimeout,
		swarms: map[string]swarm{}, unknown: map[string]time.Time{}, trackers: map[string]*backoff{}}
	if c.hosts == nil {
		c.hosts = defaultHosts()
	}
	if b, err := os.ReadFile(c.file); err == nil {
		if err := json.Unmarshal(b, &c.swarms); err != nil {
			log.Printf("[acelive] %s: %v, resolving again", c.file, err)
			c.swarms = map[string]swarm{}
		}
	}
	return c
}

// Seeded says of each content id it could tell about whether a tracker counts seeders for it: true
// when one does, false when every tracker that answered counts none. An id left out is unknown.
// The error, if any, says why some were left out.
func (c *Checker) Seeded(ctx context.Context, ids []string) (map[string]bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var resolveErr error
	known := map[string]swarm{}
	for _, id := range ids {
		s, err := c.swarm(ctx, strings.ToLower(id))
		switch {
		case errors.Is(err, ErrUnknown):
		case err != nil:
			resolveErr = err
		default:
			known[id] = s
		}
	}
	if c.dirty {
		c.save()
	}
	out, err := c.scrapeAll(ctx, ids, known)
	return out, errors.Join(resolveErr, err)
}

// scrapeAll asks each tracker once for every source that lists it and still needs an answer; c.mu is held.
func (c *Checker) scrapeAll(ctx context.Context, ids []string, swarms map[string]swarm) (map[string]bool, error) {
	var trackers []string
	holders := map[string][]string{}
	for _, id := range ids {
		s, ok := swarms[id]
		if !ok {
			continue
		}
		for _, t := range udpTrackers(s.Trackers) {
			if holders[t] == nil {
				trackers = append(trackers, t)
			}
			holders[t] = append(holders[t], id)
		}
	}
	out, answers, asked, answered := map[string]bool{}, map[string]int{}, false, false
	for _, t := range trackers {
		var ask, hashes []string
		for _, id := range holders[t] {
			if !out[id] && answers[id] < trackersAsked {
				ask, hashes = append(ask, id), append(hashes, swarms[id].Infohash)
			}
		}
		held := c.trackers[t]
		if held == nil {
			held = &backoff{}
			c.trackers[t] = held
		}
		if len(ask) == 0 || held.wait("") != nil {
			continue
		}
		asked = true
		seeders, err := scrapeUDP(ctx, t, hashes, c.trackerTimeout)
		if refused := trackerError(""); errors.As(err, &refused) {
			held.record(ctx, nil)
		} else {
			held.record(ctx, err)
		}
		if err != nil {
			continue
		}
		answered = true
		for i, id := range ask {
			answers[id]++
			out[id] = out[id] || seeders[i] > 0
		}
	}
	if asked && !answered {
		return out, errNoneAnswers
	}
	return out, nil
}

// swarm resolves a content id once and keeps the answer for good; c.mu is held.
func (c *Checker) swarm(ctx context.Context, id string) (swarm, error) {
	if s, ok := c.swarms[id]; ok {
		return s, nil
	}
	if until, ok := c.unknown[id]; ok {
		if time.Now().Before(until) {
			return swarm{}, ErrUnknown
		}
		delete(c.unknown, id)
	}
	if err := c.resolving.wait("resolving content ids"); err != nil {
		return swarm{}, err
	}
	s, err := c.resolve(ctx, id)
	c.resolving.record(ctx, err)
	switch {
	case errors.Is(err, ErrUnknown):
		c.unknown[id] = time.Now().Add(unknownFor)
		return swarm{}, err
	case err != nil:
		return swarm{}, fmt.Errorf("resolving %s: %w", id, err)
	}
	c.swarms[id], c.dirty = s, true
	return s, nil
}

func (c *Checker) save() {
	c.dirty = false
	b, err := json.Marshal(c.swarms)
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
