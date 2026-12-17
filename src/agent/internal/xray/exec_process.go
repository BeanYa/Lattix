package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"lattix/agent/internal/fileutil"
)

// 同配置的下一代 Agent 即使改用其他二进制路径，也能按原启动身份接管。
// 不单凭 PID 发信号：PID 可能复用，进程也可能在原 PID 上 exec 其他程序。
type execProcess struct {
	PID    int    `json:"pid"`
	ID     string `json:"instance_id"`
	Bin    string `json:"bin"`
	Config string `json:"config_path"`
	Exe    string `json:"exe"`
}

func processInstanceID(pid int) string {
	id, _ := readInstanceID(pid)
	return id
}

// pid 为 0 时使用当前 Agent 的工作目录。Abs 和 Join 会在解析软链前
// 折叠 link/..，因此这里只拼接目录，保留内核实际遍历的路径。
func absolutePathForPID(pid int, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	var dir string
	var err error
	if pid == 0 {
		dir, err = os.Getwd()
	} else {
		dir, err = processCWD(pid)
	}
	if err != nil || !filepath.IsAbs(dir) {
		return ""
	}
	return dir + string(filepath.Separator) + path
}

func configIdentity(path string) string {
	abs := absolutePathForPID(0, path)
	if abs == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	// 配置可能尚未落盘。Split 会保留原始父目录中的软链与 ..。
	parent, name := filepath.Split(abs)
	if dir, err := filepath.EvalSymlinks(parent); err == nil {
		return filepath.Join(dir, name)
	}
	return abs
}

func (r *ExecRunner) pidPath() string { return configIdentity(r.configPath) + ".pid" }

func (r *ExecRunner) saveProcess(p execProcess) error {
	p.Config = configIdentity(p.Config)
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return fileutil.WriteFileAtomic(r.pidPath(), data, 0600)
}

func (p execProcess) alive() (bool, error) {
	id, err := readInstanceID(p.PID)
	if err == nil {
		return id == p.ID, nil
	}
	if errors.Is(err, os.ErrProcessDone) || errors.Is(syscall.Kill(p.PID, 0), syscall.ESRCH) {
		return false, nil
	}
	return false, fmt.Errorf("cannot verify xray pid %d: %w", p.PID, err)
}

// 同配置、同一启动时刻、同一内核可执行路径，且逐项核对 argv。
func (p execProcess) verify() (bool, error) {
	if live, err := p.alive(); err != nil || !live {
		return false, err
	}
	exe, args, err := processArgs(p.PID)
	if err != nil {
		return false, err
	}
	if exe != p.Exe || !matchesXrayArgs(p.PID, args, p.Bin, p.Config) {
		return false, fmt.Errorf("xray pid %d executable or arguments changed", p.PID)
	}
	return true, nil
}

func matchesXrayArgs(pid int, args []string, bin, cfg string) bool {
	// 脚本形式的测试/开发二进制由内核在脚本路径之前插入解释器。
	if len(args) == 5 && args[1] == bin && bin != "-c" {
		args = args[1:]
	}
	if len(args) != 4 || args[0] != bin || args[1] != "run" || (args[2] != "-config" && args[2] != "-c") || args[3] == "" {
		return false
	}
	want := configIdentity(cfg)
	return want != "" && configIdentity(absolutePathForPID(pid, args[3])) == want
}

func (r *ExecRunner) readRecord() (execProcess, error) {
	var p execProcess
	raw, err := os.ReadFile(r.pidPath())
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	if p.PID <= 1 || p.PID == os.Getpid() || p.ID == "" || p.Config == "" || p.Bin == "" || p.Exe == "" {
		return execProcess{}, fmt.Errorf("invalid xray process record %s", r.pidPath())
	}
	if !filepath.IsAbs(p.Config) {
		// 已退出的旧实例没有 cwd，清理记录时只需核对启动标识。
		if live, err := p.alive(); err != nil || !live {
			return p, err
		}
	}
	p.Config = configIdentity(absolutePathForPID(p.PID, p.Config))
	if p.Config == "" || p.Config != configIdentity(r.configPath) {
		return execProcess{}, fmt.Errorf("invalid xray process record %s", r.pidPath())
	}
	return p, nil
}

func (r *ExecRunner) previousProcess(ctx context.Context) (execProcess, error) {
	p, err := r.readRecord()
	if errors.Is(err, os.ErrNotExist) {
		return r.discoverProcess(ctx)
	}
	if err != nil {
		return execProcess{}, err
	}
	live, err := p.verify()
	if err != nil {
		return execProcess{}, err
	}
	if !live {
		return execProcess{}, nil
	}
	return p, nil
}

// 兼容升级前尚无 PID 文件的实例。只接受同一用户、实际可执行文件和精确 argv 都匹配的进程。
func (r *ExecRunner) discoverProcess(ctx context.Context) (execProcess, error) {
	var found execProcess
	path, err := exec.LookPath(r.bin)
	if err != nil {
		return found, nil
	}
	target, err := os.Stat(path)
	if err != nil {
		return found, err
	}
	ids, err := processIDs()
	if err != nil {
		return found, err
	}
	for _, pid := range ids {
		if ctx.Err() != nil {
			return execProcess{}, ctx.Err()
		}
		if pid <= 1 || pid == os.Getpid() {
			continue
		}
		exe, args, err := processArgs(pid)
		if err != nil || len(args) != 4 {
			continue
		}
		file, err := os.Stat(absolutePathForPID(pid, exe))
		if err != nil || !os.SameFile(target, file) || !matchesXrayArgs(pid, args, args[0], r.configPath) {
			continue
		}
		if args[0] != r.bin {
			original, err := os.Stat(absolutePathForPID(pid, args[0]))
			if err != nil || !os.SameFile(target, original) {
				continue
			}
		}
		if found.PID != 0 {
			return execProcess{}, fmt.Errorf("multiple xray processes for %s", r.configPath)
		}
		found = execProcess{pid, processInstanceID(pid), args[0], r.configPath, exe}
		if found.ID == "" {
			return execProcess{}, fmt.Errorf("cannot identify xray pid %d", pid)
		}
	}
	return found, nil
}

// 先优雅退出，超时再强杀。每次向跨代进程发信号前重新验证身份；未确认退出时禁止启动下一实例。
func terminateProcess(ctx context.Context, p execProcess, child *exec.Cmd, done <-chan struct{}) error {
	var proc *os.Process
	if child != nil {
		proc = child.Process
	} else {
		var err error
		proc, err = os.FindProcess(p.PID)
		if err != nil {
			return err
		}
		defer proc.Release()
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if err := ctx.Err(); err != nil {
			return err
		}
		if child == nil {
			if live, err := p.verify(); err != nil || !live {
				return err
			}
		}
		if err := proc.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		deadline := time.After(time.Second)
	wait:
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				return nil
			case <-deadline:
				break wait
			case <-ticker.C:
				if child == nil {
					if live, err := p.alive(); err != nil || !live {
						return err
					}
				}
			}
		}
	}
	return fmt.Errorf("xray pid %d did not exit", p.PID)
}
