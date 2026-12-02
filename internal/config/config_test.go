package config

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const example = "../../docs/bifrost.example.yml"

func TestTheExampleShowsEveryKeyWithItsDefault(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c, Default()) {
		t.Errorf("the example parses to %+v, want the defaults %+v", c, Default())
	}
	var shown map[string]any
	if err := yaml.Unmarshal(data, &shown); err != nil {
		t.Fatal(err)
	}
	all, _ := yaml.Marshal(Default())
	var every map[string]any
	if err := yaml.Unmarshal(all, &every); err != nil {
		t.Fatal(err)
	}
	if got, want := keys("", shown), keys("", every); !slices.Equal(got, want) {
		t.Errorf("the example has keys %v, want %v", got, want)
	}
}

func keys(prefix string, m map[string]any) []string {
	var out []string
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			out = append(out, keys(prefix+k+".", sub)...)
			continue
		}
		out = append(out, prefix+k)
	}
	slices.Sort(out)
	return out
}

func TestParseReadsOverTheDefaults(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		file string
		want func(*Config)
	}{
		{"empty", "", func(*Config) {}},
		{"comments only", "# nothing yet\n", func(*Config) {}},
		{"one key", "switch:\n  behind: 8s\n", func(c *Config) { c.Switch.Behind = 8 * time.Second }},
		{"a section and a scalar", "waits:\n  linger: 0s\nslate: false\n", func(c *Config) { c.Waits.Linger, c.Slate = 0, false }},
		{"a bigger machine", "machine: large\n", func(c *Config) { c.Machine = "large" }},
		{"a ratio as an integer", "ladder:\n  step_up_ratio: 2\n", func(c *Config) { c.Ladder.StepUpRatio = 2 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			got, err := Parse([]byte(c.file))
			if err != nil {
				t.Fatal(err)
			}
			want := Default()
			c.want(want)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestParseRefusesWhatWouldSilentlyDoNothing(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, file, want string }{
		{"a misspelt key", "switch:\n  behnid: 8s\n", "behnid"},
		{"an unknown section", "waiting:\n  max: 8s\n", "waiting"},
		{"a duration without a unit", "waits:\n  max: 45\n", "`45` into time.Duration"},
		{"a duration that is not one", "waits:\n  max: soon\n", "soon"},
		{"a negative duration", "waits:\n  linger: -1s\n", "waits.linger"},
		{"no time to open a source", "waits:\n  source: 0s\n", "waits.source"},
		{"a negative margin", "switch:\n  margin: -0.1\n", "switch.margin"},
		{"no ratio", "ladder:\n  step_up_ratio: 0\n", "ladder.step_up_ratio"},
		{"an unknown machine", "machine: huge\n", "machine"},
		{"a resolution without its group", "names:\n  resolution: '\\s+\\d{3,4}p$'\n", "one group"},
		{"a marker that does not compile", "names:\n  source_marker: '*'\n", "source marker"},
		{"a list for a section", "switch: [1, 2]\n", "line 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse([]byte(c.file))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %v, want one naming %q", err, c.want)
			}
		})
	}
}
