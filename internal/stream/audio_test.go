package stream

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"slices"
	"testing"
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
)

func TestAudioFormatIsTheFirstTrackWithoutItsLanguage(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ audio, want string }{
		{"AAC stereo (spa)", "AAC stereo"},
		{"MP2 stereo (spa), AC3 5.1 (eng)", "MP2 stereo"},
		{"AC3 5.1", "AC3 5.1"},
		{"", ""},
	} {
		t.Run(c.audio, func(t *testing.T) {
			t.Parallel()
			if got := audioFormat(c.audio); got != c.want {
				t.Errorf("audioFormat(%q) = %q, want %q", c.audio, got, c.want)
			}
		})
	}
}

func TestUnfitKeepsTheAudioTheStreamStartedWith(t *testing.T) {
	t.Parallel()
	mp2 := &SourceFacts{Height: 1080, Audio: "MP2 stereo (spa)"}
	aac := &SourceFacts{Height: 720, Audio: "AAC stereo (spa)"}
	silent := &SourceFacts{Height: 1080}
	toAAC := config.Default()
	defaults := config.Default()
	defaults.Audio.To = ""
	lenient := config.Default()
	lenient.Audio.SameOnSwitch, lenient.Audio.Required, lenient.Audio.To = false, false, ""
	onlySame := config.Default()
	onlySame.Audio.Required, onlySame.Audio.To = false, ""
	toAC3 := config.Default()
	toAC3.Audio.To, toAC3.Audio.Copy, toAC3.Audio.Channels = "ac3", []string{"ac3", "aac"}, 6
	for _, c := range []struct {
		name          string
		settings      *config.Config
		cand, started *SourceFacts
		want          string
	}{
		{"same codec and layout", defaults, &SourceFacts{Height: 720, Audio: "MP2 stereo (eng)"}, mp2, ""},
		{"another codec", defaults, aac, mp2, "its audio is AAC stereo, the stream started with MP2 stereo"},
		{"another layout", defaults, &SourceFacts{Height: 1080, Audio: "MP2 5.1"}, mp2, "its audio is MP2 5.1, the stream started with MP2 stereo"},
		{"candidate never listed", defaults, &SourceFacts{Headroom: 1.5}, mp2, ""},
		{"candidate unknown", defaults, nil, mp2, ""},
		{"start never listed", defaults, aac, nil, ""},
		{"started silent", defaults, aac, silent, ""},
		{"silent candidate", defaults, silent, mp2, "it has no audio"},
		{"silent candidate, start unknown", defaults, silent, nil, "it has no audio"},
		{"silent candidate, only same audio", onlySame, silent, mp2, "it has no audio"},
		{"silent candidate, only same audio, start unknown", onlySame, silent, nil, ""},
		{"another codec, rules off", lenient, aac, mp2, ""},
		{"silent candidate, rules off", lenient, silent, mp2, ""},
		{"re-encoded, another codec", toAAC, aac, mp2, ""},
		{"re-encoded, AAC 5.1 is copied", toAAC, &SourceFacts{Height: 1080, Audio: "AAC 5.1"}, mp2, "its audio is AAC 5.1, the stream started with AAC stereo"},
		{"re-encoded, silent candidate", toAAC, silent, mp2, "it has no audio"},
		{"to AC3, MP2 against copied AAC", toAC3, aac, mp2, "its audio is AAC stereo, the stream started with AC3 5.1"},
		{"to AC3, both converted", toAC3, &SourceFacts{Height: 720, Audio: "MP3 stereo"}, mp2, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := unfit(c.settings, c.cand, c.started); got != c.want {
				t.Errorf("unfit = %q, want %q", got, c.want)
			}
		})
	}
}

func TestOrderTriesASilentSourceLast(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name         string
		requireAudio bool
		want         string
	}{
		{"audio required", true, "bca"},
		{"audio not required", false, "abc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := newHub("http://engine")
			h.tune(func(s *config.Config) { s.Audio.Required = c.requireAudio })
			h.noteSource("a", func(f *SourceFacts) { f.Height = 1080 })
			h.noteSource("b", func(f *SourceFacts) { f.Height, f.Audio = 1080, "AAC stereo" })
			if got := strings.Join(h.ordered("ch", []string{"a", "b", "c"}), ""); got != c.want {
				t.Errorf("order %q, want %q", got, c.want)
			}
		})
	}
}

