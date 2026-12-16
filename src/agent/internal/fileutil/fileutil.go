// Package fileutil 提供 agent 各组件共用的文件落盘原语：
// 同目录临时文件 + rename 的原子写入/复制，避免进程崩溃留下半截文件。
package fileutil

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// WriteFileAtomic 将 data 原子写入 path（先写 path+".tmp" 再 rename），
// perm 为目标文件权限；rename 失败时清理临时文件。
// .tmp 可能复用崩溃遗留文件（os.WriteFile 的 perm 仅创建时生效），写后补 Chmod 收口权限。
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// CopyFileAtomic 复制文件并设置权限（目标先写临时文件再原子替换）。
// .tmp 可能复用崩溃遗留文件（os.OpenFile 的 perm 仅创建时生效），写后补 Chmod 收口权限。
func CopyFileAtomic(src, dest string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dest + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Chmod(perm); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// maxCorruptBackups bounds how many <file>.corrupt.<timestamp> copies are kept
// per source file (most recent kept; oldest pruned).
const maxCorruptBackups = 5

// BackupCorruptFile atomically moves a corrupt state/journal file aside to
// <path>.corrupt.<timestamp> so startup can continue from a clean state while
// preserving the damaged file for operators. The rename itself is atomic on the
// same filesystem and the backup keeps private permissions.
//
// The returned backup path is non-empty whenever the rename succeeded, even if
// a subsequent chmod/prune failed, letting callers distinguish rename failure
// (backup == "") from permission-hardening failure (backup != "" && err != nil).
func BackupCorruptFile(path string) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000Z")
	backup := path + ".corrupt." + stamp
	for attempt := 1; attempt < 1000; attempt++ {
		if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
			break
		}
		backup = fmt.Sprintf("%s.corrupt.%s.%d", path, stamp, attempt)
	}
	if err := os.Rename(path, backup); err != nil {
		return "", fmt.Errorf("rename corrupt file: %w", err)
	}
	if err := os.Chmod(backup, 0o600); err != nil {
		return backup, fmt.Errorf("chmod corrupt backup: %w", err)
	}
	if err := pruneCorruptBackups(path, maxCorruptBackups); err != nil {
		return backup, fmt.Errorf("prune corrupt backups: %w", err)
	}
	return backup, nil
}

// pruneCorruptBackups keeps only the newest keep backups for path. Timestamp
// names sort chronologically, so reverse lexical order retains newest first.
func pruneCorruptBackups(path string, keep int) error {
	if keep <= 0 {
		return nil
	}
	dir := filepath.Dir(path)
	prefix := filepath.Base(path) + ".corrupt."
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		names = append(names, entry.Name())
	}
	if len(names) <= keep {
		return nil
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	var firstErr error
	for _, name := range names[keep:] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
