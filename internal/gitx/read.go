package gitx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// reader is one `git cat-file --batch-command` that stays up between reads. Starting a git process
// costs far more than the read it does, on macOS above all, and a pass of the server makes tens of
// reads. Git looks refs up again for each request, so a ref moved by another process is seen. Other
// changes are not, which is what stamp is for.
type reader struct {
	// held is a lock that a caller can stop waiting for, made by once so that a zero Repo works.
	once sync.Once
	held chan struct{}
	git  *batch
	// cleanup ends git when the Repo is dropped without a Close.
	cleanup runtime.Cleanup
	// seen is the repository as of the last read. It outlives git.
	seen stamp
	// configs are the config files git reads, and those it would read once made.
	configs []string
	// unkept is set when no git may be kept for seen.
	unkept, checked bool
}

// batch is the running git. It must not refer to its Repo, or the cleanup would never run.
type batch struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	// errs is a file that takes the stderr of cmd. Git writes a complaint before the answer it is
	// about, so the size of the file tells whether an answer came with one. A pipe would fill up
	// and block git unless drained all along.
	errs *os.File
	// noise holds the lines git wrote as it was started. Some, as for a damaged pack index, come
	// again with every lookup.
	noise map[string]bool
}

func (r *reader) sem() chan struct{} {
	r.once.Do(func() { r.held = make(chan struct{}, 1) })
	return r.held
}

// lock reports false, and does not hold the lock, when ctx is done first.
func (r *reader) lock(ctx context.Context) bool {
	select {
	case r.sem() <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	// Both may have been ready, and asking the git with a done context would kill it.
	if ctx.Err() != nil {
		r.unlock()
		return false
	}
	return true
}

func (r *reader) unlock() { <-r.sem() }

// stamp is the state of the files of a repository whose change a running git can miss. It keeps
// packs open, so it still reads pruned objects, and it loads the config, the replace refs, the
// shallow list, the grafts and the alternates only once. It also answers "missing", with no complaint, for a repository that was moved away or cannot
// be read. The config files outside the repository are a part of it too.
type stamp struct {
	repo, configs []os.FileInfo
	// The files of objects/pack, whose change of mode leaves the directory as it was.
	packNames []string
	packs     []os.FileInfo
	// env is what of the environment says where git finds its config.
	env string
}

var stampPaths = [...]string{
	"HEAD", "objects/pack", "refs/replace", "packed-refs", "reftable/tables.list", "config",
	"config.worktree", "shallow", "info/grafts", alternates,
}

const alternates = "objects/info/alternates"

// stampOf fails when dir cannot be read as a repository. A path other than HEAD need not exist.
func stampOf(dir string, configs, env []string) (s stamp, err error) {
	head, err := os.Open(filepath.Join(dir, "HEAD"))
	if err != nil {
		return s, err
	}
	_ = head.Close()
	s = stamp{repo: make([]os.FileInfo, len(stampPaths)), configs: statAll(configs), env: configEnv(env)}
	for i, p := range stampPaths {
		s.repo[i], err = os.Stat(filepath.Join(dir, p))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return s, err
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, "objects", "pack"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return s, err
	}
	paths := make([]string, len(entries))
	for i, e := range entries {
		s.packNames = append(s.packNames, e.Name())
		paths[i] = filepath.Join(dir, "objects", "pack", e.Name())
	}
	s.packs = statAll(paths)
	return s, nil
}

// statAll gives nil for a file that cannot be looked at, as for one that is not there.
func statAll(paths []string) []os.FileInfo {
	infos := make([]os.FileInfo, len(paths))
	for i, p := range paths {
		if fi, err := os.Stat(p); err == nil {
			infos[i] = fi
		}
	}
	return infos
}

func configEnv(env []string) string {
	var kept []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			kept = append(kept, kv)
		}
	}
	return strings.Join(kept, "\x00")
}

// sameStamp compares times too, since a file made again can get the inode of the one it replaces.
func sameStamp(s, t stamp) bool {
	return s.env == t.env && sameFiles(s.repo, t.repo) && sameFiles(s.configs, t.configs) &&
		slices.Equal(s.packNames, t.packNames) && sameFiles(s.packs, t.packs)
}

func sameFiles(s, t []os.FileInfo) bool {
	if len(s) != len(t) {
		return false
	}
	for i, a := range s {
		b := t[i]
		if a == nil || b == nil {
			if a != nil || b != nil {
				return false
			}
			continue
		}
		if !os.SameFile(a, b) || !a.ModTime().Equal(b.ModTime()) || a.Size() != b.Size() || a.Mode() != b.Mode() {
			return false
		}
	}
	return true
}

