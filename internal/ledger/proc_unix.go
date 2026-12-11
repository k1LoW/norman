//go:build unix

package ledger

import (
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
