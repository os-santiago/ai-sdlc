package flowconsole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// The bound repository (issue #1757) is the hub's: every status the source
// sets names it, a change wakes subscribers, and the snapshot carries it
// (omitted when empty, which the page shows as "no bound repository").
func TestStatusNamesTheBoundRepository(t *testing.T) {
	hub := NewHub(10, "journal")
	hub.SetBinding("owner/name", false)
	hub.SetStatus(Status{Source: "journal", Healthy: true, ObservedAt: time.Unix(1, 0).UTC(), BoundRepository: "other/ignored", Unbound: true})
	if s := hub.Status(); s.BoundRepository != "owner/name" || s.Unbound || !s.Healthy {
		t.Fatal("the source's status replaced the bound repository", s)
	}
	wake, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	hub.SetBinding("", true)
	select {
	case <-wake:
	default:
		t.Fatal("a changed bound repository did not wake subscribers")
	}
	hub.SetStatus(Status{Source: "journal", Healthy: true})
	if s := hub.Status(); s.BoundRepository != "" || !s.Unbound {
		t.Fatal("an unbound installation names a repository", s)
	}
	raw, _ := json.Marshal(hub.Status())
	if strings.Contains(string(raw), "boundRepository") || !strings.Contains(string(raw), `"unbound":true`) {
		t.Fatal("an unbound binding is not serialized as unbound", string(raw))
	}
	// An unknown binding (no repository, no explicit signal: an older chart)
	// is not unbound: the page shows nothing for it.
	hub.SetBinding("", false)
	raw, _ = json.Marshal(hub.Status())
	if strings.Contains(string(raw), "boundRepository") || strings.Contains(string(raw), "unbound") {
		t.Fatal("an unknown binding is serialized", string(raw))
	}
	hub.SetBinding("owner/name", false)
	server := httptest.NewServer((&Server{Hub: hub, Ready: func() bool { return true }}).Handler())
	defer server.Close()
	response, err := http.Get(server.URL + "/api/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var doc Snapshot
	if err := json.NewDecoder(response.Body).Decode(&doc); err != nil || doc.Status.BoundRepository != "owner/name" {
		t.Fatal("the snapshot does not name the bound repository", doc.Status, err)
	}
}

func TestValidBoundRepository(t *testing.T) {
	for _, ok := range []string{"", "owner/name", "os-santiago/ai-sdlc-eval-go", "a/b.c_d-e", "example/.github"} {
		if !ValidBoundRepository(ok) {
			t.Fatal("refused", ok)
		}
	}
	for _, bad := range []string{"owner", "owner/", "/name", "owner/name/x", "./name", "owner/..", "owner/na me", "owner/name\n"} {
		if ValidBoundRepository(bad) {
			t.Fatal("admitted", bad)
		}
	}
}

func TestValidBinding(t *testing.T) {
	if !ValidBinding("", true) || !ValidBinding("", false) || !ValidBinding("owner/name", false) {
		t.Fatal("a consistent binding is refused")
	}
	if ValidBinding("owner/name", true) || ValidBinding("owner/..", false) {
		t.Fatal("an inconsistent binding is admitted")
	}
}

// The console accepts exactly the repositories the authority policy admits
// (the chart passes the policy's repository), so a policy repository never
// stops the console from starting.
func TestValidBoundRepositoryMatchesThePolicy(t *testing.T) {
	for _, repository := range []string{"owner/name", "example/.github", ".github/x", "-owner/name", "owner/_x",
		strings.Repeat("a", 101) + "/name", "owner/.", "../name", "owner/a:b", "owner/a#b", "owner/a?b", "owner/a\\b",
		"owner/name/x", "owner", "own er/name"} {
		// Validate checks the repository first; any later refusal (autonomy
		// here) means the repository itself was admitted.
		err := authority.Policy{Version: "1", Repository: repository, Environment: "ai-sdlc-production"}.Validate()
		admitted := err == nil || !strings.Contains(err.Error(), "repository")
		if ValidBoundRepository(repository) != admitted {
			t.Fatal("the console and the policy disagree on", repository, admitted, err)
		}
	}
}

// The page names an unbound journal installation in both languages.
func TestUIShowsNoBoundRepository(t *testing.T) {
	app, err := uiFS.ReadFile("ui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	i18n, err := uiFS.ReadFile("ui/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(app), "s.source === 'journal' && s.unbound ? t('src.unbound')") {
		t.Fatal("app.js does not show an unbound journal installation")
	}
	es := strings.Index(string(i18n), "\n  es: {")
	if es < 0 || !strings.Contains(string(i18n[:es]), "'src.unbound': ' · no bound repository'") || !strings.Contains(string(i18n[es:]), "'src.unbound':") {
		t.Fatal("the unbound note is not translated in both languages")
	}
}
