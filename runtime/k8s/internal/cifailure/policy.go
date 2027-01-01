// Package cifailure turns a failed required check on a pull request ai-sdlc
// published into bounded, untrusted repair evidence, and holds the
// installation policy of CI-failure repair (issue #966). It has no I/O: the
// forge read is mergegate.Client.FailedChecks, and the release manager step
// is cifailureflow. Nothing reads a check run for repair unless the
// installation enables the feature (Config.Enabled, off by default).
//
// The evidence comes only from structured GitHub API fields: the failing
// required check's name and conclusion, its check-run annotations (path,
// start line, annotation level, title and message) and its check-run
// output summary. It never includes a job log.
package cifailure

import (
	"errors"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// ConfigVersion is the install policy document version.
const ConfigVersion = "ai-sdlc.ci-failure-repair/v1"

// Bounds of the install policy. The deadline has the external review
// repair bounds; a publication gets at most one CI-failure round.
const (
	DefaultDeadlineSeconds = externalreview.DefaultDeadlineSeconds
	MinDeadlineSeconds     = externalreview.MinDeadlineSeconds
	MaxDeadlineSeconds     = externalreview.MaxDeadlineSeconds
	// MaxRounds is the CI-failure rounds one publication may get. It is not
	// configurable.
	MaxRounds      = 1
	maxConfigBytes = 1024
)

var ErrConfig = errors.New("ci failure repair policy invalid")

// Config is reviewed installation policy, never repository or issue text.
type Config struct {
	Version string `json:"version"`
	// Enabled turns the repair on. The zero value and Default are off.
	Enabled bool `json:"enabled"`
	// DeadlineSeconds bounds one round from planning to push.
	DeadlineSeconds int `json:"deadlineSeconds"`
}

// Default is the conservative policy: disabled, 45 minutes.
func Default() Config {
	return Config{Version: ConfigVersion, DeadlineSeconds: DefaultDeadlineSeconds}
}

// Valid reports whether every bound holds.
func (c Config) Valid() bool {
	return c.Version == ConfigVersion && c.DeadlineSeconds >= MinDeadlineSeconds && c.DeadlineSeconds <= MaxDeadlineSeconds
}

// ParseConfig strictly decodes a bounded install policy document.
func ParseConfig(raw []byte) (Config, error) {
	var c Config
	if len(raw) == 0 || len(raw) > maxConfigBytes || authority.DecodeStrict(raw, &c) != nil || !c.Valid() {
		return Config{}, ErrConfig
	}
	return c, nil
}
