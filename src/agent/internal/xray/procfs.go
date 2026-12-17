package xray

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// /proc/<pid>/stat 的 comm 可以包含空格和右括号。最后一个右括号之后
// 从第 3 字段 state 开始，第 22 字段 starttime 标识本次启动。
func parseProcStat(pid int, raw []byte) (string, error) {
	line := string(raw)
	end := strings.LastIndexByte(line, ')')
	if end < 0 || !strings.HasPrefix(line, strconv.Itoa(pid)+" (") {
		return "", os.ErrInvalid
	}
	fields := strings.Fields(line[end+1:])
	if len(fields) < 20 {
		return "", os.ErrInvalid
	}
	// 僵尸已退出，等待 PID 1 回收时 kill(pid, 0) 仍可能成功。
	if fields[0] == "Z" || fields[0] == "X" {
		return "", os.ErrProcessDone
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%s", pid, fields[19]), nil
}

// Linux 上 Start 刚返回时 cmdline 可能暂时为空。只接受完整的 NUL 分隔参数。
// 保留中间及末尾的空参数，不能把多出的参数当成精确匹配。
func parseProcCmdline(raw []byte) ([]string, error) {
	if len(raw) == 0 || raw[len(raw)-1] != 0 {
		return nil, os.ErrInvalid
	}
	return strings.Split(string(raw[:len(raw)-1]), "\x00"), nil
}
