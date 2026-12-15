package candidate

import "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"

// ScopeChanges is the delta's changes as the publication scope rules see
// them (project.Publication.Violations). The content is shared, not copied.
func ScopeChanges(d Delta) []project.ScopeChange {
	changes := make([]project.ScopeChange, 0, len(d.Changes))
	for _, c := range d.Changes {
		change := project.ScopeChange{Path: c.Path, Deleted: c.After == nil}
		if c.Before != nil {
			change.Before, change.BeforeMode = true, c.Before.Mode
		}
		if c.After != nil {
			change.Mode, change.Data = c.After.Mode, c.After.Data
		}
		changes = append(changes, change)
	}
	return changes
}
