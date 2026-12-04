package acelive

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gettorrent requests and answers are signed with sha1(payload + secret); the secrets ship with
// every engine, so the signature proves the answer came whole, not who sent it.
const (
	engineVersion = "3.2.11"
	engineCode    = "3021100"
	requestSecret = `H!+:H1NnvvX\x0bS'(;0/A\nR{${\n/3%1\x0b*[r0o>QzNGKkXT@v\x0b3DN;gx_66L2 {` + "`" +
		`F0,\tKm>XoG~iY(\x0bu]6E}\t~07&H;9qE1d?d-A7S(`
	responseSecret = `CNVU\\w5S/HGg"pSzY&O"` + "`" +
		`uGCD18\x0cfS|h2H4eJBihWumSD7zSv;8,=z2?<\tl6ka\n\x0c*O<3dzOZ|MT11]f0 Xuc| R"$D;SsYm\rw*..8h7d4k`
	// The mirrors share what they know: two empty answers mean none of them knows the id.
	unknownAfter = 2
)

func defaultHosts() []string {
	var out []string
	for n := 1; n <= 3; n++ {
		for _, tld := range []string{"info", "net", "org"} {
			out = append(out, fmt.Sprintf("s%d.torrentstream.%s", n, tld))
		}
	}
	return out
}

var sigAttr = regexp.MustCompile(` sig="([0-9a-f]{40})"`)

// outage is every host failing; retryAfter is the longest wait one of them asked for.
type outage struct {
	failed, unknown int
	retryAfter      time.Duration
	last            error
}

func (o *outage) Error() string {
	return fmt.Sprintf("%d hosts failed, %d do not know it: %v", o.failed, o.unknown, o.last)
}

// resolve asks the mirrors in turn, from the last one that answered, for the id's transport file.
func (c *Checker) resolve(ctx context.Context, id string) (swarm, error) {
	nonce := strconv.FormatInt(rand.Int64(), 10)
	q := url.Values{"_n": {engineVersion}, "_p": {"linux"}, "_r": {nonce}, "_v": {engineCode}, "pid": {id}}
	q.Set("_s", sign(q))
	o := &outage{}
	for i := range c.hosts {
		at := (c.first + i) % len(c.hosts)
		host := c.hosts[at]
		raw, err := c.gettorrent(ctx, "http://"+host+"/gettorrent?"+q.Encode(), id, nonce)
		switch {
		case err != nil:
			o.failed++
			o.last = fmt.Errorf("%s: %w", host, err)
			o.retryAfter = max(o.retryAfter, retryAfter(err))
			if ctx.Err() != nil {
				return swarm{}, ctx.Err()
			}
		case raw == nil:
			c.first = at
			if o.unknown++; o.unknown == unknownAfter {
				return swarm{}, ErrUnknown
			}
		default:
			c.first = at
			// A genuine answer that is no transport file will not be one on another mirror either.
			s, err := readTransport(raw)
			if err != nil {
				return swarm{}, fmt.Errorf("%w: %v", ErrUnknown, err)
			}
			return s, nil
		}
	}
	if o.unknown > 0 && o.failed == 0 {
		return swarm{}, ErrUnknown
	}
	return swarm{}, o
}

func sign(q url.Values) string {
	var pairs []string
	for _, k := range slices.Sorted(maps.Keys(q)) {
		pairs = append(pairs, k+"="+q.Get(k))
	}
	sum := sha1.Sum([]byte(strings.Join(pairs, "#") + requestSecret))
	return hex.EncodeToString(sum[:])
}

// busyError is a 429 or 503 that asked to be left alone for retryAfter.
type busyError struct {
	status     int
	retryAfter time.Duration
}

func (e *busyError) Error() string {
	return fmt.Sprintf("HTTP %d, retry after %s", e.status, e.retryAfter)
}

// get answers the body of a 200, a *busyError for a 429 or 503 with a Retry-After in seconds.
func (c *Checker) get(ctx context.Context, target string, timeout time.Duration, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 &&
			(resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
			return nil, &busyError{status: resp.StatusCode, retryAfter: time.Duration(min(s, int(askedMax/time.Second))) * time.Second}
		}
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = fmt.Errorf("answer larger than %d bytes", limit)
	}
	return b, err
}

// gettorrent answers the transport file, or nil when the host does not know the id.
func (c *Checker) gettorrent(ctx context.Context, target, id, nonce string) ([]byte, error) {
	b, err := c.get(ctx, target, hostTimeout, 1<<20)
	if err != nil {
		return nil, err
	}
	text := string(b)
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	body, sig := text, ""
	if m := sigAttr.FindStringSubmatch(text); m != nil {
		body, sig = strings.Replace(text, m[0], "", 1), m[1]
	}
	var answer struct {
		R       string `xml:"r,attr"`
		Torrent string `xml:"torrent"`
	}
	if err := xml.Unmarshal([]byte(body), &answer); err != nil {
		return nil, fmt.Errorf("reading the answer: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(answer.Torrent))
	if err != nil {
		return nil, fmt.Errorf("reading the transport file: %w", err)
	}
	signed := sha1.Sum([]byte(body + responseSecret))
	fileSum := sha1.Sum(raw)
	// Either proof will do: the host's signature over our nonce, or a file that hashes to the id.
	if !(sig != "" && answer.R == nonce && hex.EncodeToString(signed[:]) == sig) && hex.EncodeToString(fileSum[:]) != id {
		return nil, errors.New("an answer neither signed nor hashing to the id")
	}
	return raw, nil
}
