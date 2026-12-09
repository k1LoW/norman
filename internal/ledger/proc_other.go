//go:build !unix

package ledger

import "os/exec"

// killGroupOnCancel leaves cmd as it is: only git itself is killed on cancel, and WaitDelay
// stops waiting for its children's pipes.
func killGroupOnCancel(*exec.Cmd) {}
