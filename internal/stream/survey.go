package stream

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/httpx"
	"github.com/PlatanosVerdes/bifrost/internal/i18n"
)

// A survey opens a channel's other sources one after another, each for a few seconds, for the
// picture and facts the picker shows. Each open costs the engine a swarm join and a few MB, so a
// machine checks as many channels at once as its machine size allows, one source each.
const (
	surveyFor = 10 * time.Second
	// Sources that work gave video within about 3 s; a check gives up on the rest well before a pick would.
	surveyOpenWait = 10 * time.Second
	surveyFresh    = 5 * time.Minute // a source checked this recently is skipped, so a double click opens nothing twice
)

type SurveyState struct {
	Slug    string `json:"slug"`
	Current string `json:"current,omitempty"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
}

func (h *Hub) surveying(slug string) *SurveyState {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.surveys[slug] == nil {
		return nil
	}
	st := *h.surveys[slug]
	return &st
}

func (h *Hub) ServeSurvey(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		httpx.WriteError(w, http.StatusForbidden, i18n.T(r, "That request came from another site"))
		return
	}
	if h.thumbs == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, i18n.T(r, "Checking sources needs ffmpeg"))
		return
	}
	slug := r.PathValue("slug")
	_, ids := h.table.Lookup(slug)
	if len(ids) == 0 {
		httpx.WriteError(w, http.StatusNotFound, i18n.T(r, "No such channel"))
		return
	}

	_, hidden := h.openOrder(slug, ids)
	h.mu.Lock()
	if busy := h.surveyBusy(r, slug); busy != "" {
		h.mu.Unlock()
		httpx.WriteError(w, http.StatusConflict, busy)
		return
	}
	playing := ""
	if s := h.streams["channel:"+slug]; s != nil {
		s.mu.Lock()
		playing = s.source
		s.mu.Unlock()
	}
	var todo []string
	for _, id := range ids {
		f := h.facts[id]
		fresh := f != nil && time.Since(f.SeenAt) < surveyFresh && time.Since(h.thumbs.at(id)) < surveyFresh
		if id != playing && !fresh && !hidden[id] {
			todo = append(todo, id)
		}
	}
	if len(todo) > 0 {
		h.surveys[slug] = &SurveyState{Slug: slug, Total: len(todo)}
		go h.runSurvey(slug, todo)
	}
	h.mu.Unlock()
	httpx.WriteJSON(w, map[string]int{"checking": len(todo)})
}

// surveyBusy says why slug cannot be checked now, empty when it can; h.mu is held.
func (h *Hub) surveyBusy(r *http.Request, slug string) string {
	if h.surveys[slug] != nil {
		return i18n.T(r, "This channel's sources are being checked already")
	}
	most := h.settings().Limits().Surveys
	if len(h.surveys) < most {
		return ""
	}
	if most == 1 {
		for other := range h.surveys {
			name, _ := h.table.Lookup(other)
			return i18n.T(r, "This machine checks one channel at a time: %s is being checked", name)
		}
	}
	return i18n.T(r, "This machine checks %d channels at a time, try again when one ends", most)
}

func (h *Hub) runSurvey(slug string, todo []string) {
	defer func() {
		h.mu.Lock()
		delete(h.surveys, slug)
		h.mu.Unlock()
	}()
	name, _ := h.table.Lookup(slug)
	log.Printf("[survey] %s: checking %d sources", name, len(todo))
	for i, id := range todo {
		if _, ids := h.table.Lookup(slug); !slices.Contains(ids, id) {
			continue
		}
		h.mu.Lock()
		h.surveys[slug].Current, h.surveys[slug].Done = id, i
		h.mu.Unlock()
		h.waitForSwitches()
		if h.surveyOne(context.Background(), name, id) == surveyNoVideo {
			h.noteOutcome(id, "failed")
		}
	}
}

type surveyResult int8

const (
	surveyVideo surveyResult = iota
	surveyNoVideo
	surveyCut // by its caller: no fair look at the source
)

// surveyOne records the source's facts only when it gave video.
func (h *Hub) surveyOne(parent context.Context, name, id string) surveyResult {
	failed := func() surveyResult {
		if parent.Err() != nil {
			return surveyCut
		}
		return surveyNoVideo
	}
	label := name + " [survey " + short(id) + "]"
	start := time.Now()
	openBy := start.Add(min(h.settings().Waits.Source, surveyOpenWait))
	ctx, cancel := context.WithTimeout(parent, time.Until(openBy)+surveyFor+5*time.Second)
	defer cancel()
	// open() looks at its deadline only between attempts; a request the engine holds would hold the check.
	expired := time.AfterFunc(time.Until(openBy), cancel)
	target := fmt.Sprintf("%s/ace/getstream?id=%s&pid=bifrost-survey-%d", h.base, id, h.probes.Add(1))
	resp, session, ok := openEngine(ctx, h.client, target, nil, label, openBy)
	if !ok {
		return failed()
	}
	first, ok := awaitFirstBytes(ctx, resp.Body, label, start, openBy)
	if !expired.Stop() || !ok {
		resp.Body.Close()
		session.stop()
		return failed()
	}
	up := feed(ctx, id, resp, first, session)
	defer up.cancel()

	buf := append([]byte(nil), first...)
	end := time.NewTimer(surveyFor)
	defer end.Stop()
collect:
	for len(buf) < thumbBytes {
		select {
		case chunk, open := <-up.chunks:
			if !open {
				break collect
			}
			buf = append(buf, chunk...)
		case <-end.C:
			break collect
		}
	}
	peers := -1
	if up.stat != "" {
		if sample, err := fetchStat(ctx, &http.Client{Timeout: 3 * time.Second}, up.stat); err == nil {
			peers = sample.stat.Peers
		}
	}
	up.cancel()
	if parent.Err() != nil {
		return surveyCut
	}

	height, audio := h.thumbs.cutNow(id, buf)
	log.Printf("[survey] %s: %d KB, %dp, %s, %d peers", label, len(buf)>>10, height, audio, peers)
	h.noteSource(id, func(f *SourceFacts) {
		if height > 0 {
			f.Height, f.Audio = height, audio
		}
		if peers >= 0 {
			f.Peers = peers
		}
		f.SeenAt, f.Outcome = time.Now(), "probed"
	})
	return surveyVideo
}

// waitForSwitches holds a survey while a pick, a probe or a retest's thumbnail opens a source.
func (h *Hub) waitForSwitches() {
	for {
		h.mu.Lock()
		busy := h.probing != "" || h.retesting
		h.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(time.Second)
	}
}
