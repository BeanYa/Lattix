//go:build linux

package xray

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// readInstanceID 以 /proc/<pid>/stat 的 starttime 派生 Xray 进程标识（相对时刻，
// 同一进程稳定、重启后变化）；生产环境（Linux）用该实现。
func readInstanceID(pid int) (string, error) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	return parseProcStat(pid, raw)
}

func processCWD(pid int) (string, error) {
	return os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
}

func processIDs() ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		info, err := entry.Info()
		if err == nil && int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() {
			ids = append(ids, pid)
		}
	}
	return ids, nil
}

func processArgs(pid int) (string, []string, error) {
	dir := fmt.Sprintf("/proc/%d/", pid)
	raw, err := os.ReadFile(dir + "cmdline")
	if err != nil {
		return "", nil, err
	}
	args, err := parseProcCmdline(raw)
	if err != nil {
		return "", nil, fmt.Errorf("read pid %d cmdline: %w", pid, err)
	}
	exe, err := os.Readlink(dir + "exe")
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSuffix(exe, " (deleted)"), args, nil
}
