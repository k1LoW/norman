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
	"strconv"
	"strings"
	"sync"
)

// reader is one `git cat-file --batch-command` that stays up between reads. Starting a git process
// costs far more than the read it does, on macOS above all, and a pass of the server makes tens of
// reads. Git looks refs up again for each request, so a ref moved by another process is seen. Other
// changes are not, which is what stamp is for.
type reader struct {
	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	// fresh is set until the first answer of cmd has been asked for.
	fresh bool
	// seen is the repository as of the last read. It outlives cmd.
	seen stamp
}

// stamp is the state of the files of a repository whose change a running git can miss. It keeps
// packs open, so it still reads pruned objects, and it loads the config and the replace refs only
// once. It also answers "missing", with no complaint, for a repository that was moved away or cannot
// be read.
type stamp [6]os.FileInfo

var stampPaths = [...]string{"HEAD", "objects/pack", "refs/replace", "packed-refs", "reftable/tables.list", "config"}

// stampOf fails when dir cannot be read as a repository. A path other than HEAD need not exist.
func stampOf(dir string) (s stamp, err error) {
	head, err := os.Open(filepath.Join(dir, "HEAD"))
	if err != nil {
		return s, err
	}
	_ = head.Close()
	for i, p := range stampPaths {
		s[i], err = os.Stat(filepath.Join(dir, p))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return s, err
		}
	}
	return s, nil
}

// sameStamp compares times too, since a file made again can get the inode of the one it replaces.
func sameStamp(s, t stamp) bool {
	for i, a := range s {
		b := t[i]
		if a == nil || b == nil {
			if a != nil || b != nil {
				return false
			}
			continue
		}
		if !os.SameFile(a, b) || !a.ModTime().Equal(b.ModTime()) || a.Size() != b.Size() {
			return false
		}
	}
	return true
}

// refresh gives up the git and the memo when the repository is no longer the one they have read.
// It reports whether that one is still there. The caller holds the lock of the reader.
func (r *Repo) refresh() bool {
	now, err := stampOf(r.Dir)
	if err == nil && sameStamp(now, r.reader.seen) {
		return true
	}
	r.reader.close()
	r.reader.seen = now
	r.memo.clear()
	return false
}

// object is what the reader answers, the zero object for a name that does not exist. data is set
// only for the contents command.
type object struct {
	sha, typ string
	data     []byte
}

// read asks the reader for name with command, "info" or "contents". ok is false when it gives no
// plain answer, as for a broken ref, a git that cannot start or a repository that is not there. The caller then runs a git of its
// own, whose exit status and stderr say what is wrong.
func (r *Repo) read(ctx context.Context, command, name string) (o object, ok bool) {
	// A request is one line, so git would read a name with a newline as two. It also drops a CR at
	// the end of the line and cuts a name at a NUL, which would answer for another name.
	if ctx.Err() != nil || strings.ContainsAny(name, "\n\x00") || strings.HasSuffix(name, "\r") {
		return object{}, false
	}
	b := &r.reader
	b.mu.Lock()
	defer b.mu.Unlock()
	r.refresh()
	if b.cmd == nil {
		if err := b.start(r); err != nil {
			return object{}, false
		}
	}
	p := b.cmd.Process
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	var err error
	if b.fresh {
		err = b.skipStartup()
	}
	if err == nil {
		o, err = b.ask(command, name)
	}
	if !stop() || err != nil {
		b.close()
		return object{}, false
	}
	// The repository can change while git reads it.
	if !r.refresh() {
		return object{}, false
	}
	return o, true
}

func (r *reader) start(repo *Repo) error {
	cmd := exec.Command("git", "cat-file", "--batch-command")
	cmd.Env = append(append(os.Environ(), "GIT_DIR="+repo.Dir), repo.Env...)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	// In one stream with the answers, a complaint about a name comes ahead of its answer, so that
	// ask does not take a broken ref, which git also answers with "missing", for a missing one.
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	r.cmd, r.in, r.out, r.fresh = cmd, in, bufio.NewReader(out), true
	return nil
}

// skipStartup discards what git says as it starts, such as a warning about a deprecated config key,
// which ask would take for part of its first answer. It asks for a ref that does not exist and
// drops every line up to that answer.
func (r *reader) skipStartup() error {
	const name = "refs/norman/startup"
	if _, err := io.WriteString(r.in, "info "+name+"\n"); err != nil {
		return err
	}
	for {
		line, err := r.out.ReadString('\n')
		if err != nil {
			return err
		}
		if line == name+" missing\n" {
			r.fresh = false
			return nil
		}
	}
}

func (r *reader) ask(command, name string) (object, error) {
	if _, err := io.WriteString(r.in, command+" "+name+"\n"); err != nil {
		return object{}, err
	}
	line, err := r.out.ReadString('\n')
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
		if _, err := io.ReadFull(r.out, buf); err != nil {
			return object{}, err
		}
		o.data = buf[:size:size]
	}
	return o, nil
}

func (r *reader) close() {
	if r.cmd == nil {
		return
	}
	_ = r.in.Close()
	_ = r.cmd.Process.Kill()
	_ = r.cmd.Wait()
	r.cmd = nil
}

// Close ends the git process kept for reads. The Repo stays usable, and the next read starts
// another. A process that is about to exit need not call it, since git ends with its stdin.
func (r *Repo) Close() {
	r.reader.mu.Lock()
	defer r.reader.mu.Unlock()
	r.reader.close()
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// maxMemo bounds the bytes kept in a memo. Every new head of a job adds its whole log.
const maxMemo = 16 << 20

// memo keeps the output of git commands whose answer stays the same as long as the repository
// does. refresh clears it.
type memo struct {
	mu   sync.Mutex
	size int
	// gen counts the clears, so that an output made before one is not kept after it.
	gen int
	m   map[string][]byte
}

func (m *memo) clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m, m.size = nil, 0
	m.gen++
}

// runAt is run for a command that depends on nothing but revs. When they are all commit IDs, and
// not refs, its output is kept. A failure is not, since a fetch can bring the missing object.
// Callers must not modify the output.
func (r *Repo) runAt(ctx context.Context, revs []string, args ...string) ([]byte, error) {
	for _, rev := range revs {
		// Asking for the object also refreshes the memo, and catches one pruned as a loose file,
		// which leaves no trace in the stamp.
		if !shaRe.MatchString(rev) {
			return r.run(ctx, nil, nil, args...)
		}
		if o, ok := r.read(ctx, "info", rev); !ok || o.sha == "" {
			return r.run(ctx, nil, nil, args...)
		}
	}
	key := strings.Join(args, "\x00")
	c := &r.memo
	c.mu.Lock()
	out, ok := c.m[key]
	gen := c.gen
	c.mu.Unlock()
	if ok {
		return out, nil
	}
	out, err := r.run(ctx, nil, nil, args...)
	if err != nil {
		return out, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(key) + len(out)
	if c.gen != gen || n > maxMemo {
		return out, nil
	}
	if c.m == nil || c.size+n > maxMemo {
		c.m, c.size = map[string][]byte{}, 0
	}
	if _, ok := c.m[key]; !ok {
		c.m[key] = out
		c.size += n
	}
	return out, nil
}
