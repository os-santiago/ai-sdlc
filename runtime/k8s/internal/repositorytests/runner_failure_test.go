package repositorytests

import (
	"regexp"
	"strings"
	"testing"
)

// The runner failure codes are short fixed tokens, unique per container, and
// accepted only verbatim and only for their own container (issue 958).
func TestRunnerFailureCodesAreBoundedAndExact(t *testing.T) {
	token := regexp.MustCompile(`^[a-z][a-z-]{1,31}$`)
	for _, container := range []string{TestsContainer, InstallRunnerContainer} {
		codes := RunnerFailureCodes(container)
		if len(codes) == 0 {
			t.Fatal("no codes", container)
		}
		seen := map[string]bool{}
		for _, code := range codes {
			if !token.MatchString(code) || seen[code] {
				t.Fatal("code", container, code)
			}
			seen[code] = true
			if RunnerFailureCode(container, code) != code {
				t.Fatal("code refused", container, code)
			}
			for _, forged := range []string{code + "\n", " " + code, code + " ", strings.ToUpper(code), code + "\x00", code + strings.Repeat("x", 4096)} {
				if RunnerFailureCode(container, forged) != "" {
					t.Fatalf("forged %q accepted", forged)
				}
			}
		}
	}
	if RunnerFailureCode(TestsContainer, RunnerFailureInstallCopy) != "" || RunnerFailureCode(InstallRunnerContainer, RunnerFailureRunError) != "" {
		t.Fatal("another container's code accepted")
	}
	if RunnerFailureCode("transfer", RunnerFailureRunError) != "" || RunnerFailureCodes("transfer") != nil {
		t.Fatal("codes for a container without the runner")
	}
	// The returned list is a copy.
	RunnerFailureCodes(TestsContainer)[0] = "changed"
	if RunnerFailureCodes(TestsContainer)[0] == "changed" {
		t.Fatal("codes list shared")
	}
}
