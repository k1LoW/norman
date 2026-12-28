// Package config loads ~/.config/norman/config.yaml and resolves the ledger and state paths.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
)

type Duration time.Duration

// nodeNameRe matches ledger.ValidNodeName, which config cannot import.
var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func (d *Duration) UnmarshalYAML(unmarshal func(any) error) error {
	var s string
	if err := unmarshal(&s); err != nil {
		return err
	}
	v, err := ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return FormatDuration(time.Duration(d)), nil } //nostyle:recvtype

// ParseDuration accepts Go durations plus a "d" (day) suffix, as used in workflows ("7d", "30d").
// The number before "d" must be the whole rest of the string, so that a typo such as "30md" is
// an error instead of 30 days.
func ParseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if num, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(num, 64)
		d := n * float64(24*time.Hour)
		// float64(math.MaxInt64) is 2^63, one past the largest int64, so it is out of range too.
		if err != nil || math.IsNaN(d) || math.Abs(d) >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		return time.Duration(d), nil
	}
	return time.ParseDuration(s)
}

func FormatDuration(d time.Duration) string {
	switch {
	case d == 0:
		return "0s"
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

type Config struct {
	Ledger string `yaml:"ledger,omitempty"`
	// Node names this machine when the ledger is shared with other machines through its mirror.
	Node struct {
		Name string `yaml:"name,omitempty"`
	} `yaml:"node,omitempty"`
	Herdr struct {
		Session string `yaml:"session"`
	} `yaml:"herdr"`
	Limits struct {
		Concurrency int `yaml:"concurrency"`
		StepsPerJob int `yaml:"steps_per_job"`
		IssueDepth  int `yaml:"issue_depth"`
	} `yaml:"limits"`
	Timeouts struct {
		Agent   Duration `yaml:"agent"`
		Command Duration `yaml:"command"`
		Poll    Duration `yaml:"poll"`
		// NoResult is how long an agent may sit idle without a valid result.json before the
		// human is asked.
		NoResult Duration `yaml:"no_result"`
		// Park is how long a poll waits in external, or a question from w.ask() or a worker waits
		// for a human, before the job's panes and tab are closed. 0 or less never closes them.
		Park Duration `yaml:"park"`
	} `yaml:"timeouts"`
	Wait struct {
		IdleReturn Duration `yaml:"idle_return"`
	} `yaml:"wait"`
	Claude struct {
		// PermissionMode is passed to the workers as --permission-mode. Only modes that never
		// stop at a prompt are accepted: the other modes ask in the pane, which nobody answers.
		PermissionMode string `yaml:"permission_mode"`
	} `yaml:"claude"`
}

func Default() *Config {
	c := &Config{}
	c.Herdr.Session = "default"
	c.Limits.Concurrency = 2
	c.Limits.StepsPerJob = 100
	c.Limits.IssueDepth = 3
	c.Timeouts.Agent = Duration(60 * time.Minute)
	c.Timeouts.Command = Duration(30 * time.Minute)
	c.Timeouts.Poll = Duration(7 * 24 * time.Hour)
	c.Timeouts.NoResult = Duration(10 * time.Minute)
	c.Timeouts.Park = Duration(time.Hour)
	c.Wait.IdleReturn = Duration(10 * time.Minute)
	c.Claude.PermissionMode = "auto"
	return c
}

// Dir honors XDG_CONFIG_HOME so tests and alternative setups never touch the real ~/.config.
func Dir() (string, error) {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "norman"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".config", "norman"), nil
}

func Path() (string, error) {
	d, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "config.yaml"), nil
}

// Load reads the config file; a missing file yields the defaults.
func Load() (*Config, error) {
	c := Default()
	p, err := Path()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	// goccy/go-yaml zeroes the target for a document without nodes, such as a file of only
	// comments, which would drop the defaults.
	var keys map[string]any
	if err := yaml.Unmarshal(b, &keys); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if len(keys) == 0 {
		return c, nil
	}
	if err := yaml.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	switch c.Claude.PermissionMode {
	case "auto", "dontAsk":
	default:
		return nil, fmt.Errorf("%s: claude.permission_mode must be auto or dontAsk, got %q", p, c.Claude.PermissionMode)
	}
	if n := c.Node.Name; n != "" && (!nodeNameRe.MatchString(n) || n == "any") {
		return nil, fmt.Errorf("%s: node.name must be letters, digits, _ and -, starting with a letter or digit, and not \"any\", got %q", p, n)
	}
	return c, nil
}

// SetLedger writes the ledger path into the config file, keeping the other keys.
func SetLedger(path string) error {
	p, err := Path()
	if err != nil {
		return err
	}
	c, err := Load()
	if err != nil {
		return err
	}
	c.Ledger = path
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}

func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// StateBase honors XDG_STATE_HOME. Tests point it at a short directory because macOS limits
// Unix socket paths to 104 bytes, which t.TempDir() paths can exceed.
func StateBase() (string, error) {
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "norman"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "state", "norman"), nil
}

// DataBase honors XDG_DATA_HOME. `norman init` puts ledgers here unless told otherwise.
func DataBase() (string, error) {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "norman"), nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".local", "share", "norman"), nil
}

// LedgerHash is derived from the absolute path; the path itself is not used as a directory
// name so that the socket path stays within the macOS limit.
func LedgerHash(absLedger string) string {
	sum := sha256.Sum256([]byte(absLedger))
	return hex.EncodeToString(sum[:])[:12]
}

func StateDir(absLedger string) (string, error) {
	b, err := StateBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(b, LedgerHash(absLedger)), nil
}
