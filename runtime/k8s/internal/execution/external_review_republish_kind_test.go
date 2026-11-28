package execution

import (
	"context"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

func TestOrdinaryPublicationCannotRepublish(t *testing.T) {
	_, db, r := publicationJournalFixture(t)
	ctx := context.Background()
	c := publicationClaim(t, db, r)
	for _, kind := range []string{"tree", "commit"} {
		effect, e := db.BeginPublicationEffect(ctx, c, kind, authority.Digest([]byte(kind)))
		if e != nil || db.AcknowledgePublicationEffect(ctx, effect, publicationReceipt(kind)) != nil {
			t.Fatal(kind, e)
		}
	}
	if _, e := db.BeginPublicationEffect(ctx, c, "republish", authority.Digest([]byte("republish"))); e == nil {
		t.Fatal("an ordinary publication fast-forwarded a branch")
	}
}
