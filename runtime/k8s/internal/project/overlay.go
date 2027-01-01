package project

import (
	"regexp"
	"sort"
	"strings"
)

// The trusted resolution stage (epic #1035 step 2) fills a candidate's
// dependency overlay from the coordinates of its accepted dependency version
// update, and from nothing else: never the candidate's POM or code. An
// OverlayArtifact is one such coordinate, as the catalog task
// maven-dependency-overlay resolves it (dependency:get -Dartifact=
// groupId:artifactId:version:packaging -Dtransitive=true).
type OverlayArtifact struct {
	GroupID    string
	ArtifactID string
	Version    string
	// Packaging is "pom" for a managed bill-of-materials import, whose
	// version is a POM, and "jar" otherwise (also for the plugin of a
	// platform version move, whose artifact is a jar).
	Packaging string
}

// Bounds of the overlay request.
const (
	// MaxOverlayArtifacts bounds one overlay's coordinates; it equals
	// MaxDependencyVersionChanges, so every accepted update fits.
	MaxOverlayArtifacts = MaxDependencyVersionChanges
)

var (
	// overlayCoordinate is a literal groupId or artifactId Maven can
	// resolve: no property reference (a base coordinate such as
	// ${project.groupId} is not resolvable without the POM, which the stage
	// never reads), and not starting with '.' or '-'.
	overlayCoordinate = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// overlayArtifactLine is one line of the artifacts parameter; the task
	// and the admission policy check the same grammar
	// (deploy/tekton-ci/ci/task-maven-dependency-overlay.yaml).
	overlayArtifactLine = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[0-9][0-9A-Za-z._+-]{0,63}:(jar|pom)$`)
)

// DependencyOverlayArtifacts returns the coordinates an overlay must resolve
// for a candidate's accepted dependency version changes, sorted and without
// duplicates: each change to a new release (To) of a literal groupId and
// artifactId. A change that removes a version (the managed version applies,
// which the base cache already resolved) needs nothing, and a change whose
// coordinates are property references cannot be resolved without the POM, so
// it is left out: its release, missing offline, fails the candidate run,
// which is the safe side. ok is false when a change is not a valid recorded
// change or there are more than MaxOverlayArtifacts.
func DependencyOverlayArtifacts(changes []DependencyVersionChange) ([]OverlayArtifact, bool) {
	if len(changes) > MaxDependencyVersionChanges {
		return nil, false
	}
	seen := map[OverlayArtifact]bool{}
	artifacts := []OverlayArtifact{}
	for _, c := range changes {
		if !ValidDependencyVersionChange(c) {
			return nil, false
		}
		if c.To == "" || !overlayCoordinate.MatchString(c.GroupID) || !overlayCoordinate.MatchString(c.ArtifactID) {
			continue
		}
		a := OverlayArtifact{GroupID: c.GroupID, ArtifactID: c.ArtifactID, Version: c.To, Packaging: "jar"}
		if c.BOM {
			a.Packaging = "pom"
		}
		if !seen[a] {
			seen[a] = true
			artifacts = append(artifacts, a)
		}
	}
	sort.Slice(artifacts, func(i, j int) bool { return artifacts[i].String() < artifacts[j].String() })
	return artifacts, len(artifacts) <= MaxOverlayArtifacts
}

// String is the artifact's line in the artifacts parameter.
func (a OverlayArtifact) String() string {
	return a.GroupID + ":" + a.ArtifactID + ":" + a.Version + ":" + a.Packaging
}

// OverlayArtifactsParam is the artifacts parameter of the overlay pipeline:
// one OverlayArtifact per line, joined by "\n" without a trailing newline,
// or "" for an invalid or empty list.
func OverlayArtifactsParam(artifacts []OverlayArtifact) string {
	if len(artifacts) == 0 || len(artifacts) > MaxOverlayArtifacts {
		return ""
	}
	lines := make([]string, len(artifacts))
	for i, a := range artifacts {
		lines[i] = a.String()
		if !validOverlayLine(lines[i]) {
			return ""
		}
	}
	return strings.Join(lines, "\n")
}

// ValidOverlayArtifactsParam reports whether s is an artifacts parameter the
// task accepts: 1 to MaxOverlayArtifacts distinct lines of the grammar,
// joined by "\n", with release versions only.
func ValidOverlayArtifactsParam(s string) bool {
	lines := strings.Split(s, "\n")
	if s == "" || len(lines) > MaxOverlayArtifacts {
		return false
	}
	seen := map[string]bool{}
	for _, line := range lines {
		if seen[line] || !validOverlayLine(line) {
			return false
		}
		seen[line] = true
	}
	return true
}

func validOverlayLine(line string) bool {
	if !overlayArtifactLine.MatchString(line) {
		return false
	}
	parts := strings.Split(line, ":")
	return ReleaseVersion(parts[2])
}
