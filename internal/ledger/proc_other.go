//go:build !unix

package ledger

import (
	"os"
	"os/exec"
)

// killGroupOnCancel leaves cmd as it is: only git itself is killed on cancel, and WaitDelay
// stops waiting for its children's pipes.
func killGroupOnCancel(*exec.Cmd) {}

// executable reports whether the file at path has an execute bit, the closest check available
// without access(2).
func executable(path string) bool {
	fi, err := os.Stat(path) //nolint:gosec // only checks a hook or the norman a hook names
	return err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0
}

// lockFile takes no lock where flock is not available; the claim changes of one process still
// take turns on claimMu.
func lockFile(string) (func(), error) { return func() {}, nil }

func tryLockFile(string) (func(), bool, error) { return func() {}, true, nil }
