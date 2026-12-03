package repositorytests

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
)

// Real compiler output: Maven's javac lines (with their continuation lines
// and the repeat in the goal failure), Go's and tsc's. Each location keeps
// the message on its own line, bounded; continuation lines are never read.
func TestCompilerMessagesFromJavacGoAndTsc(t *testing.T) {
	const ws = "/workspaces/repository"
	hero := ws + "/rest-heroes/src/main/java/io/quarkus/sample/heroes/hero/rest/HeroResource.java"
	long := "incompatible types: io.smallrye.mutiny.Uni<java.util.List<io.quarkus.sample.heroes.hero.Hero>> cannot be converted to java.util.List<io.quarkus.sample.heroes.hero.Hero>"
	javac := collect(ws,
		"[INFO] -------------------------------------------------------------",
		"[ERROR] COMPILATION ERROR : ",
		"[ERROR] "+hero+":[87,25] cannot find symbol",
		"  symbol:   method findRandomHero()",
		"  location: variable service of type io.quarkus.sample.heroes.hero.service.HeroService",
		"[ERROR] "+hero+":[95,33] "+long,
		"[INFO] 2 errors",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-compiler-plugin:3.13.0:compile (default-compile) on project rest-heroes: Compilation failure: Compilation failure: ",
		"[ERROR] "+hero+":[87,25] cannot find symbol",
	)
	path := "rest-heroes/src/main/java/io/quarkus/sample/heroes/hero/rest/HeroResource.java"
	want := []SourceLocation{{Path: path, Line: 87, Column: 25, Message: "cannot find symbol"}, {Path: path, Line: 95, Column: 33, Message: long[:failuresummary.MaxMessage]}}
	if !reflect.DeepEqual(javac.CompilerErrors, want) || !javac.Truncated || !ValidFailureSummary(*javac) {
		t.Fatalf("javac: %+v", javac)
	}
	golang := collect(ws,
		"# example.com/app/pkg",
		"pkg/words.go:12:9: cannot use n (variable of type int) as string value in return statement",
		ws+"/pkg/words.go:3:2: \"strings\" imported and not used",
	)
	if want := []SourceLocation{{Path: "pkg/words.go", Line: 12, Column: 9, Message: "cannot use n (variable of type int) as string value in return statement"}, {Path: "pkg/words.go", Line: 3, Column: 2, Message: `"strings" imported and not used`}}; !reflect.DeepEqual(golang.CompilerErrors, want) || golang.Truncated {
		t.Fatalf("go: %+v", golang)
	}
	tsc := collect(ws,
		"src/words.ts(4,7): error TS2322: Type 'string' is not assignable to type 'number'.",
		"src/main.tsx(1,20): error TS2307: Cannot find module '"+ws+"/src/missing' or its corresponding type declarations.",
	)
	if want := []SourceLocation{{Path: "src/words.ts", Line: 4, Column: 7, Message: "TS2322: Type 'string' is not assignable to type 'number'."}, {Path: "src/main.tsx", Line: 1, Column: 20, Message: "TS2307: Cannot find module 'src/missing' or its corresponding type declarations."}}; !reflect.DeepEqual(tsc.CompilerErrors, want) || tsc.Truncated {
		t.Fatalf("tsc: %+v", tsc)
	}
	// A location without a message keeps the location only, unmarked.
	if bare := collect(ws, "[ERROR] "+hero+":[1,1]"); len(bare.CompilerErrors) != 1 || bare.CompilerErrors[0].Message != "" || bare.Truncated {
		t.Fatalf("bare location: %+v", bare)
	}
}

