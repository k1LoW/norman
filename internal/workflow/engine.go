// Package workflow bundles TypeScript workflows from the ledger and replays them on a JavaScript
// engine against the job history.
package workflow

import (
	"context"
	_ "embed"
	"encoding/json"
	"time"
)

//go:embed sdk.js
var sdkSource string

// SDKFile is the script name the SDK runs under; the call-site lookup skips its frames.
const SDKFile = "norman-sdk.js"

// BundleFile is the module name the bundled workflow runs under; call sites refer to it.
const BundleFile = "workflow.js"

// Env is what the workflow sees as w.* plus the deterministic clock and random seed.
type Env struct {
	Subject    string
	SubjectRaw string
	Repo       string
	Params     map[string]any
	Request    string
	Ledger     string
	Clock      func() time.Time
	Seed       [2]uint64
}

// Call is one SDK call reaching the host.
type Call struct {
	Kind string
	Args json.RawMessage
	Site string
	// Until evaluates a poll's until callback, or for an any the until of the branch the probe
	// names; nil for other kinds.
	Until func(outputs json.RawMessage) (bool, error)
}

// Host answers SDK calls. Returning stop=true makes the engine abandon the run by canceling its
// context; the engine never reports a stop to JavaScript as an exception, so a try/catch in the
// workflow cannot swallow it.
type Host interface {
	Call(c Call) (result json.RawMessage, stop bool)
	Fail(reason string)
}

// Engine runs a bundled workflow. It is an interface so that ekuma can be swapped for another
// engine.
type Engine interface { //nostyle:ifacenames
	// Run returns completed=true when the default export returned, completed=false with a nil
	// error when the host stopped the run, and an error for an uncaught exception.
	Run(ctx context.Context, b *Bundle, env Env, host Host) (completed bool, err error)
}