// refresh gives up the git when the repository is no longer the one it has read.
// It reports whether that one is still there. The caller holds the lock of the reader.
func (r *Repo) refresh() bool {
	now, err := stampOf(r.Dir, r.reader.configs, append(os.Environ(), r.Env...))
	if err == nil && sameStamp(now, r.reader.seen) {
		return true
	}
	r.reader.close()
	r.reader.seen, r.reader.checked = now, false
	return false
}

// keepable reports whether a git may be kept for the repository as it is now. Replace refs are
// not allowed, since whether git follows them is up to config files anywhere on the machine, and a
// ref file written in place leaves no trace in the stamp. Nor are alternates, whose own packs the
// stamp does not cover. A ledger that norman made has neither. The caller holds the lock.
func (r *Repo) keepable(ctx context.Context) bool {
	b := &r.reader
	if b.checked {
		return !b.unkept
	}
	if _, err := os.Stat(filepath.Join(r.Dir, alternates)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	out, err := r.run(ctx, nil, nil, "for-each-ref", "--count=1", "refs/replace/")
	if err != nil {
		return false
	}
	configs, infos, known, err := r.settledConfigFiles(ctx)
	// Not kept as checked, so a config that is broken or changing now is looked at again.
	if err != nil {
		return false
	}
	// Stated before a git is started, so that a change made after it has loaded them is seen.
	b.configs, b.seen.configs = configs, infos
	b.checked, b.unkept = true, len(out) > 0 || !known
	return !b.unkept
}

var errConfigChanged = errors.New("the config changed while its files were listed")

// settledConfigFiles is configFiles with the state the files were in when they were listed. The
// list is made again after they are looked at, since a config that changed in between may name
// other files.
func (r *Repo) settledConfigFiles(ctx context.Context) (paths []string, infos []os.FileInfo, known bool, err error) {
	roots, known, err := r.configRoots(ctx)
	if err != nil || !known {
		return nil, nil, known, err
	}
	paths, known, err = r.includedConfigs(ctx, roots)
	if err != nil || !known {
		return nil, nil, known, err
	}
	infos = statAll(paths)
	again, known, err := r.includedConfigs(ctx, roots)
	if err != nil || !known {
		return nil, nil, known, err
	}
	if !slices.Equal(paths, again) || !sameFiles(infos, statAll(again)) {
		return nil, nil, false, errConfigChanged
	}
	return paths, infos, true, nil
}

// gitVar is the value of a variable of git var, "" when it has none. known is false for a git
// that does not have the variable, as before 2.42 for those of the config files.
func (r *Repo) gitVar(ctx context.Context, name string) (value string, known bool, err error) {
	out, err := r.run(ctx, nil, nil, "var", name)
	var ee *exec.ExitError
	switch {
	case err == nil:
		return strings.TrimSuffix(string(out), "\n"), true, nil
	case errors.As(err, &ee) && ee.ExitCode() == 1:
		return "", true, nil
	case errors.As(err, &ee) && ee.ExitCode() == 129:
		return "", false, nil
	}
	return "", false, err
}

// configFiles lists the files whose change can change the config of git. An include counts
// whatever its condition, which only a change of HEAD or of another of these files can flip.
// known is false when not all of them can be told, as with a git before 2.42, which does not name
// its own. No git is kept then.
func (r *Repo) configFiles(ctx context.Context) (paths []string, known bool, err error) {
	roots, known, err := r.configRoots(ctx)
	if err != nil || !known {
		return nil, known, err
	}
	return r.includedConfigs(ctx, roots)
}

// configRoots lists the system and the global config files. They follow from the environment and
// the build of git alone.
func (r *Repo) configRoots(ctx context.Context) (paths []string, known bool, err error) {
	env := append(os.Environ(), r.Env...)
	// Git separates the global files with a newline, so a path holding one cannot be told.
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if (name == "GIT_CONFIG_GLOBAL" || name == "HOME" || name == "XDG_CONFIG_HOME") && strings.Contains(value, "\n") {
			return nil, false, nil
		}
	}
	// These are named even when empty or not there, unlike in the list of the config. Each is
	// asked for by itself, since in the list of all variables a value can pass for one of them.
	system, known, err := r.gitVar(ctx, "GIT_CONFIG_SYSTEM")
	if err != nil || !known {
		return nil, false, err
	}
	global, known, err := r.gitVar(ctx, "GIT_CONFIG_GLOBAL")
	if err != nil || !known {
		return nil, false, err
	}
	if system != "" {
		paths = append(paths, system)
	}
	if global != "" {
		paths = append(paths, strings.Split(global, "\n")...)
	}
	return paths, true, nil
}

