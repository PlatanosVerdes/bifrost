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
		h.retestHidden(context.Background())
	}
}

type hiddenSource struct {
	id, name string
}

// retestHidden asks the trackers of every hidden source for seeders, and opens only a seeded one.
func (h *Hub) retestHidden(ctx context.Context) {
	if h.settings().Sources.RetestHiddenEvery == 0 || h.seeded == nil {
		return
	}
	srcs := h.hiddenSources()
	if len(srcs) == 0 {
		return
	}
	ids := make([]string, len(srcs))
	for i, src := range srcs {
		ids[i] = src.id
	}
	seeded, err := h.seeded(ctx, ids)
	if err != nil {
		log.Printf("[retest] %d hidden sources, not all checked: %v", len(srcs), err)
	}
	for _, src := range srcs {
		has, known := seeded[src.id]
		switch {
		case !known:
		case !has:
			h.noteRetestFailed(src.id)
		default:
			video, ran := h.retestOpen(src)
			switch {
			case video:
				log.Printf("[retest] %s: %s gave video, shown again", src.name, short(src.id))
			case ran:
				h.noteRetestFailed(src.id)
			}
		}
	}
}

// noteRetestFailed records only a source still hidden, so one that played or came back meanwhile keeps that.
func (h *Hub) noteRetestFailed(id string) {
	now, hideFor, air := time.Now(), h.settings().Sources.HideFailedFor, h.onAirStatus(id)
	h.noteSource(id, func(f *SourceFacts) {
		if f.hidden(hideFor, air) {
			f.note("failed", now, hideFor)
		}
	})
}

// retestOpen opens a seeded source briefly as Check does, only while nothing else opens one, and is
// cut the moment something does; ran is false when it did not run to the end.
func (h *Hub) retestOpen(src hiddenSource) (video, ran bool) {
	if h.thumbs == nil {
		return false, false
	}
	h.mu.Lock()
	busy := h.engineBusy()
	h.retesting = !busy
	h.mu.Unlock()
	if busy {
		return false, false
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
					log.Printf("[retest] %s: %s cut short, the engine is needed", src.name, short(src.id))
					cancel()
				}
			}
		}
	}()
	video = h.surveyOne(ctx, src.name, src.id)
	return video, video || ctx.Err() == nil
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
