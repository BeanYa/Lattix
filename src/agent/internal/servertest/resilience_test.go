package servertest

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewManagerQuarantinesCorruptJournalAndStartsClean(t *testing.T) {
	dir := t.TempDir()
	journalPath := filepath.Join(dir, "server-test-task.json")
	corrupt := `{"version":1,"state":"running","payload":`
	if err := os.WriteFile(journalPath, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	staleResult := filepath.Join(dir, "server-test-result.json.gz")
	if err := os.WriteFile(staleResult, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}

	manager, err := NewManager(dir, "v-test")
	if err != nil {
		t.Fatalf("NewManager failed on corrupt journal: %v", err)
	}
	if manager.journal != nil {
		t.Fatalf("journal = %+v, want nil after corrupt recovery", manager.journal)
	}
	if manager.Busy() {
		t.Fatal("manager must not be busy after corrupt journal recovery")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := manager.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle after corrupt recovery: %v", err)
	}
	if _, err := os.Stat(journalPath); !os.IsNotExist(err) {
		t.Fatalf("corrupt journal still exists: %v", err)
	}
	matches, err := filepath.Glob(journalPath + ".corrupt.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("corrupt backups = %v, want exactly one", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != corrupt {
		t.Fatalf("backup content = %q, want %q", raw, corrupt)
	}
	if _, err := os.Stat(staleResult); !os.IsNotExist(err) {
		t.Fatalf("stale result file should be moved to backup: %v", err)
	}
	resultBackups, err := filepath.Glob(staleResult + ".corrupt.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(resultBackups) != 1 {
		t.Fatalf("stale result backups = %v, want exactly one", resultBackups)
	}
	if raw, err := os.ReadFile(resultBackups[0]); err != nil || string(raw) != "stale" {
		t.Fatalf("stale result backup = %q err=%v, want %q", raw, err, "stale")
	}

	// The manager remains usable after recovery: saving a new journal writes a
	// fresh file instead of failing forever on the backed-up corruption.
	manager.mu.Lock()
	manager.journal = &taskJournal{
		Version: 1, State: taskStateRunning, Payload: testPayload(), UpdatedAt: time.Now().UTC(),
	}
	if err := manager.saveJournalLocked(); err != nil {
		manager.mu.Unlock()
		t.Fatalf("saveJournalLocked after recovery: %v", err)
	}
	manager.mu.Unlock()
	if _, err := os.Stat(journalPath); err != nil {
		t.Fatalf("fresh journal not written: %v", err)
	}
}

func TestNewManagerQuarantinesInvalidJournalState(t *testing.T) {
	dir := t.TempDir()
	journalPath := filepath.Join(dir, "server-test-task.json")
	invalid := `{"version":1,"state":"bogus","payload":{}}`
	if err := os.WriteFile(journalPath, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(dir, "v-test")
	if err != nil {
		t.Fatalf("NewManager failed on invalid journal: %v", err)
	}
	if manager.journal != nil || manager.Busy() {
		t.Fatalf("invalid journal not discarded: %+v", manager.journal)
	}
	matches, _ := filepath.Glob(journalPath + ".corrupt.*")
	if len(matches) != 1 {
		t.Fatalf("corrupt backups = %v, want exactly one", matches)
	}
}
