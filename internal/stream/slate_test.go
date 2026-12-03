package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
	"github.com/PlatanosVerdes/bifrost/internal/mpegts"
	"github.com/PlatanosVerdes/bifrost/internal/slate"
)

// A channel whose only source starts late plays the slate, then the broadcast, as one stream.
func TestSlateHandsOverToTheFirstSourceThatDelivers(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("no ffprobe")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "match.ts")
	if out, err := exec.Command(bin, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi",
		"-i", "sine=sample_rate=48000", "-t", "30", "-c:v", "libx264", "-g", "50", "-preset", "ultrafast", "-c:a", "aac",
		"-ac", "2", "-output_ts_offset", "40000", "-mpegts_start_pid", "0x300", "-f", "mpegts", path).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a test source: %v %s", err, out)
	}
	media, _ := os.ReadFile(path)
	engine := newSourceEngine(map[string]int{slowSource: 4000})
	engine.media = map[string][]byte{slowSource: media}
	engine.dead[slowSource] = true
	srv, h := newSwitchingProxy(t, engine, slowSource)
	h.ffmpeg = bin
	if h.slate, err = slate.New(slate.OffAir); err != nil {
		t.Fatal(err)
	}
	if h.loading, err = slate.New(slate.Loading); err != nil {
		t.Fatal(err)
	}
	h.tune(func(c *config.Config) {
		c.Waits.Source, c.Waits.Channel, c.Buffer = 300*time.Millisecond, 300*time.Millisecond, 0
	})
	retry := slate.Retry
	slate.Retry = 500 * time.Millisecond
	t.Cleanup(func() { slate.Retry = retry })

	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/channel/channel-a-1080p", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() {
		time.Sleep(2500 * time.Millisecond)
		engine.mu.Lock()
		engine.dead[slowSource] = false
		engine.mu.Unlock()
	}()
	waitingSeen := make(chan bool, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		var st struct {
			Streams []StreamStatus `json:"streams"`
		}
		r, err := http.Get(srv.URL + "/api/status")
		if err == nil {
			json.NewDecoder(r.Body).Decode(&st)
			r.Body.Close()
		}
		waitingSeen <- err == nil && len(st.Streams) == 1 && st.Streams[0].Waiting
	}()
	got, _ := io.ReadAll(resp.Body)
	if !<-waitingSeen {
		t.Error("the status did not say the channel was waiting while the slate played")
	}

	h.mu.Lock()
	good := h.lastGood["channel-a-1080p"]
	h.mu.Unlock()
	if good != slowSource {
		t.Fatalf("the source never took over (last good %q)", good)
	}
	out := filepath.Join(dir, "watched.ts")
	os.WriteFile(out, got[:len(got)/mpegts.PacketSize*mpegts.PacketSize], 0o644)
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,width", "-of", "json", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	var found struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if json.Unmarshal(probe, &found); len(found.Streams) != 2 {
		t.Errorf("the viewer got streams %+v, want one video and one audio", found.Streams)
	}
	size := int64(len(got) / mpegts.PacketSize * mpegts.PacketSize)
	for _, stream := range []string{"v:0", "a:0"} {
		lines, err := exec.Command("ffprobe", "-v", "error", "-select_streams", stream, "-show_entries", "packet=dts_time,pos",
			"-of", "csv=p=0", out).Output()
		if err != nil {
			t.Fatal(err)
		}
		var prev float64
		var lastPos int64
		n := 0
		for _, line := range strings.Fields(string(lines)) {
			fields := strings.Split(strings.TrimSuffix(line, ","), ",")
			if len(fields) < 2 {
				continue
			}
			ts, err := strconv.ParseFloat(fields[0], 64)
			if err != nil {
				continue
			}
			if n > 0 && (ts < prev || ts-prev > 0.5) {
				t.Errorf("%s jumps from %.3f to %.3f", stream, prev, ts)
			}
			prev, n = ts, n+1
			lastPos, _ = strconv.ParseInt(fields[1], 10, 64)
		}
		if lastPos < size*9/10 {
			t.Errorf("%s stops at byte %d of %d: the broadcast never reached it", stream, lastPos, size)
		}
	}
	widths, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "frame=width",
		"-of", "csv=p=0", out).Output()
	if w := strings.Fields(strings.ReplaceAll(string(widths), ",", "")); len(w) == 0 || w[0] != "1280" || w[len(w)-1] != "640" {
		t.Errorf("the picture went from %v to %v wide, want the 1280 slate then the 640 broadcast", first(w), last(w))
	}
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

