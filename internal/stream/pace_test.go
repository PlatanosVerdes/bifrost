package stream

import (
	"bytes"
	"context"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/mpegts"
	"github.com/PlatanosVerdes/bifrost/internal/slate"
)

// livePace has a fake engine send media at its own pace, `fast` times that for its first fastFor, and
// stop once for pauseFor when pause says so.
type livePace struct {
	fast     float64
	fastFor  time.Duration
	pause    func() bool
	pauseFor time.Duration
	paused   bool
	start    time.Time
	first    int64
	seen     bool
}

func (p *livePace) until(sent []byte) time.Duration {
	if !p.seen {
		p.start = time.Now()
	}
	if !p.paused && p.pause() {
		p.paused, p.start = true, p.start.Add(p.pauseFor)
	}
	for i := 0; i+mpegts.PacketSize <= len(sent); i += mpegts.PacketSize {
		pcr, ok := mpegts.PCR(sent[i : i+mpegts.PacketSize])
		if !ok {
			continue
		}
		if !p.seen {
			p.first, p.seen = pcr, true
		}
		media := mpegts.Duration(mpegts.WrapDiff(pcr, p.first))
		due := media
		if burst := time.Duration(p.fast * float64(p.fastFor)); p.fast > 1 {
			due = p.fastFor + media - burst
			if media < burst {
				due = time.Duration(float64(media) / p.fast)
			}
		}
		return time.Until(p.start.Add(due))
	}
	return 0
}

func pcrAt(seconds ...float64) [][]byte {
	out := make([][]byte, len(seconds))
	for i, s := range seconds {
		out[i] = pesPacket(0x100, 0, 0, 0, int64(s*90000))
	}
	return out
}

// block is one chunk of 174 packets per PCR, as a spliced run comes.
func block(seconds ...float64) [][]byte {
	var packets [][]byte
	for _, s := range seconds {
		packets = append(packets, slices.Repeat(pcrAt(s), 174)...)
	}
	return [][]byte{bytes.Join(packets, nil)}
}

func secondsOf(chunks [][]byte) []float64 {
	out := []float64{}
	for _, b := range chunks {
		pcr, _ := mpegts.PCR(b)
		out = append(out, float64(pcr)/90000)
	}
	return out
}

func TestPacerKeepsWhatComesFasterThanLiveAsTheLead(t *testing.T) {
	t.Parallel()
	type step struct {
		after time.Duration // since the first release
		push  [][]byte
		want  []float64 // the PCRs released, in seconds
		held  time.Duration
	}
	for _, c := range []struct {
		name  string
		lead  time.Duration
		limit int
		steps []step
	}{
		{"the opening's first seconds go out at once, the rest at 1x", 10 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 1, 2, 3, 4, 5), []float64{0, 1, 2}, 3 * time.Second},
			{time.Second, nil, []float64{3}, 2 * time.Second},
			{1500 * time.Millisecond, nil, []float64{}, 1500 * time.Millisecond},
		}},
		{"a burst becomes lead, up to the cap", 4 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 1, 2, 3, 4, 5, 6, 7, 8), []float64{0, 1, 2, 3, 4}, 4 * time.Second},
			{time.Second, pcrAt(9, 10), []float64{5, 6}, 4 * time.Second},
		}},
		{"a hole eats into the lead without a stall", 10 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 1, 2, 3, 4, 5, 6), []float64{0, 1, 2}, 4 * time.Second},
			{time.Second, nil, []float64{3}, 3 * time.Second},
			{2 * time.Second, nil, []float64{4}, 2 * time.Second},
			{3 * time.Second, nil, []float64{5}, time.Second},
			{4 * time.Second, pcrAt(7, 8), []float64{6}, 2 * time.Second},
		}},
		{"with no lead the next media goes out as it comes", 10 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 1), []float64{0, 1}, 0},
			{5 * time.Second, pcrAt(1.5, 2), []float64{1.5, 2}, 0},
		}},
		{"a full queue lets go early", 10 * time.Second, mpegts.PacketSize, []step{
			{0, pcrAt(0, 0.9, 1.8, 2.7, 3.6), []float64{0, 0.9, 1.8, 2.7}, 900 * time.Millisecond},
		}},
		{"a spliced block is paced, not sent at once", 10 * time.Second, 1 << 20, []step{
			{0, block(0, 0.9, 1.8, 2.7, 3.6), []float64{0, 0.9, 1.8}, 1600 * time.Millisecond},
			{time.Second, nil, []float64{2.7}, 600 * time.Millisecond},
		}},
		{"a new clock is not waited for", 10 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 3600, 3600.5, 3601, 3601.5, 3602, 3602.5), []float64{0, 3600, 3600.5, 3601, 3601.5, 3602}, 500 * time.Millisecond},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := newPacer(c.lead, c.limit)
			start := time.Unix(1000, 0)
			for i, s := range c.steps {
				for _, b := range s.push {
					p.push(b)
				}
				var sent [][]byte
				p.release(start.Add(s.after), func(b []byte) { sent = append(sent, b) })
				if got := secondsOf(sent); !slices.Equal(got, s.want) {
					t.Errorf("step %d: released %v, want %v", i, got, s.want)
				}
				if got := p.held(); got != s.held {
					t.Errorf("step %d: %s held, want %s", i, got, s.held)
				}
			}
		})
	}
}

func TestNoBufferRelaysAsItComes(t *testing.T) {
	t.Parallel()
	if p := newPacer(0, 1<<20); p != nil {
		t.Errorf("a zero buffer made a pacer %+v", p)
	}
}

