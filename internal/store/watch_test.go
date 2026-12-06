package store

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func TestWatchCorruptJSONFailsClosed(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	var logged bytes.Buffer
	s.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		watchKey, `{not valid json`); err != nil {
		t.Fatalf("seed corrupt watch: %v", err)
	}

	watch, err := s.Watch(ctx)
	if !errors.Is(err, ErrCorruptWatch) {
		t.Fatalf("Watch error = %v, want ErrCorruptWatch", err)
	}
	if watch.All {
		t.Fatal("corrupt watch widened scope to every repository (All=true)")
	}
	if len(watch.Repos) != 0 {
		t.Fatalf("corrupt watch returned repos %v, want none", watch.Repos)
	}
	if !strings.Contains(logged.String(), "corrupt") {
		t.Fatalf("expected a logged warning about the corrupt watch, got %q", logged.String())
	}
}
