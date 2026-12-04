// Package config reads bifrost's behaviour from a YAML file and rereads it while bifrost runs, so a
// change needs no restart, which would cut every playing stream.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/PlatanosVerdes/bifrost/internal/m3u"
)

type Config struct {
	Machine     string        `yaml:"machine"`
	Names       Names         `yaml:"names"`
	Link        Link          `yaml:"link"`
	Ladder      Ladder        `yaml:"ladder"`
	Waits       Waits         `yaml:"waits"`
	Switch      Switch        `yaml:"switch"`
	Sources     Sources       `yaml:"sources"`
	Audio       Audio         `yaml:"audio"`
	Catalogue   Catalogue     `yaml:"catalogue"`
	Slate       bool          `yaml:"slate"`
	Buffer      time.Duration `yaml:"buffer"`
	OrphanAfter time.Duration `yaml:"orphan_after"`
}

type Names struct {
	Resolution   string `yaml:"resolution"`
	SourceMarker string `yaml:"source_marker"`
	rules        m3u.Names
}

// Rules is the compiled form of the two patterns.
func (n Names) Rules() m3u.Names {
	return n.rules
}

type Link struct {
	ByGuideID bool `yaml:"by_guide_id"`
}

type Ladder struct {
	Enabled     bool          `yaml:"enabled"`
	SameName    bool          `yaml:"same_name"`
	StepUpAfter time.Duration `yaml:"step_up_after"`
	StepUpRatio float64       `yaml:"step_up_ratio"`
}

type Waits struct {
	Max     time.Duration `yaml:"max"`
	Source  time.Duration `yaml:"source"`
	Channel time.Duration `yaml:"channel"`
	Linger  time.Duration `yaml:"linger"`
}

type Switch struct {
	// Owed video fills fast on a deep starve and slowly on a source that flaps around the bitrate,
	// which no "starving for so long" ever caught.
	Behind        time.Duration `yaml:"behind"`
	ProbeFor      time.Duration `yaml:"probe_for"`
	Cooldown      time.Duration `yaml:"cooldown"`
	MinHeadroom   float64       `yaml:"min_headroom"`
	Margin        float64       `yaml:"margin"`
	StarvingBelow float64       `yaml:"starving_below"`
}

type Sources struct {
	FailedLastFor     time.Duration `yaml:"failed_last_for"`
	HideFailedFor     time.Duration `yaml:"hide_failed_for"`
	RetestHiddenEvery time.Duration `yaml:"retest_hidden_every"`
	KeepDropped       time.Duration `yaml:"keep_dropped"`
}

type Catalogue struct {
	Enabled bool          `yaml:"enabled"`
	Refresh time.Duration `yaml:"refresh"`
}

type Audio struct {
	Copy         []string `yaml:"copy"`
	To           string   `yaml:"to"`
	Channels     int      `yaml:"channels"`
	SampleRate   int      `yaml:"sample_rate"`
	Bitrate      string   `yaml:"bitrate"`
	SameOnSwitch bool     `yaml:"same_on_switch"`
	Required     bool     `yaml:"required"`
}

// Encoders the image's ffmpeg is built with.
var audioEncoders = map[string]bool{"aac": true, "ac3": true}

var bitrate = regexp.MustCompile(`^[1-9]\d*k$`)

// Copies says whether a track of this codec ("AAC", "mp2") reaches the player as it comes.
func (a Audio) Copies(codec string) bool {
	if a.To == "" {
		return true
	}
	return slices.ContainsFunc(a.Copy, func(c string) bool { return strings.EqualFold(c, codec) })
}

// Layout names the converted channel count the way ffmpeg's listing does.
func (a Audio) Layout() string {
	switch a.Channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 6:
		return "5.1"
	}
	return fmt.Sprintf("%d channels", a.Channels)
}

func (a Audio) validate() error {
	switch {
	case a.To != "" && !audioEncoders[a.To]:
		return fmt.Errorf("audio.to: %q is not aac, ac3 or empty (copy everything)", a.To)
	case a.To != "" && !a.Copies(a.To):
		return fmt.Errorf("audio.copy: must list %q, or the converted audio would be converted again", a.To)
	case a.Channels < 1 || a.Channels > 6:
		return fmt.Errorf("audio.channels: %d is not 1 to 6", a.Channels)
	case a.SampleRate != 32000 && a.SampleRate != 44100 && a.SampleRate != 48000:
		return fmt.Errorf("audio.sample_rate: %d is not 32000, 44100 or 48000", a.SampleRate)
	case !bitrate.MatchString(a.Bitrate):
		return fmt.Errorf("audio.bitrate: %q is not like 128k", a.Bitrate)
	}
	return nil
}

// Limits are what depends on the hardware bifrost runs on, all set by machine so a bigger box raises them together.
type Limits struct {
	Surveys int // channels whose sources are checked at once
	// Bytes a viewer may fall behind before it is dropped; chunks are shared, so it bounds memory per
	// channel. 32 MB lasted 7 s on a 38 Mbit/s source.
	ViewerBacklog int
}

