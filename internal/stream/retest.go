package stream

import (
	"cmp"
	"log"
	"slices"
	"time"
)

// RetestHidden quietly opens the hidden sources again every sources.retest_hidden_every, so one that
// failed on a passing hiccup comes back without anyone pressing a button.
func (h *Hub) RetestHidden() {
	for {
		time.Sleep(cmp.Or(h.settings().Sources.RetestHiddenEvery, time.Minute))
		h.retestHidden()
	}
}

type hiddenSource struct {
	id, name string
}

// retestHidden checks each hidden source once, the way Check sources does, one at a time, and stops
// as soon as anything else opens a source: it never competes with playback.
func (h *Hub) retestHidden() {
	if h.settings().Sources.RetestHiddenEvery == 0 {
		return
	}
	for _, src := range h.hiddenSources() {
		if !h.startRetest() {
			return
		}
		log.Printf("[retest] %s: opening hidden source %s again", src.name, short(src.id))
		h.surveyOne(src.name, src.id)
		h.mu.Lock()
		h.retesting = false
		h.mu.Unlock()
	}
}

// startRetest claims the engine for one retest, unless a probe, a pick, a check or a channel still
// looking for its first video is using it.
func (h *Hub) startRetest() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.probing != "" || len(h.surveys) > 0 {
		return false
	}
	for _, s := range h.streams {
		s.mu.Lock()
		opening := !s.done && s.source == ""
		s.mu.Unlock()
		if opening {
			return false
		}
	}
	h.retesting = true
	return true
}

// hiddenSources lists every channel's hidden sources once, those the catalogue cannot tell about
// before those it leaves out, and the one tried longest ago first.
func (h *Hub) hiddenSources() []hiddenSource {
	order, groups := h.table.All()
	var out []hiddenSource
	for _, slug := range order {
		g := groups[slug]
		if g == nil {
			continue
		}
		_, hidden := h.openOrder(slug, h.table.Unblocked(slug, g.IDs))
		for id := range hidden {
			if !slices.ContainsFunc(out, func(s hiddenSource) bool { return s.id == id }) {
				out = append(out, hiddenSource{id: id, name: g.Name})
			}
		}
	}
	ids := make([]string, len(out))
	for i, s := range out {
		ids[i] = s.id
	}
	air := h.airing(ids)
	h.mu.Lock()
	tried := map[string]time.Time{}
	for _, id := range ids {
		tried[id] = h.facts[id].SeenAt
	}
	h.mu.Unlock()
	slices.SortStableFunc(out, func(a, b hiddenSource) int {
		return cmp.Or(air[a.id].Compare(air[b.id]), tried[a.id].Compare(tried[b.id]))
	})
	return out
}
