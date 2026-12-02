package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestAnEditAppliesLiveAndABadOneKeepsTheLast(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "bifrost.yml")
	write(t, path, "switch:\n  behind: 8s\n")
	w, err := Watch(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Current().Switch.Behind; got != 8*time.Second {
		t.Fatalf("behind %s at start, want the file's 8s", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Poll(ctx, 10*time.Millisecond)

	write(t, path, "switch:\n  behind: 12s\n")
	waitFor(t, "the edit", func() bool { return w.Current().Switch.Behind == 12*time.Second })
	applied := w.Status().LoadedAt
	if applied.IsZero() || w.Status().Error != "" {
		t.Errorf("status %+v after a good edit", w.Status())
	}

	write(t, path, "switch:\n  behnid: 1s\n")
	waitFor(t, "the bad edit to be reported", func() bool { return w.Status().Error != "" })
	if got := w.Current().Switch.Behind; got != 12*time.Second {
		t.Errorf("behind %s after a bad edit, want the last good 12s", got)
	}
	if st := w.Status(); st.LoadedAt != applied || st.File != path {
		t.Errorf("status %+v, want the last good load kept", st)
	}

	write(t, path, "switch:\n  behind: 3s\n")
	waitFor(t, "the fix", func() bool { return w.Current().Switch.Behind == 3*time.Second })
	if w.Status().Error != "" {
		t.Errorf("status %+v, want the error cleared", w.Status())
	}

	os.Remove(path)
	waitFor(t, "the defaults", func() bool { return w.Current().Switch.Behind == Default().Switch.Behind })
	if !w.Status().LoadedAt.IsZero() {
		t.Errorf("status %+v, want no load time while the defaults apply", w.Status())
	}
}

func TestAtStartAMissingFileIsTheDefaultsAndABadOneAnError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w, err := Watch(filepath.Join(dir, "missing.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if w.Current().Waits != Default().Waits || !w.Status().LoadedAt.IsZero() {
		t.Errorf("config %+v, status %+v, want the defaults", w.Current(), w.Status())
	}
	bad := filepath.Join(dir, "bad.yml")
	write(t, bad, "machine: huge\n")
	if _, err := Watch(bad); err == nil {
		t.Error("a bad file at start was accepted")
	}
}
