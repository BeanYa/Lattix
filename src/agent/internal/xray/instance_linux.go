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
	// comm is parenthesized and may contain spaces. Fields after the closing
	// parenthesis start at proc field 3; starttime is field 22.
	close := strings.LastIndexByte(string(raw), ')')
	if close < 0 {
		return "", os.ErrInvalid
	}
	fields := strings.Fields(string(raw)[close+1:])
	if len(fields) <= 19 {
		return "", os.ErrInvalid
	}
	// 孤儿可能已退出但尚未被 PID 1 回收。这时 kill(pid, 0) 仍可能成功。
	if fields[0] == "Z" || fields[0] == "X" {
		return "", os.ErrProcessDone
	}
	return fmt.Sprintf("%d:%s", pid, fields[19]), nil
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
	exe, err := os.Readlink(dir + "exe")
	if err != nil {
		return "", nil, err
	}
	return strings.TrimSuffix(exe, " (deleted)"), strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), nil
}
