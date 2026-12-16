//go:build !unix

package job

import "io/fs"

type fileID struct{}

func linkedID(fs.FileInfo) (fileID, bool) { return fileID{}, false }
