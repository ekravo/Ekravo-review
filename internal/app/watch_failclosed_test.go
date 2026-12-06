package app

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/server"
)

// corruptWatchRow overwrites the persisted watch setting with a value that is
// not valid JSON, which makes store.Watch return store.ErrCorruptWatch.
func corruptWatchRow(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	_, err = db.ExecContext(context.Background(), `
INSERT INTO settings (key, value) VALUES ('watch', ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`, "this is not json")
	if err != nil {
		t.Fatalf("write corrupt watch row: %v", err)
	}
}

// TestWatchingFailsClosedOnCorruptWatch pins the store's documented contract: a
// corrupt watch row must never widen the bot's scope to every repository.
func TestWatchingFailsClosedOnCorruptWatch(t *testing.T) {
	f := newAuthFixture(t)
	corruptWatchRow(t, f.app.cfg.Store.Path)

	if f.app.watching(context.Background(), "o/r") {
		t.Fatal("a corrupt watch row must not allow the repository")
	}
}

// TestCorruptWatchBlocksCommands verifies that no privileged command is queued
// or answered while the watch list is corrupt.
func TestCorruptWatchBlocksCommands(t *testing.T) {
	f := newAuthFixture(t)
	corruptWatchRow(t, f.app.cfg.Store.Path)

	sender := server.CommandSender{Login: "dev", AuthorAssociation: "MEMBER"}
	if err := f.app.handleCommand(context.Background(), "o/r", 7, "learn use tabs", sender); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if replies := f.replyList(); len(replies) != 0 {
		t.Fatalf("no reply must be posted for a corrupt watch list, got %q", replies)
	}
	if hits := f.permissionHits(); len(hits) != 0 {
		t.Fatalf("no authorization lookup must happen for a corrupt watch list, got %v", hits)
	}
	if n := f.app.pool.Inflight(); n != 0 {
		t.Fatalf("inflight jobs = %d, want 0: the command must not be queued", n)
	}
}

// TestWatchingFailsOpenOnTransientStoreError keeps the availability trade-off:
// a read failure that is not corruption must not stop reviews.
func TestWatchingFailsOpenOnTransientStoreError(t *testing.T) {
	f := newAuthFixture(t)
	if err := f.app.st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if !f.app.watching(context.Background(), "o/r") {
		t.Fatal("a transient store error must fail open")
	}
}
