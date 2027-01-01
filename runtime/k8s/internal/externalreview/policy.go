// Package externalreview turns unresolved review threads that a third-party
// reviewer (a bot such as CodeRabbit, or a person) left on a pull request
// ai-sdlc published into bounded, untrusted repair feedback, and decides the
// budget, lineage, file scope and replies of that repair. It has no I/O except
// the forge writer in forge.go, which nothing calls unless the installation
// enables the feature (Config.Enabled, off by default).
package externalreview

import (
	"errors"
	"regexp"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// ConfigVersion is the install policy document version.
const ConfigVersion = "ai-sdlc.external-review/v1"

// Bounds of the install policy.
const (
	DefaultMaxThreads      = 5
	MaxThreadsLimit        = 10
	DefaultMaxRounds       = 1
	MaxRoundsLimit         = 3
	DefaultDeadlineSeconds = 45 * 60
	MinDeadlineSeconds     = 5 * 60
	MaxDeadlineSeconds     = 2 * 60 * 60
	maxActors              = 8
	maxConfigBytes         = 4096
)

var ErrConfig = errors.New("external review policy invalid")

// login is GitHub's login shape, with the "[bot]" suffix of app accounts.
var login = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?$`)

// Config is reviewed installation policy, never repository or issue text.
type Config struct {
	Version string `json:"version"`
	// Enabled turns the repair on. The zero value and Default are off.
	Enabled bool `json:"enabled"`
	// Actors are the reviewer logins whose threads may become feedback. A
	// thread by anyone else is never fed to the generator, answered or
	// resolved. Empty admits nobody.
	Actors []string `json:"actors"`
	// MaxThreads bounds the threads one round considers (1 to 10). A pull
	// request with more unresolved threads is not repaired automatically.
	MaxThreads int `json:"maxThreads"`
	// MaxRounds bounds the repair rounds per publication (1 to 3).
	MaxRounds int `json:"maxRounds"`
	// DeadlineSeconds bounds one round from derivation to reply.
	DeadlineSeconds int `json:"deadlineSeconds"`
	// ResolveNotApplicable lets a listed reviewer's thread answered as not
	// applicable be resolved after its bounded reply, only when its code is
	// Resolvable (outdated). A thread by anyone not in Actors is never
	// answered or resolved. Off (conservative): every not-applicable thread
	// is left for a person to resolve.
	ResolveNotApplicable bool `json:"resolveNotApplicable"`
}

// Default is the conservative policy: disabled, five threads, one round,
// 45 minutes, not-applicable threads left unresolved, no actors.
func Default() Config {
	return Config{Version: ConfigVersion, Actors: []string{}, MaxThreads: DefaultMaxThreads, MaxRounds: DefaultMaxRounds, DeadlineSeconds: DefaultDeadlineSeconds}
}

// Valid reports whether every bound holds.
func (c Config) Valid() bool {
	if c.Version != ConfigVersion || c.Actors == nil || len(c.Actors) > maxActors || c.MaxThreads < 1 || c.MaxThreads > MaxThreadsLimit ||
		c.MaxRounds < 1 || c.MaxRounds > MaxRoundsLimit || c.DeadlineSeconds < MinDeadlineSeconds || c.DeadlineSeconds > MaxDeadlineSeconds {
		return false
	}
	seen := map[string]bool{}
	for _, a := range c.Actors {
		if !login.MatchString(a) || seen[a] {
			return false
		}
		seen[a] = true
	}
	return !c.Enabled || len(c.Actors) > 0
}

// ParseConfig strictly decodes a bounded install policy document.
func ParseConfig(raw []byte) (Config, error) {
	var c Config
	if len(raw) == 0 || len(raw) > maxConfigBytes || authority.DecodeStrict(raw, &c) != nil || !c.Valid() {
		return Config{}, ErrConfig
	}
	return c, nil
}

func (c Config) actor(name string) bool {
	for _, a := range c.Actors {
		if a == name {
			return true
		}
	}
	return false
}
