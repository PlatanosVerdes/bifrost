package stream

import (
	"cmp"
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/acelive"
)

func (h *Hub) RetestHidden() {
	for {
		time.Sleep(cmp.Or(h.settings().Sources.RetestHiddenEvery, time.Minute))
		h.retestHidden(context.Background())
	}
}

type hiddenSource struct {
	id, name string
}

// retestHidden asks AceStream over HTTP whether each hidden source is on air, and opens only those it lists.
func (h *Hub) retestHidden(ctx context.Context) {
	if h.settings().Sources.RetestHiddenEvery == 0 || h.listedLive == nil {
		return
	}
	srcs := h.hiddenSources()
	listed, unknown := 0, 0
	for i, src := range srcs {
		live, err := h.listedLive(ctx, src.id)
		switch {
		case errors.Is(err, acelive.ErrUnknown):
			unknown++
			continue
		case err != nil:
			log.Printf("[retest] stopped after %d of %d hidden sources: %v", i, len(srcs), err)
			return
		}
		if h.noteRetest(src.id, live) && live {
			listed++
			log.Printf("[retest] %s: %s is listed live, shown again", src.name, short(src.id))
			h.retestThumb(src)
		}
	}
	if listed > 0 {
		log.Printf("[retest] %d hidden sources: %d listed live, %d unknown to AceStream", len(srcs), listed, unknown)
	}
}

// noteRetest records a retest only of a source still hidden, so one that played or came back meanwhile keeps that.
func (h *Hub) noteRetest(id string, listed bool) bool {
	outcome := "failed"
	if listed {
		outcome = "listed"
	}
	now, hideFor, air, noted := time.Now(), h.settings().Sources.HideFailedFor, h.onAirStatus(id), false
	h.noteSource(id, func(f *SourceFacts) {
		if noted = f.hidden(hideFor, air); noted {
			f.note(outcome, now, hideFor)
		}
	})
	return noted
}

// retestThumb opens a source shown again briefly for its picture, only while nothing else opens one,
// and is cut the moment something does; the source stays shown whatever it gives.
func (h *Hub) retestThumb(src hiddenSource) {
	if h.thumbs == nil {
		return
	}
	h.mu.Lock()
	busy := h.engineBusy()
	h.retesting = !busy
	h.mu.Unlock()
	if busy {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		h.mu.Lock()
		h.retesting = false
		h.mu.Unlock()
	}()
	go func() {
		tick := time.NewTicker(retestYieldEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				h.mu.Lock()
				needed := h.engineBusy()
				h.mu.Unlock()
				if needed {
					log.Printf("[retest] %s: thumbnail of %s cut short, the engine is needed", src.name, short(src.id))
					cancel()
				}
			}
		}
	}()
	h.surveyOne(ctx, src.name, src.id)
}

var retestYieldEvery = 250 * time.Millisecond

// engineBusy says whether a probe, a pick, a check or a channel still looking for its first video
// is opening a source; h.mu is held.
func (h *Hub) engineBusy() bool {
	if h.probing != "" || len(h.surveys) > 0 {
		return true
	}
	for _, s := range h.streams {
		s.mu.Lock()
		opening := !s.done && s.source == ""
		s.mu.Unlock()
		if opening {
			return true
		}
	}
	return false
}

// hiddenSources is every hidden source once, even of a channel whose sources are all hidden: unknown
// to the catalogue before off air, the one tried longest ago first.
func (h *Hub) hiddenSources() []hiddenSource {
	order, groups := h.table.All()
	var all []hiddenSource
	var ids []string
	seen := map[string]bool{}
	for _, slug := range order {
		if g := groups[slug]; g != nil {
			for _, id := range h.table.Unblocked(slug, g.IDs) {
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
					all = append(all, hiddenSource{id: id, name: g.Name})
				}
			}
		}
	}
	hideFor, air := h.settings().Sources.HideFailedFor, h.airing(ids)
	h.mu.Lock()
	tried := map[string]time.Time{}
	out := slices.DeleteFunc(all, func(s hiddenSource) bool {
		f := h.facts[s.id]
		if !f.hidden(hideFor, air[s.id]) {
			return true
		}
		tried[s.id] = f.SeenAt
		return false
	})
	h.mu.Unlock()
	slices.SortStableFunc(out, func(a, b hiddenSource) int {
		return cmp.Or(air[a.id].Compare(air[b.id]), tried[a.id].Compare(tried[b.id]))
	})
	return out
}
