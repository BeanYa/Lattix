package fileutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 遗留 .tmp（权限宽于目标）被复用时，写后 Chmod 须把权限收到目标值（凭证落盘 0600）。
func TestWriteFileAtomicTightensStaleTmpPerm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path+".tmp", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("perm = %o, want 600（遗留 .tmp 权限须在 rename 前收紧）", got)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "secret" {
		t.Fatalf("content = %q, want secret", content)
	}
}

// 与 WriteFileAtomic 同理：遗留 .tmp（权限宽于目标）被复用时，写后 Chmod
// 须把权限收到目标值（凭证落盘 0600）。
func TestCopyFileAtomicTightensStaleTmpPerm(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	if err := os.WriteFile(src, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "dest.json")
	if err := os.WriteFile(dest+".tmp", []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CopyFileAtomic(src, dest, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("perm = %o, want 600（遗留 .tmp 权限须在 rename 前收紧）", got)
	}
	content, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "secret" {
		t.Fatalf("content = %q, want secret", content)
	}
}

func TestBackupCorruptFileMovesAtomicallyAndPreservesContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := os.WriteFile(path, []byte(`{"token":"half-written`), 0o644); err != nil {
		t.Fatal(err)
	}
	backup, err := BackupCorruptFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(backup, path+".corrupt.") {
		t.Fatalf("backup path = %q, want %q.corrupt.<timestamp>", backup, path)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("original corrupt file still exists: %v", err)
	}
	raw, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"token":"half-written` {
		t.Fatalf("backup content = %q", raw)
	}
	info, err := os.Stat(backup)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("backup mode = %04o, want 0600", got)
	}
	// A second corruption in the same directory gets its own distinct backup.
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := BackupCorruptFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if second == backup {
		t.Fatalf("second backup overwrote first backup path %q", backup)
	}
}

func TestBackupCorruptFilePrunesOldestBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	for i := 0; i < maxCorruptBackups+3; i++ {
		content := fmt.Sprintf("version-%d", i)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := BackupCorruptFile(path); err != nil {
			t.Fatalf("backup %d: %v", i, err)
		}
	}
	matches, err := filepath.Glob(path + ".corrupt.*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != maxCorruptBackups {
		t.Fatalf("corrupt backups = %d, want capped at %d", len(matches), maxCorruptBackups)
	}
	seen := map[string]bool{}
	for _, match := range matches {
		raw, err := os.ReadFile(match)
		if err != nil {
			t.Fatal(err)
		}
		seen[string(raw)] = true
	}
	for i := 0; i < 3; i++ {
		if seen[fmt.Sprintf("version-%d", i)] {
			t.Fatalf("oldest backup version-%d was not pruned: %v", i, matches)
		}
	}
	if !seen[fmt.Sprintf("version-%d", maxCorruptBackups+2)] {
		t.Fatalf("newest backup missing after pruning: %v", matches)
	}
}

func TestBackupCorruptFileMissingSourceReportsRenameFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.json")
	backup, err := BackupCorruptFile(path)
	if err == nil || backup != "" {
		t.Fatalf("BackupCorruptFile(missing) = (%q, %v), want empty backup with rename error", backup, err)
	}
}
