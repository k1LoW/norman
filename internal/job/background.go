package job

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// BackgroundTask is work a claude session left running when it ended a turn: a background shell,
// a Monitor, a background subagent or a session cron. claude resumes by itself when it reports
// back, so an idle session with any of them is waiting, not stopped.
type BackgroundTask struct {
	ID          string `json:"id,omitempty"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

// Background is what the Stop hook last saw a session leave running, for one attempt.
type Background struct {
	Attempt string           `json:"attempt"`
	Tasks   []BackgroundTask `json:"tasks"`
}

// Background is where the Stop hook records a session's background work. It lives with the
// session, not in the step directory, whose files become the step's artifacts.
func (p Paths) Background(uuid string) string { //nostyle:recvtype
	return filepath.Join(p.SessionDir(uuid), "background.json")
}

// WriteBackground records what the session left running at the end of a turn of attempt.
func WriteBackground(p Paths, uuid, attempt string, tasks []BackgroundTask) error {
	b, err := json.Marshal(Background{Attempt: attempt, Tasks: tasks})
	if err != nil {
		return err
	}
	path := p.Background(uuid)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PendingBackground returns the work the session was last seen leaving running in attempt. A
// record of another attempt, or none, means nothing is known to be running.
func PendingBackground(p Paths, uuid, attempt string) []BackgroundTask {
	bg := LastBackground(p, uuid)
	if bg.Attempt != attempt {
		return nil
	}
	return bg.Tasks
}

// LastBackground returns the session's record whatever attempt it is of, and an empty one when
// there is none. It outlives the claude that ran the work, so the caller checks that claude runs.
func LastBackground(p Paths, uuid string) Background {
	b, err := os.ReadFile(p.Background(uuid))
	if err != nil {
		return Background{}
	}
	var bg Background
	if json.Unmarshal(b, &bg) != nil {
		return Background{}
	}
	return bg
}

// ClearBackground forgets the session's background work, as when claude is started again and
// whatever its previous process ran is gone.
func ClearBackground(p Paths, uuid string) {
	_ = os.Remove(p.Background(uuid)) // a missing record is the same as an empty one
}
