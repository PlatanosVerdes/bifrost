// Package config reads bifrost's behaviour from a YAML file and rereads it while bifrost runs, so a
// change needs no restart, which would cut every playing stream.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
	Slate       bool          `yaml:"slate"`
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
	SameAudio     bool          `yaml:"same_audio"`
}

type Sources struct {
	FailedLastFor time.Duration `yaml:"failed_last_for"`
	RequireAudio  bool          `yaml:"require_audio"`
	AudioToAAC    bool          `yaml:"audio_to_aac"`
	KeepDropped   time.Duration `yaml:"keep_dropped"`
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
			MinHeadroom: 1.1, Margin: 0.2, StarvingBelow: 1, SameAudio: true},
		Sources:     Sources{FailedLastFor: 15 * time.Minute, RequireAudio: true, AudioToAAC: true, KeepDropped: 72 * time.Hour},
		Slate:       true,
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
		{"sources.keep_dropped", float64(c.Sources.KeepDropped), false},
		{"orphan_after", float64(c.OrphanAfter), false},
	} {
		if err := checkSign(v.key, v.value, v.positive); err != nil {
			return err
		}
	}
	return nil
}

func checkSign(key string, value float64, positive bool) error {
	switch {
	case positive && value <= 0:
		return fmt.Errorf("%s: must be above zero", key)
	case value < 0:
		return fmt.Errorf("%s: must not be negative", key)
	}
	return nil
}
