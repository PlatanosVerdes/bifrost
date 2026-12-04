package acelive

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/url"
	"time"
)

// BEP 15, the UDP tracker protocol.
const (
	udpProtocolID = 0x41727101980
	actionConnect = 0
	actionScrape  = 2
	actionError   = 3
	scrapeBatch   = 74 // the infohashes one scrape fits in a packet
)

// udpTrackers keeps the udp:// announce URLs as host:port.
func udpTrackers(urls []string) []string {
	var out []string
	for _, raw := range urls {
		if u, err := url.Parse(raw); err == nil && u.Scheme == "udp" && u.Port() != "" {
			out = append(out, u.Host)
		}
	}
	return out
}

// scrapeUDP answers the seeders a tracker counts for each infohash, in their order.
func scrapeUDP(ctx context.Context, addr string, infohashes []string, timeout time.Duration) ([]int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)

	req := binary.BigEndian.AppendUint64(nil, udpProtocolID)
	resp, err := exchange(conn, req, actionConnect, 16)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	connID := binary.BigEndian.Uint64(resp[8:16])
	var seeders []int
	for start := 0; start < len(infohashes); start += scrapeBatch {
		batch := infohashes[start:min(start+scrapeBatch, len(infohashes))]
		req := binary.BigEndian.AppendUint64(nil, connID)
		for _, ih := range batch {
			b, err := hex.DecodeString(ih)
			if err != nil || len(b) != 20 {
				return nil, fmt.Errorf("infohash %q", ih)
			}
			req = append(req, b...)
		}
		resp, err := exchange(conn, req, actionScrape, 8+12*len(batch))
		if err != nil {
			return nil, fmt.Errorf("scrape: %w", err)
		}
		for i := range batch {
			seeders = append(seeders, int(binary.BigEndian.Uint32(resp[8+12*i:])))
		}
	}
	return seeders, nil
}

// exchange sends head with the action and a transaction id spliced in after its first 8 bytes, and
// reads the answer to it.
func exchange(conn net.Conn, head []byte, action uint32, size int) ([]byte, error) {
	tid := rand.Uint32()
	req := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(append([]byte(nil), head[:8]...), action), tid)
	if _, err := conn.Write(append(req, head[8:]...)); err != nil {
		return nil, err
	}
	buf := make([]byte, max(size, 512))
	n, err := conn.Read(buf)
	switch {
	case err != nil:
		return nil, err
	case n < 8 || binary.BigEndian.Uint32(buf[4:8]) != tid:
		return nil, errors.New("an answer to another request")
	case binary.BigEndian.Uint32(buf[:4]) == actionError:
		return nil, fmt.Errorf("tracker error: %s", buf[8:n])
	case binary.BigEndian.Uint32(buf[:4]) != action || n < size:
		return nil, fmt.Errorf("a %d-byte answer of action %d", n, binary.BigEndian.Uint32(buf[:4]))
	}
	return buf[:n], nil
}
