package execution

import (
	"context"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// QueuedPublicationTestFixture is a signed publication request, queued and
// not yet claimed, over a verified and reviewed candidate whose delta applies
// to Source. Exported only into the external test binary, so a controller
// test can run publicationflow against its disposable PostgreSQL fixture.
type QueuedPublicationTestFixture struct {
	Admin, DB                                                  *store.DB
	Policy                                                     authority.Policy
	Intake                                                     intake.Config
	Profile, ReviewProfile, ReviewConfiguration, PublicationID string
	Source                                                     workspacebundle.Bundle
}

func NewQueuedPublicationTestFixture(t *testing.T) QueuedPublicationTestFixture {
	t.Helper()
	source := workspacebundle.Bundle{Version: workspacebundle.Version, Files: []workspacebundle.File{
		{Path: "README.md", Mode: 0644, Data: []byte("fixture source\n")},
		{Path: verification.LocaleSource, Mode: 0644, Data: []byte("old source\n")},
		{Path: verification.LocaleExistingTest, Mode: 0644, Data: []byte("existing test\n")},
	}}
	f, db, r := publicationJournalFixture(t, func(f *fixture) {
		source.SourceSHA = f.command.SourceSHA
		f.sourceOverride = &source
		f.candidateChanges = map[string]string{verification.LocaleSource: "new source\n", verification.LocaleNewTest: "new test\n"}
	})
	// The candidate and verification projections the release manager reads
	// are part of the installed publication grants.
	passwords := map[string]string{}
	for role := range f.Material.Identities {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForCapabilities(context.Background(), passwords, "verification", true, true); e != nil {
		t.Fatal(e)
	}
	// The same review policy digests newPublishedMergeFixture hands out.
	return QueuedPublicationTestFixture{f.Admin, db, f.Material.Policy, f.Config, f.command.ProfileSHA256, strings.Repeat("b", 64), strings.Repeat("c", 64), r.ID, source}
}
