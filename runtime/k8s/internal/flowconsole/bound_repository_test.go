package flowconsole

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The bound repository (issue #1757) is the hub's: every status the source
// sets names it, a change wakes subscribers, and the snapshot carries it
// (omitted when empty, which the page shows as "no bound repository").
func TestStatusNamesTheBoundRepository(t *testing.T) {
	hub := NewHub(10, "journal")
	hub.SetBoundRepository("owner/name")
	hub.SetStatus(Status{Source: "journal", Healthy: true, ObservedAt: time.Unix(1, 0).UTC(), BoundRepository: "other/ignored"})
	if s := hub.Status(); s.BoundRepository != "owner/name" || !s.Healthy {
		t.Fatal("the source's status replaced the bound repository", s)
	}
	wake, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	hub.SetBoundRepository("")
	select {
	case <-wake:
	default:
		t.Fatal("a changed bound repository did not wake subscribers")
	}
	hub.SetStatus(Status{Source: "journal", Healthy: true})
	if s := hub.Status(); s.BoundRepository != "" {
		t.Fatal("an unbound installation names a repository", s)
	}
	raw, _ := json.Marshal(hub.Status())
	if strings.Contains(string(raw), "boundRepository") {
		t.Fatal("an empty bound repository is serialized", string(raw))
	}
	hub.SetBoundRepository("owner/name")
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
	for _, ok := range []string{"", "owner/name", "os-santiago/ai-sdlc-eval-go", "a/b.c_d-e"} {
		if !ValidBoundRepository(ok) {
			t.Fatal("refused", ok)
		}
	}
	for _, bad := range []string{"owner", "owner/", "/name", "owner/name/x", "-owner/name", "owner/na me", "owner/name\n", strings.Repeat("a", 101) + "/name"} {
		if ValidBoundRepository(bad) {
			t.Fatal("admitted", bad)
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
	if !strings.Contains(string(app), "s.source === 'journal' && !s.boundRepository ? t('src.unbound')") {
		t.Fatal("app.js does not show an unbound journal installation")
	}
	es := strings.Index(string(i18n), "\n  es: {")
	if es < 0 || !strings.Contains(string(i18n[:es]), "'src.unbound': ' · no bound repository'") || !strings.Contains(string(i18n[es:]), "'src.unbound':") {
		t.Fatal("the unbound note is not translated in both languages")
	}
}
