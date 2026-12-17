//go:build !linux && !darwin

package xray

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// readInstanceID 是其他平台的进程标识回退：
// /proc 不可用，用 ps 的进程启动时刻（lstart）派生——同一进程稳定、重启后变化。
func readInstanceID(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	started := strings.TrimSpace(string(out))
	if started == "" {
		return "", os.ErrInvalid
	}
	return fmt.Sprintf("%d:%s", pid, started), nil
}

func processIDs() ([]int, error)     { return nil, fmt.Errorf("process discovery unsupported") }
func processCWD(int) (string, error) { return "", fmt.Errorf("process cwd unsupported") }
func processArgs(int) (string, []string, error) {
	return "", nil, fmt.Errorf("process argv unsupported")
}
