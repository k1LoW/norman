//go:build unix

package job

import (
	"io/fs"
	"syscall"
)

type fileID struct{ dev, ino uint64 }

// linkedID returns the identity of a file that has more than one name.
func linkedID(info fs.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink < 2 {
		return fileID{}, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true //nolint:gosec,unconvert // identity only
}