// A source that bursts at open keeps the burst as lead, which absorbs a later stop; one that never runs
// ahead of live has no lead, and the stop shows. Neither opens later than with no buffer.
func TestABurstBecomesALeadThatAbsorbsAStop(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "match.ts")
	if out, err := exec.Command(bin, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-t", "30",
		"-vf", "noise=alls=40:allf=t", "-c:v", "libx264", "-g", "25", "-preset", "ultrafast", "-b:v", "6000k",
		"-f", "mpegts", path).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a test source: %v %s", err, out)
	}
	media, _ := os.ReadFile(path)
	var mu sync.Mutex
	watched := map[string]playback{}
	t.Run("group", func(t *testing.T) {
		for _, c := range []struct {
			name        string
			buffer      time.Duration
			fast        float64
			spread      [2]time.Duration // of the viewer's frames against their media time
			highestLead [2]float64       // the range of the status's highest buffer_s
		}{
			{"a burst", 15 * time.Second, 3, [2]time.Duration{0, 500 * time.Millisecond}, [2]float64{6, 13}},
			{"no burst", 15 * time.Second, 1, [2]time.Duration{time.Second, time.Hour}, [2]float64{0, 2}},
			{"no buffer", 0, 1, [2]time.Duration{time.Second, time.Hour}, [2]float64{0, 0}},
		} {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				engine := newSourceEngine(map[string]int{slowSource: 4000})
				engine.media = map[string][]byte{slowSource: media}
				srv, h := newStatusProxy(t, engine, slowSource)
				playing := func() bool { return h.PlayingSource("channel-a-1080p") != "" }
				var playingAt time.Time
				engine.pace = &livePace{fast: c.fast, fastFor: 5 * time.Second, pauseFor: 2500 * time.Millisecond, pause: func() bool {
					if playingAt.IsZero() && playing() {
						playingAt = time.Now()
					}
					return !playingAt.IsZero() && time.Since(playingAt) > 4*time.Second
				}}
				h.ffmpeg = bin
				var err error
				if h.slate, err = slate.New(slate.OffAir); err != nil {
					t.Fatal(err)
				}
				if h.loading, err = slate.New(slate.Loading); err != nil {
					t.Fatal(err)
				}
				h.tune(func(s *config.Config) {
					s.Waits.Source, s.Waits.Channel, s.Buffer = 5*time.Second, 5*time.Second, c.buffer
				})

				stop, leads := make(chan struct{}), make(chan float64)
				go func() {
					highest := 0.0
					for {
						select {
						case <-stop:
							leads <- highest
							return
						case <-time.After(50 * time.Millisecond):
						}
						for _, st := range h.StreamsNow() {
							highest = max(highest, st.BufferS)
						}
					}
				}()
				w := watchPlayback(t, srv.URL+"/channel/channel-a-1080p", playing)
				close(stop)
				if w.spread < c.spread[0] || w.spread > c.spread[1] {
					t.Errorf("the viewer's frames spread %s against their media time, want %s to %s", w.spread, c.spread[0], c.spread[1])
				}
				if lead := <-leads; lead < c.highestLead[0] || lead > c.highestLead[1] {
					t.Errorf("buffer_s reached %.1f, want %v", lead, c.highestLead)
				}
				mu.Lock()
				watched[c.name] = w
				mu.Unlock()
			})
		}
	})
	with, without := watched["no burst"], watched["no buffer"]
	if d := with.open - without.open; d.Abs() > 500*time.Millisecond {
		t.Errorf("with a buffer the channel played after %s, without one after %s", with.open, without.open)
	}
	if with.opening < min(without.opening, 2*time.Second)-200*time.Millisecond {
		t.Errorf("with a buffer the viewer had %s of the source at once, without one %s", with.opening, without.opening)
	}
}

type playback struct {
	open    time.Duration // from the request until the source played
	opening time.Duration // of the source's media the viewer had within 300 ms of it playing
	spread  time.Duration // how unevenly its video arrived against its timestamps from 1 s to 10 s in
}

// watchPlayback reads a channel until ten seconds after its source starts playing: a stall the player
// sees shows up as spread.
func watchPlayback(t *testing.T, url string, playing func() bool) playback {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	requested := time.Now()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var w playback
	var playedAt time.Time
	var first, firstEarly, lastEarly int64
	lo, hi := time.Duration(math.MaxInt64), time.Duration(math.MinInt64)
	frames, early := 0, 0
	align := &mpegts.Aligner{DropLead: true}
	buf := make([]byte, 64*1024)
	for {
		n, err := resp.Body.Read(buf)
		now := time.Now()
		if playedAt.IsZero() && playing() {
			playedAt, w.open = now, now.Sub(requested)
		}
		if !playedAt.IsZero() && now.Sub(playedAt) > 10*time.Second {
			break
		}
		packets := align.Push(buf[:n])
		for i := 0; !playedAt.IsZero() && i+mpegts.PacketSize <= len(packets); i += mpegts.PacketSize {
			pid, dts, ok := mpegts.PESTimestamp(packets[i : i+mpegts.PacketSize])
			if !ok || pid != 0x100 {
				continue
			}
			if now.Sub(playedAt) <= 300*time.Millisecond {
				if early == 0 {
					firstEarly = dts
				}
				lastEarly, early = dts, early+1
			}
			if now.Sub(playedAt) < time.Second {
				continue
			}
			if frames == 0 {
				first = dts
			}
			late := now.Sub(playedAt) - mpegts.Duration(mpegts.WrapDiff(dts, first))
			lo, hi, frames = min(lo, late), max(hi, late), frames+1
		}
		if err != nil {
			t.Fatalf("the viewer lost the stream after %d frames: %v", frames, err)
		}
	}
	if frames < 150 {
		t.Fatalf("the viewer got %d frames of the broadcast, want nine seconds of them", frames)
	}
	w.opening, w.spread = mpegts.Duration(mpegts.WrapDiff(lastEarly, firstEarly)), hi-lo
	return w
}
