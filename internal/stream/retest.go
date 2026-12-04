package stream

import (
	"cmp"
	"context"
	"log"
	"slices"
	"time"
)

func (h *Hub) RetestHidden() {
	for {
		time.Sleep(cmp.Or(h.settings().Sources.RetestHiddenEvery, time.Minute))
		h.retestHidden()
	}
}

type hiddenSource struct {
	id, name string
}

// retestHidden yields to everything else: a pass stops, and a retest under way is cut, the moment
// another open needs the engine.
func (h *Hub) retestHidden() {
	if h.settings().Sources.RetestHiddenEvery == 0 {
		return
	}
	for _, src := range h.hiddenSources() {
		if !h.retestOne(src) {
			return
		}
	}
}

func (h *Hub) retestOne(src hiddenSource) bool {
	settings, air := h.settings(), h.onAirStatus(src.id)
	h.mu.Lock()
	if h.engineBusy() {
		h.mu.Unlock()
		return false
	}
	if !h.facts[src.id].hidden(settings.Sources.HideFailedFor, air) {
		h.mu.Unlock()
		return true
	}
	h.retesting = true
	h.mu.Unlock()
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
				busy := h.engineBusy()
				h.mu.Unlock()
				if busy {
					log.Printf("[retest] %s: %s cut short, the engine is needed", src.name, short(src.id))
					cancel()
				}
			}
		}
	}()
	log.Printf("[retest] %s: opening hidden source %s again", src.name, short(src.id))
	h.surveyOne(ctx, src.name, src.id)
	return ctx.Err() == nil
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