func TestASwitchKeepsTheAudioTheStreamStartedWith(t *testing.T) {
	for _, c := range []struct {
		name      string
		candidate string
		want      string
		probed    int
	}{
		{"another codec", "AAC stereo (spa)", "s", 0},
		{"the same codec in another language", "MP2 stereo (eng)", "sf", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			engine := newSourceEngine(map[string]int{slowSource: 100, fastSource: 4000})
			srv, h := newSwitchingProxy(t, engine, slowSource, fastSource)
			h.tune(func(s *config.Config) { s.Audio.To = "" })
			h.noteSource(slowSource, func(f *SourceFacts) { f.Height, f.Audio = 1080, "MP2 stereo (spa)" })
			h.noteSource(fastSource, func(f *SourceFacts) { f.Height, f.Audio = 1080, c.candidate })

			markers := watch(t, srv.URL+"/channel/channel-a-1080p", 1500*time.Millisecond,
				func(m string) bool { return strings.HasSuffix(m, "f") })
			if markers != c.want {
				t.Errorf("played %q, want %q", markers, c.want)
			}
			if n := engine.count(engine.opened, fastSource); n != c.probed {
				t.Errorf("the candidate was opened %d times, want %d", n, c.probed)
			}
		})
	}
}

// A candidate whose audio nobody has listed yet is listed from the bytes its probe drained.
func TestAProbeLearnsTheCandidatesAudioBeforeSwitching(t *testing.T) {
	bin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	path := filepath.Join(t.TempDir(), "mp2.ts")
	if out, err := exec.Command(bin, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi",
		"-i", "sine=sample_rate=48000", "-t", "10", "-c:v", "libx264", "-g", "25", "-preset", "ultrafast", "-c:a", "mp2",
		"-ac", "2", "-f", "mpegts", path).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a test source: %v %s", err, out)
	}
	media, _ := os.ReadFile(path)
	engine := newSourceEngine(map[string]int{slowSource: 100, fastSource: 4000})
	engine.media = map[string][]byte{fastSource: media}
	engine.burst = len(media)
	srv, h := newSwitchingProxy(t, engine, slowSource, fastSource)
	h.thumbs = newThumbs(t.TempDir(), bin)
	h.tune(func(s *config.Config) { s.Audio.To = "" })
	h.noteSource(slowSource, func(f *SourceFacts) { f.Height, f.Audio = 1080, "AAC stereo (spa)" })

	markers := watch(t, srv.URL+"/channel/channel-a-1080p", 3*time.Second, func(string) bool { return false })
	if markers != "s" {
		t.Errorf("played %q, want the source it started on throughout", markers)
	}
	var st struct {
		Streams []StreamStatus `json:"streams"`
	}
	getJSON(t, srv.URL+"/api/status", &st)
	want := "its audio is MP2 stereo, the stream started with AAC stereo"
	if len(st.Streams) != 1 || st.Streams[0].LastProbe == nil || st.Streams[0].LastProbe.Reason != want {
		t.Errorf("streams = %+v, want the last probe kept: %s", st.Streams, want)
	}
	if f := h.sourcesOf([]string{fastSource})[0]; f.Height != 360 || f.Audio != "MP2 stereo" {
		t.Errorf("the candidate's facts %+v, want its listing", f)
	}
}

func TestAudioArgsCopyOnlyListedCodecs(t *testing.T) {
	t.Parallel()
	toAAC := config.Default().Audio
	off := config.Default().Audio
	off.To = ""
	for _, c := range []struct {
		name  string
		audio config.Audio
		facts string
		copy  bool
	}{
		{"AAC", toAAC, "AAC stereo (spa)", true},
		{"several AAC tracks", toAAC, "AAC stereo (spa), AAC 5.1 (eng)", true},
		{"one MP2 track among AAC", toAAC, "AAC stereo (spa), MP2 stereo (eng)", false},
		{"MP2", toAAC, "MP2 stereo", false},
		{"LATM is not plain AAC", toAAC, "AAC_LATM stereo", false},
		{"never listed", toAAC, "", false},
		{"conversion off", off, "MP2 stereo", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := copiedAsIs(c.audio, c.facts); got != c.copy {
				t.Errorf("copiedAsIs(%q) = %v, want %v", c.facts, got, c.copy)
			}
		})
	}
	h := &Hub{facts: map[string]*SourceFacts{"m": {ID: "m", Audio: "MP2 stereo"}}, settings: config.Default}
	want := []string{"-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "48000"}
	if got := h.audioArgs("m"); !slices.Equal(got, want) {
		t.Errorf("audioArgs = %q, want %q", got, want)
	}
}
