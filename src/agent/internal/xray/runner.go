package xray

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	cancel      context.CancelFunc
	done        chan struct{}
	childPID    atomic.Int64
	restartHook func()
}

func (r *ExecRunner) setRestartHook(hook func()) { r.restartHook = hook }

func (r *ExecRunner) notifyRestart() {
	if r.restartHook != nil {
		r.restartHook()
	}
}

// pgrep/pkill -f 使用扩展正则；按启动命令和完整配置路径匹配，避免误认或
// 清理配置路径仅前缀相同、或含正则元字符的其他实例。
func (r *ExecRunner) processMatchPattern() string {
	return "(^|[[:space:]/])" + regexp.QuoteMeta(r.bin+" run -config "+r.configPath) + "$"
}

// Restart 实现 Runner：杀掉旧子进程后以当前配置重新拉起。
func (r *ExecRunner) Restart(ctx context.Context) error {
	defer r.notifyRestart()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	// dev 联调善后：agent 自身重启后 r.cmd 为空，上一代 xray 孤儿仍在运行
	// （占用 API/业务端口，新实例会 bind 失败），按配置路径清场并等待退出。
	pkillCtx, cancelPkill := context.WithTimeout(ctx, runnerShortTimeout)
	_ = exec.CommandContext(pkillCtx, "pkill", "-9", "-f", r.processMatchPattern()).Run()
	cancelPkill()
	for i := 0; i < 20; i++ {
		if r.probeState(ctx) != runnerStateRunning {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(runCtx, r.bin, "run", "-config", r.configPath)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	r.cmd = cmd
	r.cancel = cancel
	done := make(chan struct{})
	r.done = done
	r.childPID.Store(int64(cmd.Process.Pid))
	log.Printf("xray: started child pid=%d", cmd.Process.Pid)
	go func() {
		_ = cmd.Wait()
		r.childPID.Store(0)
		close(done)
	}()
	// 短暂观察，尽早发现"启动即崩"（如配置实际不可用）。
	delay := r.startupObservation
	if delay <= 0 {
		delay = execRunnerStartupObservation
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	if r.childPID.Load() == 0 {
		r.stopLocked()
		return fmt.Errorf("xray 启动后立即退出")
	}
	return nil
}

func (r *ExecRunner) stopLocked() {
	if r.cancel != nil {
		r.cancel()
		r.cancel = nil
	}
	if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	if r.done != nil {
		<-r.done
		r.done = nil
	}
	r.cmd = nil
	r.childPID.Store(0)
}

// IsRunning 实现 Runner。
func (r *ExecRunner) IsRunning(ctx context.Context) bool {
	return r.probeState(ctx) == runnerStateRunning
}

func (r *ExecRunner) probeState(ctx context.Context) runnerState {
	_, state := r.probeProcess(ctx)
	return state
}

// Agent 重启后没有上一代 xray 的子进程句柄，仍需确认它是否在运行。
// 仅 pgrep 退出码 1 表示确认无匹配。探测失败时保持 unknown，避免误触发重启。
func (r *ExecRunner) probeProcess(ctx context.Context) (int, runnerState) {
	if ctx.Err() != nil {
		return 0, runnerStateUnknown
	}
	if pid := r.childPID.Load(); pid > 0 {
		return int(pid), runnerStateRunning
	}
	checkCtx, cancel := context.WithTimeout(ctx, runnerShortTimeout)
	defer cancel()
	out, err := exec.CommandContext(checkCtx, "pgrep", "-f", r.processMatchPattern()).Output()
	if checkCtx.Err() != nil {
		return 0, runnerStateUnknown
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return 0, runnerStateStopped
		}
		return 0, runnerStateUnknown
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return 0, runnerStateUnknown
	}
	return pid, runnerStateRunning
}

// Stop 实现 Runner：杀掉 xray 子进程（未运行时为空操作）。
func (r *ExecRunner) Stop(context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	return nil
}

func (r *ExecRunner) InstanceID(ctx context.Context) string {
	pid, state := r.probeProcess(ctx)
	if state != runnerStateRunning {
		return ""
	}
	return processInstanceID(pid)
}
