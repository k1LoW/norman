package gitx

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// reader is one `git cat-file --batch-command` that stays up between reads. Starting a git process
// costs far more than the read it does, on macOS above all, and a pass of the server makes tens of
// reads. Git looks refs up again for each request, so a ref moved by another process is seen.
type reader struct {
	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	// fresh is set until the first answer of cmd has been asked for.
	fresh bool
}

// object is what the reader answers, the zero object for a name that does not exist. data is set
// only for the contents command.
type object struct {
	sha, typ string
	data     []byte
}

// read asks the reader for name with command, "info" or "contents". ok is false when it gives no
// plain answer, as for a broken ref or a git that cannot start. The caller then runs a git of its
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

// memo keeps the output of git commands whose answer cannot change.
type memo struct {
	mu   sync.Mutex
	size int
	m    map[string][]byte
}

// runAt is run for a command that depends on nothing but revs. When they are all commit IDs, and
// not refs, its output is kept. A failure is not, since a fetch can bring the missing object.
// Callers must not modify the output.
func (r *Repo) runAt(ctx context.Context, revs []string, args ...string) ([]byte, error) {
	for _, rev := range revs {
		if !shaRe.MatchString(rev) {
			return r.run(ctx, nil, nil, args...)
		}
	}
	key := strings.Join(args, "\x00")
	c := &r.memo
	c.mu.Lock()
	out, ok := c.m[key]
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
	if c.m == nil || c.size+n > maxMemo {
		c.m, c.size = map[string][]byte{}, 0
	}
	if _, ok := c.m[key]; !ok && n <= maxMemo {
		c.m[key] = out
		c.size += n
	}
	return out, nil
}
