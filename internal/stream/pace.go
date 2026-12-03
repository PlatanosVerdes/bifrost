package stream

import (
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/mpegts"
)

const (
	paceTick = 50 * time.Millisecond
	// PCRs come at least every 100 ms: a step past this is a new clock, not media to wait for.
	maxPCRStep = 90000
)

// mediaClock counts the media a stream has carried, in 90 kHz ticks, from its PCRs.
type mediaClock struct {
	at   int64
	last int64
	seen bool
}

// advance says where b starts on the clock: a chunk is due when its first media is.
func (c *mediaClock) advance(b []byte) (start int64) {
	start = -1
	for i := 0; i+mpegts.PacketSize <= len(b); i += mpegts.PacketSize {
		pcr, ok := mpegts.PCR(b[i : i+mpegts.PacketSize])
		if !ok {
			continue
		}
		d := mpegts.WrapDiff(pcr, c.last)
		switch {
		case c.seen && d > 0 && d <= maxPCRStep:
			c.at, c.last = c.at+d, pcr
		case !c.seen || d > maxPCRStep || d < -maxPCRStep:
			c.seen, c.last = true, pcr
		}
		if start < 0 {
			start = c.at
		}
	}
	if start < 0 {
		return c.at
	}
	return start
}

// gathered is a source's first output, held behind the slate until it covers the buffer.
type gathered struct {
	chunks   [][]byte
	clock    mediaClock
	bytes    int
	deadline <-chan time.Time
}

func (g *gathered) add(b []byte) {
	g.chunks = append(g.chunks, b)
	g.clock.advance(b)
	g.bytes += len(b)
}

func (g *gathered) covers(lead time.Duration, limit int) bool {
	return g.span() >= lead || g.bytes >= limit
}

func (g *gathered) span() time.Duration {
	return mpegts.Duration(g.clock.at)
}

func (g *gathered) expired() <-chan time.Time {
	if g == nil {
		return nil
	}
	return g.deadline
}

type pacedChunk struct {
	b  []byte
	at int64
}

// pacer sends the lead at the media's own pace rather than as fast as the socket takes it: there it
// would sit in Jellyfin or the TV, whose players may skip to the live edge and throw it away.
type pacer struct {
	lead     int64 // ticks of media kept between what is sent and the live edge
	limit    int   // bytes the queue may hold, whatever the lead
	queue    []pacedChunk
	bytes    int
	clock    mediaClock
	played   int64 // media sent by playedAt, which plays on at 1x
	playedAt time.Time
}

// newPacer is nil when there is no lead to keep, and the stream is relayed as it comes.
func newPacer(lead time.Duration, limit int) *pacer {
	if lead <= 0 {
		return nil
	}
	return &pacer{lead: mpegts.Ticks(lead), limit: limit}
}

// A spliced run comes as one block of seconds of media, which would go out at once and leave no lead.
func (p *pacer) push(b []byte) {
	for len(b) > 0 {
		n := min(len(b), chunkSize/mpegts.PacketSize*mpegts.PacketSize)
		p.queue = append(p.queue, pacedChunk{b: b[:n:n], at: p.clock.advance(b[:n])})
		p.bytes += n
		b = b[n:]
	}
}

// release sends what is due by now: media at 1x from the oldest queued at the first release, never more
// than the lead behind the live edge, and never held past the queue's limit.
func (p *pacer) release(now time.Time, send func([]byte)) {
	if p.playedAt.IsZero() {
		if len(p.queue) == 0 {
			return
		}
		p.played, p.playedAt = p.queue[0].at, now
	}
	step := mpegts.Ticks(now.Sub(p.playedAt))
	p.played, p.playedAt = p.played+step, p.playedAt.Add(mpegts.Duration(step))
	live := p.clock.at
	// Past the live edge the queue ran dry: the next media plays when it comes, not in a catch-up burst.
	if clamped := min(max(p.played, live-p.lead), live); clamped != p.played {
		p.played, p.playedAt = clamped, now
	}
	for len(p.queue) > 0 && (p.queue[0].at <= p.played || p.bytes > p.limit) {
		if at := p.queue[0].at; at > p.played {
			p.played, p.playedAt = at, now
		}
		send(p.queue[0].b)
		p.bytes -= len(p.queue[0].b)
		p.queue[0] = pacedChunk{}
		p.queue = p.queue[1:]
	}
}

func (p *pacer) held() time.Duration {
	return mpegts.Duration(p.clock.at - p.played)
}

func (p *pacer) drain(send func([]byte)) {
	if p == nil {
		return
	}
	for _, c := range p.queue {
		send(c.b)
	}
	p.queue, p.bytes = nil, 0
}
