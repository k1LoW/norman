package job

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// stepsDir is kept when scratch is removed, because humans open the step files, such as
// steps/<seq>/*.html, through file:// links long after the job ends.
const stepsDir = "steps"

// RemoveScratch removes everything in job id's directory except steps/, and keeps the directory.
// A linked git worktree found in it is kept with the directories leading to it, because
// teardown leaves one that is dirty or that another job claims, and removing its files would
// destroy uncommitted work or leave a stale registration in the user's repository.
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
	// A directory a worker left without write permission would refuse every removal in it.
	if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(dir, info.Mode().Perm()|0o700) //nolint:gosec // the job directory belongs to norman and the job
	}
	var errs []error
	for _, e := range entries {
		if e.Name() == stepsDir {
			continue
		}
		if err := removeKeepingWorktrees(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeKeepingWorktrees removes path except for linked worktrees below it and the directories
// that lead to them.
func removeKeepingWorktrees(path string) error {
	if !holdsWorktree(path) {
		return removeAll(path)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if isWorktree(path) || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if err := removeKeepingWorktrees(filepath.Join(path, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// isWorktree reports whether dir is a linked git worktree, whose .git is a file that points into
// the repository's worktrees directory. A submodule's .git file points elsewhere.
func isWorktree(dir string) bool {
	f := filepath.Join(dir, ".git")
	info, err := os.Lstat(f)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return false
	}
	b, err := os.ReadFile(f) //nolint:gosec // inside the job directory
	if err != nil {
		return false
	}
	return strings.HasPrefix(string(b), "gitdir:") && strings.Contains(string(b), "/worktrees/")
}

// holdsWorktree reports whether path is, or contains, a linked git worktree. Symlinks are not followed.
func holdsWorktree(path string) bool {
	found := false
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found || !d.IsDir() {
			return nil
		}
		if isWorktree(p) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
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
	seen := map[fileID]bool{}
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
		// A hard-linked file, as cargo lays out target/, takes its disk once however many names it has.
		if id, multi := linkedID(info); multi {
			if seen[id] {
				return nil
			}
			seen[id] = true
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
