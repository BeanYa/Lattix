package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// 用测试二进制模拟真正持有监听端口的 xray，argv 与正式启动完全一致。
func TestMain(m *testing.M) {
	if os.Getenv("LATTIX_XRAY_TEST_CHILD") == "1" {
		if len(os.Args) == 2 && os.Args[1] == "version" {
			fmt.Println("Xray 26.3.27")
			os.Exit(0)
		}
		if len(os.Args) != 4 || os.Args[1] != "run" {
			os.Exit(2)
		}
		if os.Getenv("LATTIX_XRAY_IGNORE_TERM") == "1" {
			signal.Ignore(syscall.SIGTERM)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			panic(err)
		}
		marker := fmt.Sprintf("%s.%d", os.Args[3], os.Getpid())
		if err := os.WriteFile(marker, []byte(ln.Addr().String()), 0600); err != nil {
			panic(err)
		}
		for {
			c, err := ln.Accept()
			if err != nil {
				panic(err)
			}
			_ = c.Close()
		}
	}
	os.Exit(m.Run())
}

func listeningRunner(t *testing.T) *ExecRunner {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, bin); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(dir, "xray.json")
	if err := os.WriteFile(cfg, []byte(`{"inbounds":[{"tag":"node_1","protocol":"vless","port":10001}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LATTIX_XRAY_TEST_CHILD", "1")
	return testExecRunner(t, bin, cfg)
}

func testExecRunner(t *testing.T, bin, cfg string) *ExecRunner {
	t.Helper()
	r := NewRunner("exec", bin, cfg).(*ExecRunner)
	r.startupObservation = 10 * time.Millisecond
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	return r
}

func waitForListener(t *testing.T, r *ExecRunner) (int, string) {
	t.Helper()
	r.mu.Lock()
	pid := r.cmd.Process.Pid
	r.mu.Unlock()
	var addr string
	waitForCondition(t, 5*time.Second, "listener ready", func() bool {
		data, _ := os.ReadFile(fmt.Sprintf("%s.%d", r.configPath, pid))
		addr = string(data)
		if addr == "" {
			return false
		}
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	return pid, addr
}

func assertListenerGone(t *testing.T, pid int, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("old listener %s still bound: %v", addr, err)
	}
	_ = ln.Close()
	// 在 Linux 上进程退出后可能短暂处于等待父进程回收的僵尸状态。
	waitForCondition(t, time.Second, "old PID reaped", func() bool { return syscall.Kill(pid, 0) == syscall.ESRCH })
}

func TestExecRunnerCrossGenerationStop(t *testing.T) {
	for _, action := range []string{"stop", "purge", "ignoreTerm", "legacy"} {
		t.Run(action, func(t *testing.T) {
			ctx := context.Background()
			old := listeningRunner(t)
			if action == "ignoreTerm" {
				t.Setenv("LATTIX_XRAY_IGNORE_TERM", "1")
			}
			if err := old.Restart(ctx); err != nil {
				t.Fatal(err)
			}
			pid, addr := waitForListener(t, old)
			if action == "legacy" {
				if err := os.Remove(old.pidPath()); err != nil {
					t.Fatal(err)
				}
			}
			next := testExecRunner(t, old.bin, old.configPath)
			if action == "purge" {
				NewManager(next.bin, next.configPath, "", next).PurgeXray()
				if _, err := os.Stat(next.configPath); !os.IsNotExist(err) {
					t.Error("config not purged")
				}
			} else if err := next.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			assertListenerGone(t, pid, addr)
			if _, err := os.Stat(next.configPath + ".pid"); !os.IsNotExist(err) {
				t.Error("pid file not cleaned up")
			}
		})
	}
}

func TestExecRunnerIgnoresShellCommandSuffix(t *testing.T) {
	ctx := context.Background()
	r := listeningRunner(t)
	shell := exec.Command("/bin/sh", "-c", "while :; do /bin/sleep 1; done # "+r.bin+" run -config "+r.configPath)
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = shell.Wait(); close(done) }()
	defer func() { _ = shell.Process.Kill(); <-done }()
	if r.IsRunning(ctx) {
		t.Error("shell mistaken for xray")
	}
	if err := r.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Error("unrelated shell killed")
	case <-time.After(20 * time.Millisecond):
	}
}

func TestExecRunnerRefusesUnverifiedProcess(t *testing.T) {
	ctx := context.Background()
	old := listeningRunner(t)
	if err := old.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	pid, _ := waitForListener(t, old)
	record := old.child
	record.Exe += ".other"
	if err := old.saveProcess(record); err != nil {
		t.Fatal(err)
	}
	next := testExecRunner(t, old.bin, old.configPath)
	if next.probeState(ctx) != runnerStateUnknown || next.Restart(ctx) == nil {
		t.Fatal("unverified identity must block restart")
	}
	NewManager(next.bin, next.configPath, "", next).PurgeXray()
	if _, err := os.Stat(old.configPath); err != nil || syscall.Kill(pid, 0) != nil {
		t.Fatal("purge must preserve files and process on identity mismatch")
	}
}

func TestExecRunnerRestartReplacesPreviousInstance(t *testing.T) {
	for _, scenario := range []string{"symlink", "emptyPATH"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			old := listeningRunner(t)
			if err := old.Restart(ctx); err != nil {
				t.Fatal(err)
			}
			pid, addr := waitForListener(t, old)
			bin := old.bin
			if scenario == "symlink" {
				bin = filepath.Join(t.TempDir(), "xray-new")
				if err := os.Symlink(old.bin, bin); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("PATH", t.TempDir())
			}
			next := testExecRunner(t, bin, old.configPath)
			if err := next.Restart(ctx); err != nil {
				t.Fatal(err)
			}
			newPID, _ := waitForListener(t, next)
			if newPID == pid || !next.IsRunning(ctx) {
				t.Fatal("replacement did not start")
			}
			assertListenerGone(t, pid, addr)
		})
	}
}

func TestExecRunnerGuardianRecoversWithoutPATH(t *testing.T) {
	ctx := context.Background()
	r := listeningRunner(t)
	if err := r.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	pid, _ := waitForListener(t, r)
	t.Setenv("PATH", t.TempDir())
	m := NewManager(r.bin, r.configPath, "", r)
	m.guardianBackoff = []time.Duration{0}
	m.noteDesiredRunning()
	if err := r.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		t.Fatal("child was not reaped")
	}
	if state := r.probeState(ctx); state != runnerStateStopped {
		t.Fatalf("after Wait: state=%v, want stopped", state)
	}
	m.guardianCheck(ctx)
	m.guardianCheck(ctx)
	if m.guardianDown || !r.IsRunning(ctx) {
		t.Fatal("guardian did not restart xray")
	}
	if newPID, _ := waitForListener(t, r); newPID == pid {
		t.Fatal("unchanged PID")
	}
}

func TestLegacyRelativeConfigUsesTargetWorkingDirectory(t *testing.T) {
	ctx := context.Background()
	a := listeningRunner(t)
	dirA := filepath.Dir(a.configPath)
	dirB := t.TempDir()
	t.Chdir(dirB)
	if err := os.WriteFile("xray.json", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(a.bin, "run", "-config", "xray.json")
	cmd.Dir = dirA
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() { _ = cmd.Process.Kill(); <-done }()
	waitForCondition(t, 3*time.Second, "legacy child ready", func() bool {
		_, err := os.Stat(fmt.Sprintf("%s.%d", a.configPath, cmd.Process.Pid))
		return err == nil
	})
	b := testExecRunner(t, a.bin, "xray.json")
	if b.IsRunning(ctx) {
		t.Error("matched same relative name in another directory")
	}
	if err := b.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if got := a.InstanceID(ctx); got == "" || got != processInstanceID(cmd.Process.Pid) {
		t.Fatal("the original runner must still see its live instance")
	}
}

func TestExecRunnerEquivalentConfigPaths(t *testing.T) {
	ctx := context.Background()
	old := listeningRunner(t)
	if err := old.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	pid, _ := waitForListener(t, old)
	alias := filepath.Dir(old.configPath) + "/./xray.json"
	next := testExecRunner(t, old.bin, alias)
	if next.InstanceID(ctx) != old.InstanceID(ctx) {
		t.Error("equivalent config paths did not identify the same instance")
	}
	// 模拟旧版直接在 PID 文件中保存未清理的配置路径。
	record := old.child
	record.Config = alias
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old.pidPath(), data, 0600); err != nil {
		t.Fatal(err)
	}
	if next.InstanceID(ctx) != old.InstanceID(ctx) {
		t.Error("unmodified legacy record with equivalent path rejected")
	}
	if err := old.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-old.done
	if state := next.probeState(ctx); state != runnerStateStopped {
		t.Errorf("after exit: state=%v, want stopped", state)
	}
	if err := next.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	if replacement, _ := waitForListener(t, next); replacement == pid {
		t.Fatal("expected replacement PID")
	}
}
