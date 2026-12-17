package xray

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// runnerState distinguishes a confirmed running/stopped xray from probe
// timeouts/errors and from systemd-managed auto-restart transitions.
type runnerState int

const (
	runnerStateUnknown runnerState = iota
	runnerStateRunning
	runnerStateStopped
	runnerStateStarting
)

// runnerStateProber is optionally implemented by runners that can distinguish
// confirmed state from probe uncertainty/systemd auto-restart.
type runnerStateProber interface {
	probeState(ctx context.Context) runnerState
}

// Runner 抽象 xray 服务控制（§6 兜底重启）：
// 生产环境用 systemd（systemctl restart xray），dev 环境用 exec（直接拉起子进程）。
type Runner interface {
	// Restart 以当前 config.json 重启 xray。
	Restart(ctx context.Context) error
	// IsRunning 报告 xray 是否在运行（遥测，§13）。
	IsRunning(ctx context.Context) bool
	// Stop 停止 xray（uninstall purge_xray 时调用，§5）。
	Stop(ctx context.Context) error
}

// NewRunner 按 kind 创建 Runner：systemd（默认）| exec（dev）。
func NewRunner(kind, bin, configPath string) Runner {
	if kind == "exec" {
		// 固定启动目录，后续子进程不再携带有歧义的相对配置路径。
		if abs, err := filepath.Abs(configPath); err == nil && configPath != "" {
			configPath = abs
		}
		return &ExecRunner{bin: bin, configPath: configPath}
	}
	return &SystemdRunner{unit: "xray"}
}

// SystemdRunner 通过 systemctl 管理 xray.service（生产，install.sh 注册的单元）。
type SystemdRunner struct {
	unit        string
	restartHook func()
}

func (r *SystemdRunner) setRestartHook(hook func()) { r.restartHook = hook }

func (r *SystemdRunner) notifyRestart() {
	if r.restartHook != nil {
		r.restartHook()
	}
}

// Restart 实现 Runner。
func (r *SystemdRunner) Restart(ctx context.Context) error {
	defer r.notifyRestart()
	cmdCtx, cancel := context.WithTimeout(ctx, runnerRestartTimeout)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "systemctl", "restart", r.unit).CombinedOutput()
	if err != nil {
		return r.restartErr(err, string(out))
	}
	return nil
}

// restartErr 汇总重启失败详情：systemd stderr（截断 8 行）+ xray journal 尾部（best-effort）。
func (r *SystemdRunner) restartErr(err error, output string) error {
	detail := firstLines(output, 8)
	if tail := journalTail(context.Background(), r.unit, 20); tail != "" {
		detail += "; journal: " + tail
	}
	detail = trimDetail(detail)
	if detail != "" {
		return fmt.Errorf("systemctl restart %s: %v: %s", r.unit, err, detail)
	}
	return fmt.Errorf("systemctl restart %s: %v", r.unit, err)
}

// journalTail 抓取 systemd 单元最近 n 行 journal（失败/超时返回空串）。
var journalTail = journalTailImpl

func journalTailImpl(ctx context.Context, unit string, n int) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(n), "--no-pager", "-o", "cat").Output()
	if err != nil {
		return ""
	}
	return trimDetail(string(out))
}

// firstLines 返回前 n 行（去空白、以 " | " 连接）。
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " | ")
}

// trimDetail 截断诊断文本到 2000 字符（防刷爆错误消息/日志列）。
func trimDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 2000 {
		s = s[:2000]
	}
	return s
}

// systemdActiveStateState maps `systemctl is-active` output to a runner state.
// activating/auto-restart/deactivating are systemd-managed transitions that
// the guardian must observe without racing a competing restart.
func systemdActiveStateState(state string) runnerState {
	switch state {
	case "active", "reloading", "refreshing":
		return runnerStateRunning
	case "activating", "deactivating", "auto-restart",
		"start-pre", "start", "start-post",
		"stop", "stop-watchdog", "stop-sigterm", "stop-sigkill", "stop-post",
		"final-watchdog", "final-sigterm", "final-sigkill":
		return runnerStateStarting
	case "inactive", "failed", "dead", "maintenance", "exited":
		return runnerStateStopped
	default:
		if strings.HasPrefix(state, "auto-restart") ||
			strings.HasPrefix(state, "start-") ||
			strings.HasPrefix(state, "stop-") ||
			strings.HasPrefix(state, "final-") {
			return runnerStateStarting
		}
		return runnerStateUnknown
	}
}

func (r *SystemdRunner) probeState(ctx context.Context) runnerState {
	if ctx.Err() != nil {
		return runnerStateUnknown
	}
	cmdCtx, cancel := context.WithTimeout(ctx, runnerShortTimeout)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "systemctl", "is-active", r.unit).Output()
	if cmdCtx.Err() != nil || ctx.Err() != nil {
		return runnerStateUnknown
	}
	state := strings.TrimSpace(string(out))
	if state == "" {
		if err == nil {
			// Compatibility with command wrappers that only signal via exit code.
			return runnerStateRunning
		}
		return runnerStateUnknown
	}
	return systemdActiveStateState(state)
}

// IsRunning 实现 Runner。
func (r *SystemdRunner) IsRunning(ctx context.Context) bool {
	return r.probeState(ctx) == runnerStateRunning
}

// Stop 实现 Runner。
func (r *SystemdRunner) Stop(ctx context.Context) error {
	cmdCtx, cancel := context.WithTimeout(ctx, runnerRestartTimeout)
	defer cancel()
	return exec.CommandContext(cmdCtx, "systemctl", "stop", r.unit).Run()
}