// Messages outside the charset are dropped (the location stays) and marked;
// the entry count bound still holds; the summary stays within the encoded
// bound however large the messages are.
func TestCompilerMessageBounds(t *testing.T) {
	s := collect("/w",
		"[ERROR] /w/A.java:[1,1] uses a `backtick`",
		"[ERROR] /w/A.java:[2,1] café",
		"[ERROR] /w/A.java:[3,1] tab\tseparated   words",
		"[ERROR] /w/A.java:[4,1] "+strings.Repeat("a", 300),
		"[ERROR] /w/A.java:[5,1] ok",
		"[ERROR] /w/A.java:[6,1] beyond the count",
	)
	want := []string{"", "", "tab separated words", strings.Repeat("a", failuresummary.MaxMessage), "ok"}
	if len(s.CompilerErrors) != MaxCompilerErrors || !s.Truncated {
		t.Fatalf("bounds: %+v", s)
	}
	for i, l := range s.CompilerErrors {
		if l.Line != i+1 || l.Message != want[i] {
			t.Fatalf("entry %d: %+v", i, l)
		}
	}
	var lines []string
	for i := 1; i <= MaxCompilerErrors; i++ {
		lines = append(lines, "[ERROR] /w/"+strings.Repeat("p", 190)+".java:["+strings.Repeat("9", 7)+","+string(rune('0'+i))+"] "+strings.Repeat("<>", 100))
	}
	s = collect("/w", lines...)
	raw, _ := json.Marshal(s)
	if len(raw) > failuresummary.MaxEncodedBytes || !ValidFailureSummary(*s) || !s.Truncated || len(s.CompilerErrors) != MaxCompilerErrors || s.CompilerErrors[MaxCompilerErrors-1].Message != "" {
		t.Fatalf("encoded bound: %d bytes, %+v", len(raw), s)
	}
	if r := (Run{ExitCode: 1, Failure: s}); !reflect.DeepEqual(mustParse(t, r).Failure, s) {
		t.Fatal("the bounded summary must parse")
	}
}

func mustParse(t *testing.T, r Run) Run {
	t.Helper()
	parsed, err := ParseRun(r.Encode())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// A message with a credential-shaped part or a manifest secret is dropped,
// keeping its location, by the runner and by FilterFailureSummary; a secret
// that a cut at MaxMessage would hide or split is still found.
func TestCompilerMessagesWithSecretsAreDropped(t *testing.T) {
	token := "ghp_" + strings.Repeat("A1b2", 9)
	literals := SecretLiterals(map[string]string{"DB_PASSWORD": "Sup3rS3cretValue"})
	f := newFailureCollector("/w", literals)
	tail := &outputTail{failure: f}
	// pad is plain words, so only the secret can make a message sensitive.
	pad := func(n int) string { return strings.Repeat("ab ", n/3) + strings.Repeat("c", n%3) }
	straddle := pad(failuresummary.MaxMessage-6) + " Sup3rS3cretValue"
	encoded := pad(failuresummary.MaxMessage-21) + " " + strings.Repeat("Zm9vYmFy", 6)
	// Kept after the cut alone, either would pass the check.
	for _, raw := range []string{straddle, encoded} {
		if kept, _ := failuresummary.CleanMessage(raw); kept == "" || SensitiveFailureEntry(kept, literals) || !SensitiveFailureEntry(raw, literals) {
			t.Fatalf("fixture does not exercise the cut: %q", kept)
		}
	}
	for _, line := range []string{
		"[ERROR] /w/A.java:[1,1] cannot find symbol " + token,
		"[ERROR] /w/A.java:[2,1] expected Sup3rS3cretValue",
		// The literal straddles the cut: only "Sup3r" would be kept.
		"[ERROR] /w/A.java:[3,1] " + straddle,
		// A long encoded run cut below the scanner's threshold.
		"[ERROR] /w/A.java:[4,1] " + encoded,
		"[ERROR] /w/A.java:[5,1] plain",
	} {
		_, _ = tail.Write([]byte(line + "\n"))
	}
	tail.flush()
	s := f.summary()
	if len(s.CompilerErrors) != 5 || !s.Truncated || !ValidFailureSummary(*s) {
		t.Fatalf("summary %+v", s)
	}
	for i, l := range s.CompilerErrors[:4] {
		if l.Message != "" {
			t.Fatalf("secret message %d kept: %q", i, l.Message)
		}
	}
	if s.CompilerErrors[4].Message != "plain" {
		t.Fatal("plain message dropped")
	}
	filtered := FilterFailureSummary(FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{{Path: "A.java", Line: 1, Message: "expected Sup3rS3cretValue"}, {Path: "A.java", Line: 2, Message: "ok"}}}, literals)
	if want := []SourceLocation{{Path: "A.java", Line: 1}, {Path: "A.java", Line: 2, Message: "ok"}}; !reflect.DeepEqual(filtered.CompilerErrors, want) || !filtered.Truncated || !ValidFailureSummary(filtered) {
		t.Fatalf("filter: %+v", filtered)
	}
	if ValidFailureSummary(FailureSummary{FailingTests: []string{}, CompilerErrors: []SourceLocation{{Path: "A.java", Line: 1, Message: "x " + token}}}) {
		t.Fatal("a token-shaped message was valid")
	}
}