func last(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[len(s)-1]
}

func TestSlateRunsJoinWithoutAJump(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("no ffprobe")
	}
	sl, err := slate.New(slate.OffAir)
	if err != nil {
		t.Fatal(err)
	}
	p, reb := &slate.Player{Slate: sl}, newRebaser()
	var out []byte
	t0 := time.Unix(1000, 0)
	for now := t0; now.Before(t0.Add(3 * sl.Duration())); now = now.Add(slate.Tick) {
		b, fresh := p.Next(now)
		if fresh && p.Sent > int64(len(b)) {
			out = append(out, reb.advance(sl.Ticks, b)...)
		} else {
			out = append(out, reb.push(b)...)
		}
	}
	path := filepath.Join(t.TempDir(), "loops.ts")
	os.WriteFile(path, out, 0o644)
	for _, stream := range []string{"v:0", "a:0"} {
		lines, err := exec.Command("ffprobe", "-v", "error", "-select_streams", stream, "-show_entries", "packet=dts_time",
			"-of", "csv=p=0", path).Output()
		if err != nil {
			t.Fatal(err)
		}
		var prev float64
		n := 0
		for _, line := range strings.Fields(strings.ReplaceAll(string(lines), ",", "")) {
			ts, err := strconv.ParseFloat(line, 64)
			if err != nil {
				continue
			}
			if n > 0 && (ts <= prev || ts-prev > 0.1) {
				t.Errorf("%s jumps from %.3f to %.3f", stream, prev, ts)
			}
			prev, n = ts, n+1
		}
		if prev < 2.9*sl.Duration().Seconds() {
			t.Errorf("%s ends at %.1fs, want three loops", stream, prev)
		}
	}
}

// A source that hangs keeps the search going; the viewer is told there is no broadcast anyway.
func TestSlateTurnsOffAirBeforeTheSearchGivesUp(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	hang := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	srv, h := newSwitchingProxy(t, hang, slowSource)
	h.ffmpeg = bin
	if h.slate, err = slate.New(slate.OffAir); err != nil {
		t.Fatal(err)
	}
	if h.loading, err = slate.New(slate.Loading); err != nil {
		t.Fatal(err)
	}
	h.tune(func(c *config.Config) { c.Waits.Source, c.Waits.Channel = 10*time.Second, 10*time.Second })
	after := slate.OffAirAfter
	slate.OffAirAfter = 500 * time.Millisecond
	t.Cleanup(func() { slate.OffAirAfter = after })

	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/channel/channel-a-1080p", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)

	loading, offAir := slatePayload(t, slate.Loading, slate.OffAir), slatePayload(t, slate.OffAir, slate.Loading)
	at, offAt := bytes.Index(got, loading), bytes.Index(got, offAir)
	if at < 0 {
		t.Fatal("the viewer never got the loading slate")
	}
	if offAt < at {
		t.Errorf("the off-air slate did not follow the loading one (at %d and %d of %d bytes)", at, offAt, len(got))
	}
}

// slatePayload is a packet body from the start of one slate that the other lacks: the rebaser rewrites
// headers and timestamps, never the picture.
func slatePayload(t *testing.T, from, other []byte) []byte {
	t.Helper()
	for i := 0; i+mpegts.PacketSize <= len(from) && i < 200*mpegts.PacketSize; i += mpegts.PacketSize {
		p := from[i : i+mpegts.PacketSize]
		if p[1]&0x40 != 0 || p[3]&0x30 != 0x10 {
			continue
		}
		if body := p[4:]; !bytes.Contains(other, body) {
			return body
		}
	}
	t.Fatal("no packet tells the slates apart")
	return nil
}
