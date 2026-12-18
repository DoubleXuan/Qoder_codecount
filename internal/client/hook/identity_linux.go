package hook

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// ext4 may immediately reuse the inode after checkout. Include the birth
// timestamp when the filesystem provides one.
func fileIdentity(path string) string {
	var v unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_INO|unix.STATX_BTIME, &v) != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", v.Dev_major, v.Dev_minor, v.Ino, v.Btime.Sec, v.Btime.Nsec)
}
