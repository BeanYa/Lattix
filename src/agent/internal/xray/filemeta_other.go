//go:build !linux && !darwin

package xray

import "os"

func fileIdentityFromInfo(os.FileInfo) fileIdentity {
	return fileIdentity{}
}