var machines = map[string]Limits{
	"small":  {Surveys: 1, ViewerBacklog: 96 << 20}, // a Raspberry Pi
	"medium": {Surveys: 2, ViewerBacklog: 192 << 20},
	"large":  {Surveys: 4, ViewerBacklog: 384 << 20},
}

func (c *Config) Limits() Limits {
	return machines[c.Machine]
}

var defaults = func() *Config {
	c := &Config{
		Machine: "small",
		Names:   Names{Resolution: `(?i)\s+(\d{3,4}p|4k)$`, SourceMarker: `\s*\*+$`},
		Link:    Link{ByGuideID: true},
		Ladder:  Ladder{Enabled: true, SameName: true, StepUpAfter: 5 * time.Minute, StepUpRatio: 1.3},
		Waits:   Waits{Max: 45 * time.Second, Source: 25 * time.Second, Channel: 90 * time.Second, Linger: 10 * time.Second},
		Switch: Switch{Behind: 5 * time.Second, ProbeFor: 20 * time.Second, Cooldown: 3 * time.Minute,
			MinHeadroom: 1.1, Margin: 0.2, StarvingBelow: 1},
		Sources: Sources{FailedLastFor: 15 * time.Minute, HideFailedFor: 24 * time.Hour, RetestHiddenEvery: 10 * time.Minute,
			KeepDropped: 72 * time.Hour},
		Audio: Audio{Copy: []string{"aac"}, To: "aac", Channels: 2, SampleRate: 48000, Bitrate: "128k",
			SameOnSwitch: true, Required: true},
		Catalogue:   Catalogue{Enabled: true, Refresh: 5 * time.Minute},
		Slate:       true,
		Buffer:      15 * time.Second,
		OrphanAfter: 15 * time.Minute,
	}
	if err := c.validate(); err != nil {
		panic(err)
	}
	return c
}()

// Default is the behaviour bifrost has with no file; the copy is the caller's to change.
func Default() *Config {
	c := *defaults
	c.Audio.Copy = slices.Clone(defaults.Audio.Copy)
	return &c
}

// Parse reads a file over the defaults, so it holds only what it changes. An unknown key is an error.
func Parse(data []byte) (*Config, error) {
	c := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	rules, err := m3u.NewNames(c.Names.Resolution, c.Names.SourceMarker)
	if err != nil {
		return fmt.Errorf("names: %w", err)
	}
	c.Names.rules = rules
	if err := c.Audio.validate(); err != nil {
		return err
	}
	if _, ok := machines[c.Machine]; !ok {
		return fmt.Errorf("machine: %q is not small, medium or large", c.Machine)
	}
	for _, v := range []struct {
		key      string
		value    float64
		positive bool
	}{
		{"waits.max", float64(c.Waits.Max), true},
		{"waits.source", float64(c.Waits.Source), true},
		{"waits.channel", float64(c.Waits.Channel), true},
		{"waits.linger", float64(c.Waits.Linger), false},
		{"ladder.step_up_after", float64(c.Ladder.StepUpAfter), false},
		{"ladder.step_up_ratio", c.Ladder.StepUpRatio, true},
		{"switch.behind", float64(c.Switch.Behind), false},
		{"switch.probe_for", float64(c.Switch.ProbeFor), true},
		{"switch.cooldown", float64(c.Switch.Cooldown), false},
		{"switch.min_headroom", c.Switch.MinHeadroom, true},
		{"switch.margin", c.Switch.Margin, false},
		{"switch.starving_below", c.Switch.StarvingBelow, true},
		{"sources.failed_last_for", float64(c.Sources.FailedLastFor), false},
		{"sources.hide_failed_for", float64(c.Sources.HideFailedFor), false},
		{"sources.retest_hidden_every", float64(c.Sources.RetestHiddenEvery), false},
		{"sources.keep_dropped", float64(c.Sources.KeepDropped), false},
		{"catalogue.refresh", float64(c.Catalogue.Refresh), true},
		{"orphan_after", float64(c.OrphanAfter), false},
		{"buffer", float64(c.Buffer), false},
	} {
		if err := checkSign(v.key, v.value, v.positive); err != nil {
			return err
		}
	}
	if held, backlog := c.Buffer.Seconds()*highBitrate, c.Limits().ViewerBacklog; held > float64(backlog) {
		return fmt.Errorf("buffer: %s of a 40 Mbit/s stream is %d MB, more than machine %s holds per channel (%d MB)",
			c.Buffer, int(held)>>20, c.Machine, backlog>>20)
	}
	return nil
}

// Bytes per second of the richest streams seen, which a buffer must still fit in a channel's backlog.
const highBitrate = 40e6 / 8

func checkSign(key string, value float64, positive bool) error {
	switch {
	case positive && value <= 0:
		return fmt.Errorf("%s: must be above zero", key)
	case value < 0:
		return fmt.Errorf("%s: must not be negative", key)
	}
	return nil
}
