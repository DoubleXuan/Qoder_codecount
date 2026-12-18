//go:build !windows && !linux

package hook

import (
	"fmt"
	"os"
	"syscall"
)

// File identity is only a continuity hint across branches.
func fileIdentity(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}
