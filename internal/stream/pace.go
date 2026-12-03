package stream

import (
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/mpegts"
	"github.com/PlatanosVerdes/bifrost/internal/slate"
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

type pacedChunk struct {
	b  []byte
	at int64
}

// pacer keeps what a source sends faster than live as a lead, sent at the media's own pace: pushed as
// fast as the socket takes it, it would sit in Jellyfin or the TV, whose players may skip to the live edge.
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

// release sends what is due by now: media at 1x, never more than the lead behind the live edge, and
// never held past the queue's limit. The first release sends the opening's first seconds at once, as
// the slate's lead does, so the player has a whole GOP to start on.
func (p *pacer) release(now time.Time, send func([]byte)) {
	if p.playedAt.IsZero() {
		if len(p.queue) == 0 {
			return
		}
		p.played, p.playedAt = p.queue[0].at+mpegts.Ticks(slate.Lead), now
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
