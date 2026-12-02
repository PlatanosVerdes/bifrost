package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Status is what /api/status shows of the file: when it was last applied, and why the latest edit was not.
type Status struct {
	File     string    `json:"file"`
	LoadedAt time.Time `json:"loaded_at,omitzero"` // zero while the defaults apply, the file missing
	Error    string    `json:"error,omitempty"`
}

// Watcher holds the config in force. An edit that does not parse leaves it as it was.
type Watcher struct {
	path    string
	current atomic.Pointer[Config]

	mu     sync.Mutex
	seen   bool
	read   []byte // the file as last read, empty when missing
	status Status
}

// Watch reads the file once; at start a file that does not parse is an error, not a fallback.
func Watch(path string) (*Watcher, error) {
	w := &Watcher{path: path, status: Status{File: path}}
	if err := w.reload(); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Watcher) Current() *Config {
	return w.current.Load()
}

func (w *Watcher) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

// Poll rereads the file every so often until ctx ends.
func (w *Watcher) Poll(ctx context.Context, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			w.reload()
		case <-ctx.Done():
			return
		}
	}
}

func (w *Watcher) reload() error {
	data, err := os.ReadFile(w.path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return w.failed(fmt.Errorf("reading %s: %w", w.path, err))
	}
	w.mu.Lock()
	unchanged := w.seen && bytes.Equal(data, w.read)
	w.mu.Unlock()
	if unchanged {
		return nil
	}
	// An editor that truncates before it writes shows an empty or half file for a moment: apply only a read that holds.
	if again, _ := os.ReadFile(w.path); w.seen && !bytes.Equal(data, again) {
		return nil
	}
	w.mu.Lock()
	w.seen, w.read = true, data
	w.mu.Unlock()

	c, err := Parse(data)
	if err != nil {
		return w.failed(fmt.Errorf("%s: %w", w.path, err))
	}
	w.current.Store(c)
	w.mu.Lock()
	w.status.Error, w.status.LoadedAt = "", time.Time{}
	if !missing {
		w.status.LoadedAt = time.Now()
	}
	w.mu.Unlock()
	if missing {
		log.Printf("Config: no %s, using the defaults", w.path)
	} else {
		log.Printf("Config: applied %s", w.path)
	}
	return nil
}

func (w *Watcher) failed(err error) error {
	w.mu.Lock()
	repeated := w.status.Error == err.Error()
	w.status.Error = err.Error()
	w.mu.Unlock()
	if !repeated {
		log.Printf("Config: keeping the config in force: %v", err)
	}
	return err
}