func (r *SystemdRunner) InstanceID(ctx context.Context) string {
	cmdCtx, cancel := context.WithTimeout(ctx, runnerShortTimeout)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, "systemctl", "show", "--property=MainPID", "--value", r.unit).Output()
	if err != nil {
		return ""
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return ""
	}
	return processInstanceID(pid)
}

// execRunnerStartupObservation bounds how long ExecRunner waits after Start to
// detect a start-then-crash configuration error. Variable for tests.
var execRunnerStartupObservation = 500 * time.Millisecond

// ExecRunner 直接拉起 xray 子进程（dev 联调用，输出并入 agent 日志）。
type ExecRunner struct {
	bin        string
	configPath string
	// startupObservation optionally overrides execRunnerStartupObservation for
	// this runner instance (tests).
	startupObservation time.Duration

	mu          sync.Mutex
	cmd         *exec.Cmd
	done        chan struct{}
	child       execProcess
	restartHook func()
}

func (r *ExecRunner) setRestartHook(hook func()) { r.restartHook = hook }

func (r *ExecRunner) notifyRestart() {
	if r.restartHook != nil {
		r.restartHook()
	}
}

// Restart 只有在确认同配置旧实例退出后才启动替代进程。
func (r *ExecRunner) Restart(ctx context.Context) error {
	defer r.notifyRestart()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.stopLocked(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(r.bin, "run", "-config", r.configPath)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	r.cmd, r.done = cmd, done
	go func() { _ = cmd.Wait(); close(done) }()
	// 即使读取身份失败也保留 PID，使 stopLocked 能通过本代进程句柄回收子进程。
	r.child = execProcess{PID: pid, Bin: r.bin, Config: r.configPath}
	err := waitForChildIdentity(ctx, done, func() error {
		exe, args, err := processArgs(pid)
		if err != nil {
			return err
		}
		// 经 PATH 启动的 shebang 脚本在 argv[1] 中使用可执行文件的查找结果。
		bin := r.bin
		if len(args) == 5 {
			bin = cmd.Path
		}
		if exe == "" || !matchesXrayArgs(pid, args, bin, r.configPath) {
			return fmt.Errorf("unexpected executable or argv (%d arguments)", len(args))
		}
		id, err := readInstanceID(pid)
		if err != nil {
			return err
		}
		r.child.Exe, r.child.ID, r.child.Bin = exe, id, bin
		return nil
	})
	if err == nil {
		err = r.saveProcess(r.child)
	}
	if err != nil {
		// 不能留下下一代 Agent 无法识别的子进程。
		return errors.Join(fmt.Errorf("register xray pid %d: %w", pid, err), r.stopLocked(context.Background()))
	}
	log.Printf("xray: started child pid=%d", pid)
	delay := r.startupObservation
	if delay <= 0 {
		delay = execRunnerStartupObservation
	}
	select {
	case <-ctx.Done():
		return errors.Join(ctx.Err(), r.stopLocked(context.Background()))
	case <-done:
		return errors.Join(fmt.Errorf("xray 启动后立即退出"), r.stopLocked(context.Background()))
	case <-time.After(delay):
		return nil
	}
}

// Start 成功时 Linux 的 cmdline 可能尚未就绪。仅对本代新进程短时重试，
// 不放宽身份校验，也不把一次读取失败计入 Guardian 的崩溃退避。
func waitForChildIdentity(ctx context.Context, done <-chan struct{}, identify func() error) error {
	const timeout = 300 * time.Millisecond
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for delay := 5 * time.Millisecond; ; delay = min(2*delay, 20*time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-done:
			return os.ErrProcessDone
		default:
		}
		err := identify()
		if err == nil || errors.Is(err, os.ErrProcessDone) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return os.ErrProcessDone
		case <-deadline.C:
			return fmt.Errorf("identity not ready within %s: %w", timeout, err)
		case <-time.After(delay):
		}
	}
}

func (r *ExecRunner) stopLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if configIdentity(r.configPath) == "" {
		return fmt.Errorf("invalid xray config path %q", r.configPath)
	}
	p := r.child
	if r.cmd == nil {
		var err error
		p, err = r.previousProcess(ctx)
		if err != nil {
			return err
		}
	}
	if p.PID != 0 {
		if err := terminateProcess(ctx, p, r.cmd, r.done); err != nil {
			return err
		}
		// 旧 Agent 延迟清理时不能删掉新一代的记录，或覆盖其正在运行的实例。
		record, err := r.readRecord()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil && record.ID != p.ID {
			return fmt.Errorf("xray instance changed during stop")
		}
	}
	r.cmd, r.done, r.child = nil, nil, execProcess{}
	if err := os.Remove(r.pidPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (r *ExecRunner) IsRunning(ctx context.Context) bool {
	return r.probeState(ctx) == runnerStateRunning
}

func (r *ExecRunner) probeState(ctx context.Context) runnerState {
	_, state := r.probeProcess(ctx)
	return state
}

func (r *ExecRunner) probeProcess(ctx context.Context) (execProcess, runnerState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return execProcess{}, runnerStateUnknown
	}
	if r.cmd != nil {
		// 本代 Wait 已确认退出，不能再退回跨代探测。
		select {
		case <-r.done:
			return execProcess{}, runnerStateStopped
		default:
			return r.child, runnerStateRunning
		}
	}
	p, err := r.previousProcess(ctx)
	if err != nil {
		return execProcess{}, runnerStateUnknown
	}
	if p.PID == 0 {
		return execProcess{}, runnerStateStopped
	}
	return p, runnerStateRunning
}

func (r *ExecRunner) Stop(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopLocked(ctx)
}

func (r *ExecRunner) InstanceID(ctx context.Context) string {
	p, _ := r.probeProcess(ctx)
	return p.ID
}
