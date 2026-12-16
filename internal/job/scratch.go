package job

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// stepsDir is kept when scratch is removed, because humans open the step files, such as
// steps/<seq>/*.html, through file:// links long after the job ends.
const stepsDir = "steps"

// RemoveScratch removes everything in job id's directory except steps/, and keeps the directory.
// A missing directory is not an error.
func (p Paths) RemoveScratch(id string) error { //nostyle:recvtype
	// An empty or nested id would name the jobs directory itself or another job's.
	if id == "" || id != filepath.Base(id) || id == "." || id == ".." {
		return fmt.Errorf("invalid job id %q", id)
	}
	dir := p.JobDir(id)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.Name() == stepsDir {
			continue
		}
		if err := removeAll(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeAll is os.RemoveAll that also removes trees whose directories are not writable, such as
// a Go module cache, by making them writable when the first attempt is refused.
func removeAll(path string) error {
	err := os.RemoveAll(path)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// WalkDir does not follow symlinks, so only directories inside the tree are changed. Read and
	// search are added too, since a directory without them cannot be listed to be emptied.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			// A worker that swaps a directory for a symlink here could only redirect a chmod to
			// files of its own user, which it can already change, so os.Root is not worth it.
			_ = os.Chmod(p, info.Mode().Perm()|0o700) //nolint:gosec // see above
		}
		return nil
	})
	return os.RemoveAll(path)
}

// DiskUsage returns the bytes of the files in job id's directory outside steps/ and inside it,
// without following symlinks. It fails when the directory cannot be read, such as when it does
// not exist, and skips anything below it that cannot be read.
func (p Paths) DiskUsage(id string) (scratch, steps int64, err error) { //nostyle:recvtype
	dir := p.JobDir(id)
	stepsPath := filepath.Join(dir, stepsDir)
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == dir {
				return err
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // a file removed during the walk is not counted
		}
		if rel, _ := filepath.Rel(stepsPath, path); filepath.IsLocal(rel) {
			steps += info.Size()
		} else {
			scratch += info.Size()
		}
		return nil
	})
	return scratch, steps, err
}
