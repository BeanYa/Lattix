package xray

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// 仅旧版相对路径需要查询 cwd。用绝对命令路径与 NUL 分隔字段，保留文件名中的空白。
func processCWD(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-F0n").Output()
	if err != nil {
		return "", err
	}
	for field := range bytes.SplitSeq(out, []byte{0}) {
		if bytes.HasPrefix(field, []byte("n/")) {
			return string(field[1:]), nil
		}
	}
	return "", os.ErrInvalid
}

// 内核启动时间精确到微秒，不依赖 PATH 中的 ps。
func readInstanceID(pid int) (string, error) {
	if pid <= 0 {
		return "", os.ErrInvalid
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", pid, kp.Proc.P_starttime.Nano()), nil
}

func processIDs() ([]int, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(list))
	for _, kp := range list {
		ids = append(ids, int(kp.Proc.P_pid))
	}
	return ids, nil
}

// KERN_PROCARGS2: argc、可执行路径、NUL 填充、argv、环境变量。
// 只取 argc 个参数，避免把环境变量或单个 shell 参数误当作启动命令。
func processArgs(pid int) (string, []string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	if len(raw) < 4 {
		return "", nil, unix.EINVAL
	}
	n := binary.NativeEndian.Uint32(raw)
	exe, rest, ok := bytes.Cut(raw[4:], []byte{0})
	if !ok || n > 5 || n < 4 {
		return "", nil, unix.EINVAL
	}
	rest = bytes.TrimLeft(rest, "\x00")
	args := make([]string, 0, n)
	for range n {
		arg, tail, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			return "", nil, unix.EINVAL
		}
		args = append(args, string(arg))
		rest = tail
	}
	return string(exe), args, nil
}