// includedConfigs adds to roots the files that the config names.
func (r *Repo) includedConfigs(ctx context.Context, roots []string) (paths []string, known bool, err error) {
	paths = slices.Clone(roots)
	list, err := r.run(ctx, nil, nil, "config", "--list", "--show-origin", "-z")
	if err != nil {
		return nil, false, err
	}
	var home string
	for _, kv := range append(os.Environ(), r.Env...) {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	fields := strings.Split(string(list), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		file, inFile := strings.CutPrefix(fields[i], "file:")
		if inFile {
			paths = append(paths, file)
		}
		key, target, _ := strings.Cut(fields[i+1], "\n")
		include := key == "include.path" || strings.HasPrefix(key, "includeif.") && strings.HasSuffix(key, ".path")
		if !include || target == "" {
			continue
		}
		switch rest, underHome := strings.CutPrefix(target, "~/"); {
		case underHome:
			target = filepath.Join(home, rest)
		case strings.HasPrefix(target, "~"), strings.HasPrefix(target, "%("):
			return nil, false, nil
		case filepath.IsAbs(target):
		case inFile:
			target = filepath.Join(filepath.Dir(file), target)
		default:
			return nil, false, nil
		}
		paths = append(paths, target)
	}
	slices.Sort(paths)
	// The null device changes whenever anything is written to it.
	return slices.DeleteFunc(slices.Compact(paths), func(p string) bool { return p == os.DevNull }), true, nil
}

// redirects are the variables that move what git reads to where the stamp does not look.
var redirects = []string{
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_REFERENCE_BACKEND",
	"GIT_REPLACE_REF_BASE", "GIT_SHALLOW_FILE", "GIT_GRAFT_FILE",
}

// redirected reports whether git is given one of redirects, as a pre-receive hook is for the
// objects in quarantine, or another GIT_DIR.
func (r *Repo) redirected() bool {
	for _, kv := range append(os.Environ(), r.Env...) {
		if name, _, _ := strings.Cut(kv, "="); slices.Contains(redirects, name) {
			return true
		}
	}
	for _, kv := range r.Env {
		if dir, ok := strings.CutPrefix(kv, "GIT_DIR="); ok && dir != r.Dir {
			return true
		}
	}
	return false
}

// object is what the reader answers, the zero object for a name that does not exist. data is set
// only for the contents command.
type object struct {
	sha, typ string
	data     []byte
}

// read asks the reader for name with command, "info" or "contents". ok is false when it gives no
// plain answer, as for a broken ref, a damaged object, a git that cannot start or a repository
// that is not there. The caller then runs a git of its own, whose exit status and stderr say what
// is wrong.
func (r *Repo) read(ctx context.Context, command, name string) (o object, ok bool) {
	// A request is one line, so git would read a name with a newline as two. It also drops a CR at
	// the end of the line and cuts a name at a NUL, which would answer for another name.
	if strings.ContainsAny(name, "\n\x00") || strings.HasSuffix(name, "\r") {
		return object{}, false
	}
	b := &r.reader
	if !b.lock(ctx) {
		return object{}, false
	}
	defer b.unlock()
	r.refresh()
	// Not a part of keepable, whose answer is kept while Env may change.
	if r.redirected() {
		b.close()
		return object{}, false
	}
	if !r.keepable(ctx) {
		return object{}, false
	}
	if b.git == nil {
		git, err := r.startBatch(ctx)
		// Git would fail the same way at every read.
		if errors.Is(err, errUnreadable) {
			b.checked, b.unkept = true, true
		}
		if err != nil {
			return object{}, false
		}
		b.git = git
		b.cleanup = runtime.AddCleanup(r, (*batch).close, git)
	}
	o, said, err := b.git.ask(ctx, command, name)
	// A git that has complained may remember what it could not read and answer "missing" for it
	// from then on, so it is not asked again.
	if err != nil || !b.git.isNoise(said) {
		b.close()
		return object{}, false
	}
	// A damaged pack can also be why git does not find an object.
	if o.sha == "" && len(said) > 0 {
		return object{}, false
	}
	if b.git.grown() {
		b.close()
	}
	// The repository can change while git reads it.
	if !r.refresh() {
		return object{}, false
	}
	return o, true
}

var errUnreadable = errors.New("git cannot read the repository")

// startBatch starts a git and has it load what it loads only once, such as packs, grafts and the
// commit graph, so that what it warns about them is not taken for a complaint about a read.
func (r *Repo) startBatch(ctx context.Context) (_ *batch, err error) {
	errs, err := os.CreateTemp("", "norman-git-stderr-*")
	if err != nil {
		return nil, err
	}
	// Only the open file is needed.
	_ = os.Remove(errs.Name())
	cmd := exec.Command("git", "cat-file", "--batch-command")
	cmd.Env = append(append(os.Environ(), "GIT_DIR="+r.Dir), r.Env...)
	cmd.Stderr = errs
	b := &batch{cmd: cmd, errs: errs}
	in, err := cmd.StdinPipe()
	if err != nil {
		_ = errs.Close()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = errs.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = errs.Close()
		return nil, err
	}
	b.in, b.out = in, bufio.NewReader(out)
	defer func() {
		if err == nil {
			return
		}
		if fi, serr := errs.Stat(); serr == nil && fi.Size() > 0 && ctx.Err() == nil {
			err = fmt.Errorf("%w: %w", errUnreadable, err)
		}
		b.close()
	}()
	// No object has this ID, so looking for it goes through every pack.
	_, said, err := b.ask(ctx, "info", strings.Repeat("0", 39)+"1")
	if err != nil {
		return nil, err
	}
	head, saidOfHead, err := b.ask(ctx, "info", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	// HEAD of a new repository points to no commit yet. One that git cannot read is another matter.
	if head.sha == "" && len(saidOfHead) > 0 {
		return nil, errors.New("git cannot read HEAD")
	}
	b.noise = map[string]bool{}
	for _, line := range append(said, saidOfHead...) {
		b.noise[line] = true
	}
	return b, nil
}

func (b *batch) isNoise(lines []string) bool {
	for _, line := range lines {
		if !b.noise[line] {
			return false
		}
	}
	return true
}

// grown reports whether the noise of a long-running git has made its stderr large.
func (b *batch) grown() bool {
	fi, err := b.errs.Stat()
	return err != nil || fi.Size() > 1<<20
}

// ask sends one request. said holds the lines git wrote to stderr while answering it.
func (b *batch) ask(ctx context.Context, command, name string) (o object, said []string, err error) {
	before, err := b.errs.Stat()
	if err != nil {
		return object{}, nil, err
	}
	p := b.cmd.Process
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	o, err = b.answer(command, name)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return object{}, nil, err
	}
	after, err := b.errs.Stat()
	if err != nil {
		return object{}, nil, err
	}
	if n := after.Size() - before.Size(); n > 0 {
		buf := make([]byte, n)
		// ReadAt leaves alone the offset that git writes at.
		if _, err := b.errs.ReadAt(buf, before.Size()); err != nil {
			return object{}, nil, err
		}
		said = strings.Split(strings.TrimSuffix(string(buf), "\n"), "\n")
	}
	return o, said, nil
}

func (b *batch) answer(command, name string) (object, error) {
	if _, err := io.WriteString(b.in, command+" "+name+"\n"); err != nil {
		return object{}, err
	}
	line, err := b.out.ReadString('\n')
	if err != nil {
		return object{}, err
	}
	if line == name+" missing\n" {
		return object{}, nil
	}
	f := strings.Fields(line) // <sha> <type> <size>
	if len(f) != 3 || !shaRe.MatchString(f[0]) {
		return object{}, fmt.Errorf("unexpected answer to %s %s: %s", command, name, line)
	}
	size, err := strconv.Atoi(f[2])
	if err != nil {
		return object{}, err
	}
	o := object{sha: f[0], typ: f[1]}
	if command == "contents" {
		buf := make([]byte, size+1) // a newline follows the contents
		if _, err := io.ReadFull(b.out, buf); err != nil {
			return object{}, err
		}
		if buf[size] != '\n' {
			return object{}, fmt.Errorf("contents of %s do not end where they should", name)
		}
		o.data = buf[:size:size]
	}
	return o, nil
}

func (b *batch) close() {
	_ = b.in.Close()
	_ = b.cmd.Process.Kill()
	_ = b.cmd.Wait()
	_ = b.errs.Close()
}

func (r *reader) close() {
	if r.git == nil {
		return
	}
	r.cleanup.Stop()
	r.git.close()
	r.git = nil
}

// Close ends the git process kept for reads. The Repo stays usable, and the next read starts
// another. A process that is about to exit need not call it, since git ends with its stdin.
func (r *Repo) Close() {
	r.reader.sem() <- struct{}{}
	defer r.reader.unlock()
	r.reader.close()
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
