package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowconsole"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

func loadFixture(t *testing.T, path string) []flowevent.Event {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	events, err := flowconsole.LoadFixture(file)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return events
}

// served starts the console in fixture mode (a hub fed by a running
// flowconsole.Fixture, read at start) behind a real HTTP listener and
// returns its answer at path.
func served(t *testing.T, events []flowevent.Event, start time.Time, path string) []byte {
	t.Helper()
	hub := flowconsole.NewHub(50000, "fixture")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		flowconsole.Fixture{Hub: hub, Events: events}.Run(ctx, start)
		close(done)
	}()
	deadline := time.After(10 * time.Second)
	for len(hub.Events()) < len(events) || hub.Status().ObservedAt.IsZero() {
		select {
		case <-deadline:
			t.Fatal("fixture not published")
		case <-time.After(time.Millisecond):
		}
	}
	server := httptest.NewServer((&flowconsole.Server{Hub: hub, Ready: func() bool { return true }, StaleWait: 10 * time.Minute}).Handler())
	defer server.Close()
	response, err := http.Get(server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %v", path, response.StatusCode, err)
	}
	cancel()
	<-done
	return bytes.TrimSpace(body)
}

func documents(t *testing.T, events []flowevent.Event, at time.Time) Documents {
	t.Helper()
	var out bytes.Buffer
	if err := writeDocuments(&out, events, at, 10*time.Minute, false, ""); err != nil {
		t.Fatal(err)
	}
	var docs Documents
	decoder := json.NewDecoder(&out)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&docs); err != nil {
		t.Fatal(err)
	}
	return docs
}

// Every committed fixture's documents are byte for byte what the running
// console serves at /api/factory and /api/work, read at the newest event.
func TestFixtureDocumentsAreWhatTheConsoleServes(t *testing.T) {
	paths, err := filepath.Glob("../fixtures/*.jsonl")
	if err != nil || len(paths) < 8 {
		t.Fatalf("fixtures: %v %v", paths, err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			events := loadFixture(t, path)
			newest := events[len(events)-1].Time
			docs := documents(t, events, time.Time{})
			if got, want := []byte(docs.Factory), served(t, events, newest, "/api/factory"); !bytes.Equal(got, want) {
				t.Fatalf("factory differs from /api/factory:\n%s\n%s", got, want)
			}
			if got, want := []byte(docs.Work), served(t, events, newest, "/api/work"); !bytes.Equal(got, want) {
				t.Fatalf("work differs from /api/work:\n%s\n%s", got, want)
			}
			var factory flowconsole.FactoryDocument
			if err := json.Unmarshal(docs.Factory, &factory); err != nil {
				t.Fatal(err)
			}
			if factory.Version != flowconsole.FactoryVersion || !factory.Window.Now.Equal(newest) || factory.Yield.Flows == 0 || len(factory.Flows) != factory.Yield.Flows {
				t.Fatalf("factory window %+v yield %+v flows %d", factory.Window, factory.Yield, len(factory.Flows))
			}
		})
	}
}

// An explicit read time later than every event is the document's now; the
// same input always gives the same bytes.
func TestFixtureDocumentsReadAtTheGivenTime(t *testing.T) {
	events := loadFixture(t, "../fixtures/reopened-issue.jsonl")
	at := events[len(events)-1].Time.Add(48 * time.Hour)
	docs := documents(t, events, at)
	var factory flowconsole.FactoryDocument
	if err := json.Unmarshal(docs.Factory, &factory); err != nil {
		t.Fatal(err)
	}
	if !factory.Window.Now.Equal(at) {
		t.Fatalf("now %v, want %v", factory.Window.Now, at)
	}
	again := documents(t, events, at)
	if !bytes.Equal(docs.Factory, again.Factory) || !bytes.Equal(docs.Work, again.Work) {
		t.Fatal("documents are not deterministic")
	}
	if earlier := documents(t, events, time.Time{}); bytes.Equal(earlier.Factory, docs.Factory) {
		t.Fatal("the read time changed nothing")
	}
}

// No events still answer both documents, read at the Unix epoch.
func TestFixtureDocumentsOfNoEvents(t *testing.T) {
	docs := documents(t, nil, time.Time{})
	var factory flowconsole.FactoryDocument
	if err := json.Unmarshal(docs.Factory, &factory); err != nil {
		t.Fatal(err)
	}
	if factory.Yield.Flows != 0 || !factory.Window.Now.Equal(time.Unix(0, 0)) || len(docs.Work) == 0 {
		t.Fatalf("empty documents %s %s", docs.Factory, docs.Work)
	}
}

// The console's options reach the documents as they reach /api/factory:
// the outer loop and the production address.
func TestFixtureDocumentsCarryTheConsoleOptions(t *testing.T) {
	events := loadFixture(t, "../fixtures/delivery-outer-loop.jsonl")
	var out bytes.Buffer
	if err := writeDocuments(&out, events, time.Time{}, 10*time.Minute, true, "https://app.example.test/"); err != nil {
		t.Fatal(err)
	}
	var docs Documents
	if err := json.Unmarshal(out.Bytes(), &docs); err != nil {
		t.Fatal(err)
	}
	var factory flowconsole.FactoryDocument
	if err := json.Unmarshal(docs.Factory, &factory); err != nil {
		t.Fatal(err)
	}
	if !factory.OuterLoop || factory.ProductionURL != "https://app.example.test/" {
		t.Fatalf("outer loop %v, production URL %q", factory.OuterLoop, factory.ProductionURL)
	}
}
