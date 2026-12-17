package xray

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 使用原始 /proc 数据，macOS 也能覆盖 Linux 的字段和 argv 解析。
func TestParseProcStat(t *testing.T) {
	const stat = "42 (xray ) worker) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 987654 20 21\n"
	if id, err := parseProcStat(42, []byte(stat)); err != nil || id != "42:987654" {
		t.Fatalf("ID=%q err=%v", id, err)
	}
	if _, err := parseProcStat(42, []byte(strings.Replace(stat, ") S ", ") Z ", 1))); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("zombie: %v", err)
	}
	for _, bad := range []string{"", "42 (xray) S 1", strings.Replace(stat, "987654", "?", 1)} {
		if _, err := parseProcStat(42, []byte(bad)); err == nil {
			t.Errorf("accepted malformed stat %q", bad)
		}
	}
}

func TestParseProcCmdline(t *testing.T) {
	const bin = "/opt/dev bin/xray"
	const cfg = "/tmp/xray [test].json"
	const command = bin + "\x00run\x00-config\x00" + cfg + "\x00"
	for _, raw := range []string{"", strings.TrimSuffix(command, "\x00")} {
		if _, err := parseProcCmdline([]byte(raw)); err == nil {
			t.Fatalf("accepted incomplete cmdline %q", raw)
		}
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{command, true},
		{strings.Replace(command, "/tmp/", "/tmp/./", 1), true},
		{"/bin/sh\x00" + command, true},
		{"/bin/bash\x00" + strings.Replace(command, "-config", "-c", 1), true},
		{"/bin/sh\x00-c\x00" + bin + " run -config " + cfg + "\x00", false},
		{command + "\x00", false},
	} {
		args, err := parseProcCmdline([]byte(tc.raw))
		if err != nil || matchesXrayArgs(42, args, bin, cfg) != tc.want {
			t.Errorf("cmdline=%q args=%q err=%v want match=%t", tc.raw, args, err, tc.want)
		}
	}
}

func TestWaitForChildIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		start := time.Now()
		attempts := 0
		err := waitForChildIdentity(ctx, nil, func() error {
			attempts++
			if attempts < 3 {
				return os.ErrInvalid
			}
			return nil
		})
		if err != nil || attempts != 3 || time.Since(start) != 15*time.Millisecond {
			t.Fatalf("attempts=%d elapsed=%s err=%v", attempts, time.Since(start), err)
		}
		done := make(chan struct{})
		err = waitForChildIdentity(ctx, done, func() error { close(done); return os.ErrInvalid })
		if !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("child exit: %v", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		err = waitForChildIdentity(canceled, nil, func() error { cancel(); return os.ErrInvalid })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled: %v", err)
		}
		start = time.Now()
		err = waitForChildIdentity(ctx, nil, func() error { return os.ErrInvalid })
		if !errors.Is(err, os.ErrInvalid) || time.Since(start) != 300*time.Millisecond {
			t.Fatalf("timeout: elapsed=%s err=%v", time.Since(start), err)
		}
	})
}
