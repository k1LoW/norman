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
// Linked git worktrees found in it are kept with the directories leading to them, and so is the
// repository holding their metadata when it lives in the job directory too, because teardown
// leaves a worktree that is dirty or that another job claims, and removing its files would
// destroy uncommitted work or leave a stale registration in the user's repository. A subtree
// that cannot be read is kept as well, since nothing proves it holds no worktree.
// A missing directory is not an error.
func (p Paths) RemoveScratch(id string) error { //nostyle:recvtype
	// An empty or nested id would name the jobs directory itself or another job's.
	if id == "" || id != filepath.Base(id) || id == "." || id == ".." {
		return fmt.Errorf("invalid job id %q", id)
	}
	dir := p.JobDir(id)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// ReadDir and RemoveAll would follow a link here and empty whatever it points at.
	if !info.IsDir() {
		return fmt.Errorf("job directory %s is not a directory", dir)
	}
	// A directory a worker left without write permission would refuse every removal in it.
	if info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(dir, info.Mode().Perm()|0o700) //nolint:gosec // the job directory belongs to norman and the job
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	keep := protectedPaths(dir)
	var errs []error
	for _, e := range entries {
		if e.Name() == stepsDir {
			continue
		}
		if err := removeExcept(filepath.Join(dir, e.Name()), keep); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeExcept removes path except for the subtrees in keep and the directories leading to them.
func removeExcept(path string, keep []string) error {
	descend := false
	for _, k := range keep {
		if k == path || strings.HasPrefix(path, k+string(filepath.Separator)) {
			return nil
		}
		if strings.HasPrefix(k, path+string(filepath.Separator)) {
			descend = true
		}
	}
	if !descend {
		return removeAll(path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if err := removeExcept(filepath.Join(path, e.Name()), keep); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// protectedPaths returns the subtrees of dir that must survive: each linked worktree, the
// repository whose metadata a worktree points at when that is inside dir, and each directory
// that cannot be read even after making it readable. Symlinks are not followed.
func protectedPaths(dir string) []string {
	var keep []string
	fixed := map[string]bool{}
	for {
		keep = keep[:0]
		retry := false
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if d != nil && d.IsDir() {
					// Read and search are added, as removeAll does, so that the walk can look inside.
					if info, ierr := os.Lstat(p); ierr == nil && !fixed[p] && info.Mode().Perm()&0o500 != 0o500 {
						fixed[p] = true
						if os.Chmod(p, info.Mode().Perm()|0o700) == nil { //nolint:gosec // see removeAll
							retry = true
							return filepath.SkipAll
						}
					}
					keep = append(keep, p)
				}
				return nil
			}
			if !d.IsDir() {
				return nil
			}
			if p == filepath.Join(dir, stepsDir) {
				return filepath.SkipDir
			}
			gitdir, ok := worktreeGitDir(p)
			if !ok {
				return nil
			}
			keep = append(keep, p)
			if repo, ok := repoInside(dir, gitdir); ok {
				keep = append(keep, repo)
			}
			return filepath.SkipDir
		})
		if !retry {
			return keep
		}
	}
}

// worktreeGitDir reports whether dir is a linked git worktree, whose .git is a file that points
// into the repository's worktrees directory, and returns that directory. A submodule's .git file
// points elsewhere. A .git file that cannot be looked up or read is taken for a worktree, because deleting
// a checkout by mistake loses work and keeping one only costs disk.
func worktreeGitDir(dir string) (string, bool) {
	f := filepath.Join(dir, ".git")
	info, err := os.Lstat(f)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if err != nil {
		// A directory that can be listed but not searched hides its marker, such as mode 0400.
		return "", true
	}
	if !info.Mode().IsRegular() {
		return "", false
	}
	b, err := os.ReadFile(f) //nolint:gosec // inside the job directory
	if err != nil {
		return "", true
	}
	rest, ok := strings.CutPrefix(string(b), "gitdir:")
	if !ok {
		return "", false
	}
	gitdir := filepath.Clean(strings.TrimSpace(rest))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	if !strings.Contains(gitdir, string(filepath.Separator)+"worktrees"+string(filepath.Separator)) {
		return "", false
	}
	return gitdir, true
}

// repoInside returns the repository that holds the metadata gitdir (<common>/worktrees/<name>)
// when it is inside dir. That is the directory holding the .git directory, so that the
// repository's own working files are not deleted out from under the worktree, or the common
// directory itself when it is a bare repository or dir itself is the repository.
func repoInside(dir, gitdir string) (string, bool) {
	if gitdir == "" {
		return "", false
	}
	common := filepath.Dir(filepath.Dir(gitdir))
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	realCommon, err := filepath.EvalSymlinks(common)
	if err != nil {
		return "", false
	}
	target := realCommon
	if filepath.Base(realCommon) == ".git" && filepath.Dir(realCommon) != realDir {
		target = filepath.Dir(realCommon)
	}
	rel, err := filepath.Rel(realDir, target)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	return filepath.Join(dir, rel), true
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
	// Files in steps/ are counted first, so that a hard link shared with scratch is reported as
	// the kept bytes it is, and not as bytes that removing scratch would free.
	count := func(root string, total *int64, skip string) error {
		return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == dir {
					return err
				}
				return nil
			}
			if d.IsDir() && path == skip {
				return filepath.SkipDir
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
			*total += info.Size()
			return nil
		})
	}
	if _, serr := os.Lstat(dir); serr != nil {
		return 0, 0, serr
	}
	_ = count(stepsPath, &steps, "")
	err = count(dir, &scratch, stepsPath)
	return scratch, steps, err
}
