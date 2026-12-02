// Package m3u reads the names and attributes of a channel list's #EXTINF lines.
package m3u

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

func Attr(line, attr string) string {
	prefix := attr + `="`
	idx := strings.Index(line, prefix)
	if idx == -1 {
		return ""
	}
	rest := line[idx+len(prefix):]
	end := strings.Index(rest, `"`)
	if end == -1 {
		return ""
	}
	return rest[:end]
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug keeps "+" apart from nothing at all: "Channel+ D" and "Channel D" are different channels.
func Slug(name string) string {
	s := strings.ReplaceAll(strings.ToLower(name), "+", " plus ")
	return strings.Trim(nonSlug.ReplaceAllString(s, "-"), "-")
}

// Names reads what a channel's name says beyond the channel: its resolution, and the marker that
// tells one of its sources from another.
type Names struct {
	resolution   *regexp.Regexp
	sourceMarker *regexp.Regexp
}

// NewNames takes a resolution pattern whose one group captures "1080p", "720" or "4k", and a source marker pattern.
func NewNames(resolution, sourceMarker string) (Names, error) {
	res, err := regexp.Compile(resolution)
	if err != nil {
		return Names{}, fmt.Errorf("resolution: %w", err)
	}
	if res.NumSubexp() != 1 {
		return Names{}, fmt.Errorf("resolution: needs exactly one group, the resolution, has %d", res.NumSubexp())
	}
	marker, err := regexp.Compile(sourceMarker)
	if err != nil {
		return Names{}, fmt.Errorf("source marker: %w", err)
	}
	return Names{resolution: res, sourceMarker: marker}, nil
}

// GroupKey is the channel a source's name stands for, without its source marker.
func (n Names) GroupKey(name string) string {
	return strings.TrimSpace(n.sourceMarker.ReplaceAllString(name, ""))
}

// Stem is a channel's name without its resolution.
func (n Names) Stem(name string) string {
	return n.resolution.ReplaceAllString(name, "")
}

// Height is a channel's resolution from its name, 0 when it carries none.
func (n Names) Height(name string) int {
	m := n.resolution.FindStringSubmatch(name)
	if m == nil {
		return 0
	}
	if strings.EqualFold(m[1], "4k") {
		return 2160
	}
	h, _ := strconv.Atoi(strings.TrimRight(strings.ToLower(m[1]), "p"))
	return h
}
