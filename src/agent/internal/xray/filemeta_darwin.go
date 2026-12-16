//go:build darwin

package xray

import (
	"os"
	"syscall"
	"time"
)

func fileIdentityFromInfo(info os.FileInfo) fileIdentity {
	if info == nil {
		return fileIdentity{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return fileIdentity{}
	}
	return fileIdentity{
		inode: st.Ino,
		ctime: time.Unix(st.Ctimespec.Sec, st.Ctimespec.Nsec),
		valid: true,
	}
}
