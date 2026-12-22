//go:build unix

package ledger

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// killGroupOnCancel starts cmd in its own process group and kills the whole group on cancel, so
// the children git starts for a remote go with it.
func killGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// executable reports whether this process may run the file at path. It asks access(2), as git and
// the hook's own `[ -x ]` do, since an execute bit for another user or group does not count.
func executable(path string) bool {
	fi, err := os.Stat(path) //nolint:gosec // only checks a hook or the norman a hook names
	if err != nil || fi.IsDir() {
		return false
	}
	const xOK = 1
	return syscall.Access(path, xOK) == nil
}

// lockFile holds an exclusive flock on path until the returned func is called, so that norman
// processes of one ledger, such as the server and a CLI command, take turns.
func lockFile(path string) (func(), error) {
	unlock, _, err := flock(path, syscall.LOCK_EX)
	return unlock, err
}

// tryLockFile is lockFile that gives up at once, with ok false, when another process holds it.
func tryLockFile(path string) (unlock func(), ok bool, err error) {
	return flock(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

func flock(path string, how int) (func(), bool, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // a lock file inside the ledger
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true, nil
}
