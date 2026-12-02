package m3u

import "testing"

func TestNamesReadTheResolutionAndTheSourceMarker(t *testing.T) {
	t.Parallel()
	defaults, err := NewNames(`(?i)\s+(\d{3,4}p|4k)$`, `\s*\*+$`)
	if err != nil {
		t.Fatal(err)
	}
	bare, err := NewNames(`\s+\[(\d{3,4})\]$`, `\s*#\d+$`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		names  Names
		in     string
		height int
		key    string
		stem   string
	}{
		{"1080p", defaults, "Kanal Zeta 1080p", 1080, "Kanal Zeta 1080p", "Kanal Zeta"},
		{"4K", defaults, "Kanal Zeta 4K", 2160, "Kanal Zeta 4K", "Kanal Zeta"},
		{"a marked source", defaults, "Kanal Zeta 720p **", 0, "Kanal Zeta 720p", "Kanal Zeta 720p **"},
		{"no resolution", defaults, "Kanal Zeta", 0, "Kanal Zeta", "Kanal Zeta"},
		{"a resolution without p", bare, "Kanal Zeta [720]", 720, "Kanal Zeta [720]", "Kanal Zeta"},
		{"another marker", bare, "Kanal Zeta [720] #2", 0, "Kanal Zeta [720]", "Kanal Zeta [720] #2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if got := c.names.Height(c.in); got != c.height {
				t.Errorf("Height(%q) = %d, want %d", c.in, got, c.height)
			}
			if got := c.names.GroupKey(c.in); got != c.key {
				t.Errorf("GroupKey(%q) = %q, want %q", c.in, got, c.key)
			}
			if got := c.names.Stem(c.in); got != c.stem {
				t.Errorf("Stem(%q) = %q, want %q", c.in, got, c.stem)
			}
		})
	}
}

func TestNamesRefuseABadPattern(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, resolution, marker string }{
		{"no group", `\s+\d{3,4}p$`, `\*+$`},
		{"two groups", `\s+(\d{3,4})(p)$`, `\*+$`},
		{"resolution does not compile", `(\d+`, `\*+$`},
		{"marker does not compile", `(\d+)p`, `*`},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewNames(c.resolution, c.marker); err == nil {
				t.Error("accepted")
			}
		})
	}
}
