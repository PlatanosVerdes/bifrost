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
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/mpegts"
	"github.com/PlatanosVerdes/bifrost/internal/slate"
)

// livePace has a fake engine send media at its own pace, and stop once for pauseFor when pause says so.
type livePace struct {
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
		return time.Until(p.start.Add(mpegts.Duration(mpegts.WrapDiff(pcr, p.first))))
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

func secondsOf(chunks [][]byte) []float64 {
	out := []float64{}
	for _, b := range chunks {
		pcr, _ := mpegts.PCR(b)
		out = append(out, float64(pcr)/90000)
	}
	return out
}

func TestPacerKeepsTheLeadAndPlaysAtOneX(t *testing.T) {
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
		{"holds the lead, then plays at the media's pace", 2 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 0.5, 1, 1.5, 2), []float64{0}, 2 * time.Second},
			{500 * time.Millisecond, nil, []float64{0.5}, 1500 * time.Millisecond},
			{700 * time.Millisecond, nil, []float64{}, 1300 * time.Millisecond},
			{time.Second, pcrAt(2.5), []float64{1}, 1500 * time.Millisecond},
		}},
		{"a hole eats into the lead without a stall", 2 * time.Second, 1 << 20, []step{
			{0, pcrAt(0, 0.5, 1, 1.5, 2), []float64{0}, 2 * time.Second},
			{500 * time.Millisecond, nil, []float64{0.5}, 1500 * time.Millisecond},
			{time.Second, nil, []float64{1}, time.Second},
			{1500 * time.Millisecond, nil, []float64{1.5}, 500 * time.Millisecond},
			{2 * time.Second, pcrAt(2.5, 3), []float64{2}, time.Second},
			{2500 * time.Millisecond, nil, []float64{2.5}, 500 * time.Millisecond},
		}},
		{"a burst past the lead is caught up", time.Second, 1 << 20, []step{
			{0, pcrAt(0, 0.5, 1, 1.5, 2, 2.5), []float64{0, 0.5, 1, 1.5}, time.Second},
			{500 * time.Millisecond, nil, []float64{2}, 500 * time.Millisecond},
		}},
		{"a dry queue plays the next media as it comes, not in a catch-up burst", time.Second, 1 << 20, []step{
			{0, pcrAt(0, 0.5, 1), []float64{0}, time.Second},
			{5 * time.Second, nil, []float64{0.5, 1}, 0},
			{5 * time.Second, pcrAt(1.5, 2), []float64{}, time.Second},
			{5500 * time.Millisecond, nil, []float64{1.5}, 500 * time.Millisecond},
		}},
		{"a full queue lets go early", 10 * time.Second, 2 * mpegts.PacketSize, []step{
			{0, pcrAt(0, 0.5, 1, 1.5), []float64{0, 0.5}, 1 * time.Second},
		}},
		{"a block of seconds is paced, not sent at once", 500 * time.Millisecond, 1 << 20, []step{
			{0, [][]byte{bytes.Join(slices.Concat(slices.Repeat(pcrAt(0), 174), slices.Repeat(pcrAt(0.9), 174)), nil)},
				[]float64{0}, 500 * time.Millisecond},
			{500 * time.Millisecond, nil, []float64{0.9}, 0},
		}},
		{"a new clock is not waited for", time.Second, 1 << 20, []step{
			{0, pcrAt(0, 0.5, 3600, 3600.5, 3601), []float64{0, 0.5, 3600}, time.Second},
			{500 * time.Millisecond, nil, []float64{3600.5}, 500 * time.Millisecond},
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

func TestGatheredCoversTheLeadOrWhatItMayHold(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		limit int
		push  [][]byte
		want  bool
	}{
		{"nothing yet", 1 << 20, nil, false},
		{"short of the lead", 1 << 20, pcrAt(0, 1, 1.9), false},
		{"the whole lead", 1 << 20, pcrAt(0, 1, 2), true},
		{"all it may hold", 3 * mpegts.PacketSize, pcrAt(0, 0.1, 0.2), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var g gathered
			for _, b := range c.push {
				g.add(b)
			}
			if got := g.covers(2*time.Second, c.limit); got != c.want {
				t.Errorf("covers = %v, want %v", got, c.want)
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

// A source that stops for less than the buffer reaches the viewer at an even pace, and the status shows
// the lead it ate; with no buffer, the stop reaches the viewer whole.
func TestABufferAbsorbsASourceThatStops(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "match.ts")
	if out, err := exec.Command(bin, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-t", "20",
		"-vf", "noise=alls=40:allf=t", "-c:v", "libx264", "-g", "25", "-preset", "ultrafast", "-b:v", "3000k",
		"-f", "mpegts", path).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a test source: %v %s", err, out)
	}
	media, _ := os.ReadFile(path)
	const pause = 1500 * time.Millisecond
	for _, c := range []struct {
		name     string
		buffer   time.Duration
		min, max time.Duration // the spread of the viewer's frames against their media time
		lowest   [2]float64    // the range the status's smallest buffer_s must fall in while it plays
		highest  [2]float64
	}{
		{"buffered", 3 * time.Second, 0, 500 * time.Millisecond, [2]float64{0.5, 2.5}, [2]float64{2.5, 3.5}},
		{"no buffer", 0, time.Second, time.Hour, [2]float64{0, 0}, [2]float64{0, 0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			engine := newSourceEngine(map[string]int{slowSource: 4000})
			engine.media = map[string][]byte{slowSource: media}
			srv, h := newStatusProxy(t, engine, slowSource)
			playing := func() bool { return h.PlayingSource("channel-a-1080p") != "" }
			var playingAt time.Time
			engine.pace = &livePace{pauseFor: pause, pause: func() bool {
				if playingAt.IsZero() && playing() {
					playingAt = time.Now()
				}
				return !playingAt.IsZero() && time.Since(playingAt) > time.Second
			}}
			h.ffmpeg = bin
			var err error
			if h.slate, err = slate.New(slate.OffAir); err != nil {
				t.Fatal(err)
			}
			if h.loading, err = slate.New(slate.Loading); err != nil {
				t.Fatal(err)
			}
			h.tune(func(c2 *config.Config) {
				c2.Waits.Source, c2.Waits.Channel, c2.Buffer = 5*time.Second, 5*time.Second, c.buffer
			})

			stop, leads := make(chan struct{}), make(chan [2]float64)
			go func() {
				lowest, highest := math.Inf(1), 0.0
				for {
					select {
					case <-stop:
						leads <- [2]float64{lowest, highest}
						return
					case <-time.After(50 * time.Millisecond):
					}
					for _, st := range h.StreamsNow() {
						if !st.Waiting {
							lowest, highest = min(lowest, st.BufferS), max(highest, st.BufferS)
						}
					}
				}
			}()
			spread := watchSpread(t, srv.URL+"/channel/channel-a-1080p", playing)
			close(stop)
			if spread < c.min || spread > c.max {
				t.Errorf("the viewer's frames spread %s against their media time, want %s to %s", spread, c.min, c.max)
			}
			if lead := <-leads; lead[0] < c.lowest[0] || lead[0] > c.lowest[1] || lead[1] < c.highest[0] || lead[1] > c.highest[1] {
				t.Errorf("buffer_s went from %.1f to %.1f, want its lowest in %v and its highest in %v", lead[0], lead[1], c.lowest, c.highest)
			}
		})
	}
}

// watchSpread reads a channel from a second after it starts playing to seven seconds after, and says how
// unevenly its video arrived against its own timestamps: a stall the player sees shows up as spread.
func watchSpread(t *testing.T, url string, playing func() bool) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var from, until time.Time
	var first int64
	var lo, hi time.Duration
	frames := 0
	align := &mpegts.Aligner{DropLead: true}
	buf := make([]byte, 64*1024)
	for {
		n, err := resp.Body.Read(buf)
		now := time.Now()
		if from.IsZero() && playing() {
			from, until = now.Add(time.Second), now.Add(7*time.Second)
		}
		if !from.IsZero() && now.After(until) {
			break
		}
		packets := align.Push(buf[:n])
		for i := 0; !from.IsZero() && now.After(from) && i+mpegts.PacketSize <= len(packets); i += mpegts.PacketSize {
			p := packets[i : i+mpegts.PacketSize]
			pid, dts, ok := mpegts.PESTimestamp(p)
			if !ok || pid != 0x100 {
				continue
			}
			if frames == 0 {
				first = dts
			}
			late := now.Sub(from) - mpegts.Duration(mpegts.WrapDiff(dts, first))
			if frames == 0 || late < lo {
				lo = late
			}
			if frames == 0 || late > hi {
				hi = late
			}
			frames++
		}
		if err != nil {
			t.Fatalf("the viewer lost the stream after %d frames: %v", frames, err)
		}
	}
	if frames < 100 {
		t.Fatalf("the viewer got %d frames of the broadcast, want five seconds of them", frames)
	}
	return hi - lo
}
