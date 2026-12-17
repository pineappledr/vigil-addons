package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func openTemp(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, path
}

// A competing writer holds the write lock briefly (e.g. telemetry queue). A
// config write must wait for it (busy_timeout) instead of failing SQLITE_BUSY.
func TestSetCacheValuesWaitsForWriteLock(t *testing.T) {
	d, _ := openTemp(t)

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO telemetry_queue (message_type, payload) VALUES ('x','y')`); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = tx.Commit()
	}()

	err = SetCacheValues(d, map[string]string{"scrub_cron": "0 7 * * 0", "scrub_plan": "2"})
	if err != nil {
		t.Fatalf("multi-key write failed under lock contention: %v", err)
	}
	got, err := GetAllCacheValues(d)
	if err != nil {
		t.Fatal(err)
	}
	if got["scrub_cron"] != "0 7 * * 0" || got["scrub_plan"] != "2" {
		t.Fatalf("keys not persisted: %v", got)
	}
}

// All keys or none: a failure on any key must roll back the keys written
// before it. The trigger rejects every insert after the first, so the failure
// point is independent of map iteration order.
func TestSetCacheValuesIsAtomic(t *testing.T) {
	d, _ := openTemp(t)
	if _, err := d.Exec(`CREATE TRIGGER boom BEFORE INSERT ON config_cache
		WHEN (SELECT count(*) FROM config_cache) >= 1 BEGIN SELECT RAISE(ABORT,'boom'); END`); err != nil {
		t.Fatal(err)
	}
	if err := SetCacheValues(d, map[string]string{"a": "1", "b": "2", "c": "3"}); err == nil {
		t.Fatal("expected error")
	}
	got, _ := GetAllCacheValues(d)
	if len(got) != 0 {
		t.Fatalf("partial write persisted: %v", got)
	}
}
