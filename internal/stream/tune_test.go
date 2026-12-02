package stream

import (
	"time"

	"github.com/PlatanosVerdes/bifrost/internal/config"
)

var failedLastFor = config.Default().Sources.FailedLastFor

// tune changes the hub's settings before it serves anything.
func (h *Hub) tune(change func(*config.Config)) {
	c := *h.settings()
	change(&c)
	h.settings = func() *config.Config { return &c }
}

func defaultPolicy() Policy {
	return policyOf(config.Default())
}

func shortWaits(c *config.Config) {
	c.Waits.Max, c.Waits.Linger, c.Waits.Source, c.Waits.Channel = time.Second, 50*time.Millisecond, 400*time.Millisecond, 3*time.Second
}
