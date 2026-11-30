package secretscan

import (
	"strings"
	"testing"
)

func TestRedactRemovesEveryVendorRuleAndGenericCredential(t *testing.T) {
	for name, secret := range map[string]string{
		"aws key id":    awsKeyID(),
		"github":        githubClassic(),
		"github fine":   githubFine(),
		"gitlab":        gitlabToken(),
		"google":        googleKey(),
		"azure":         strings.TrimPrefix(azureKey(), "AccountKey="),
		"aws secret":    awsSecret(),
		"key body":      keyBodyLine(),
		"hex":           "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"placeholder":   "gh" + "p_" + strings.Repeat("x", 36),
		"example aws":   "AK" + "IAIOSFODNN7EXAMPLE",
		"jwt-like part": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9",
	} {
		line := "[ERROR] value " + secret + " and AccountKey=" + strings.TrimPrefix(azureKey(), "AccountKey=") + " aws_secret_access_key=" + awsSecret()
		got := Redact(line)
		if strings.Contains(got, secret) || !strings.Contains(got, "[redacted") || !strings.HasPrefix(got, "[ERROR] value ") {
			t.Fatalf("%s: %q", name, got)
		}
	}
	for name, line := range map[string]string{
		"assignment":  "QUARKUS_DATASOURCE_PASSWORD=hunter2x",
		"json":        `{"api_key": "hunter2x"}`,
		"yaml":        "  client-secret: hunter2x",
		"ruby":        "token => hunter2x",
		"bearer":      "Authorization: Bearer hunter2xhunter2x",
		"basic":       "sent basic aHVudGVyMng6aHVudGVy",
		"userinfo":    "Could not transfer from https://user:hunter2x@repo.example/maven2",
		"private key": "-----BEGIN " + "RSA PRIVATE" + " KEY----- hunter2x",
		"jdbc":        "jdbc:postgresql://villain:hunter2x@localhost:5432/db",
		"adjacent gh": githubClassic() + " " + githubClassic(),
	} {
		got := Redact(line)
		if strings.Contains(got, "hunter2x") || strings.Contains(got, githubClassic()) {
			t.Fatalf("%s: %q", name, got)
		}
	}
}

func TestRedactNamesTheVendorRule(t *testing.T) {
	for line, want := range map[string]string{
		"x " + githubClassic() + " y":                       "x [redacted:github-token] y",
		"-----BEGIN " + "EC PRIVATE" + " KEY----- MII":      "[redacted:private-key]",
		"Authorization: Bearer hunter2xhunter2x":            "Authorization: [redacted]",
		`password="amber meadow silver", user=bob`:          `password=[redacted], user=bob`,
		`{"authToken": "amber meadow", "id": 1}`:            `{"authToken": [redacted], "id": 1}`,
		"password = amber meadow silver":                    "password = [redacted]",
		"password=" + "AK" + "IA" + "QWERTYUIOPASDFGH-rest": "password=[redacted]",
		"password=[redacted]":                               "password=[redacted]",
		"token=[redacted:github-token]":                     "token=[redacted:github-token]",
		"written by the author: Jane":                       "written by the author: Jane",
		"token=" + githubClassic():                          "token=[redacted:github-token]",
	} {
		if got := Redact(line); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestRedactCredentialElementsOptionsURLsAndSchemes(t *testing.T) {
	for line, want := range map[string]string{
		"<server><id>central</id><password>s3cr3t value</password></server>": "<server><id>central</id><password>[redacted]</password></server>",
		"<privateKey>abc":                              "<privateKey>[redacted]",
		"<tokenizer>standard</tokenizer>":              "<tokenizer>standard</tokenizer>",
		"get https://host:8080/a@b done":               "get https://host:8080/a@b done",
		"get https://host/p/a:b@c/x done":              "get https://host/p/a:b@c/x done",
		"--secret hunter2x":                            "--secret [redacted]",
		"-passphrase kept -p 8080 --password-file x":   "-passphrase kept -p 8080 --password-file x",
		"Gradle TokenServiceTest:shouldRefreshExpired": "Gradle TokenServiceTest:shouldRefreshExpired",
		"run --password hunter2x --user bob":           "run --password [redacted] --user bob",
		`login --token "amber meadow" --verbose`:       "login --token [redacted] --verbose",
		"get https://user:pa/ss@word@host/x done":      "get https://[redacted]@host/x done",
		"clone https://tokenvalue@github.com/x":        "clone https://[redacted]@github.com/x",
		"fetch https://registry.npmjs.org/@types/node": "fetch https://registry.npmjs.org/@types/node",
		"sent Bearer abcdefgh12345 to host":            "sent Bearer [redacted] to host",
		"header basic dXNlcjpwYXNz used":               "header basic [redacted] used",
		"short bearer abc stays":                       "short bearer abc stays",
	} {
		if got := Redact(line); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", line, got, want)
		}
	}
}

func TestRedactKeepsBuildTextAroundCredentialWords(t *testing.T) {
	for _, line := range []string{
		"[INFO] Tests run: 1000, Failures: 0, Errors: 0, Skipped: 0",
		"[ERROR]   TokenServiceTest.shouldRefresh:42 expected: <200> but was: <401>",
		"[ERROR] PasswordEncoderTest.matches:17 expected true",
		"<tokenizer>whitespace</tokenizer>",
		"[INFO] -Dsecret.enabled true",
		"[INFO] token.enabled=true tokens=3",
	} {
		if got := Redact(line); got != line {
			t.Fatalf("over-redacted %q to %q", line, got)
		}
	}
	for line, want := range map[string]string{
		"spring.datasource.password: hunter2x": "spring.datasource.password: [redacted]",
		"DB_PASSWORD=hunter2x":                 "DB_PASSWORD=[redacted]",
		"token.enabled=true password=hunter2x": "token.enabled=true password=[redacted]",
		`{"password":"hunter2x","id":1}`:       `{"password":[redacted],"id":1}`,
		"password=1234 maple river":            "password=[redacted]",
		"tokens=3, failures=0":                 "tokens=3, failures=0",
		"token=true --token hunter2x":          "token=true --token [redacted]",
		"password=1234abcd":                    "password=[redacted]",
	} {
		if got := Redact(line); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", line, got, want)
		}
	}
}

// A bare ':' after a name that ends in a credential word, or before a quoted
// value, still redacts; longer numbers are credentials; dotted and dashed
// element and option names ending in a credential word count.
func TestRedactBareColonsLongNumbersAndQualifiedNames(t *testing.T) {
	for line, want := range map[string]string{
		"password:hunter9x":                      "password:[redacted]",
		"quarkus.datasource.password:hunter9x":   "quarkus.datasource.password:[redacted]",
		"db_token:hunter9x ok":                   "db_token:[redacted]",
		`password:"amber meadow" next`:           `password:[redacted] next`,
		`dbPassword:'hunter9x'`:                  `dbPassword:[redacted]`,
		"password=12345678":                      "password=[redacted]",
		"password=123 maple river":               "password=[redacted]",
		"DB_PASSWORD=12345678":                   "DB_PASSWORD=[redacted]",
		"<db.password>hunter9x</db.password>":    "<db.password>[redacted]</db.password>",
		"<db-token>hunter9x</db-token>":          "<db-token>[redacted]</db-token>",
		"login --db-password hunter9x --verbose": "login --db-password [redacted] --verbose",
	} {
		if got := Redact(line); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", line, got, want)
		}
	}
	for _, line := range []string{
		"[ERROR]   TokenServiceTest.shouldRefresh:42 expected: <200> but was: <401>",
		"[ERROR] TokenServiceTest.shouldRefresh:L42",
		"[ERROR] AuthServiceTest.getToken:L42 expected",
		"[INFO] retries=3 password.length=12",
		"<tokenizer>whitespace</tokenizer>",
		"run --password-file x",
	} {
		if got := Redact(line); got != line {
			t.Fatalf("over-redacted %q to %q", line, got)
		}
	}
}

// Build output stays readable: coordinates, paths, class names and test
// counts are not credentials.
func TestRedactKeepsOrdinaryBuildOutput(t *testing.T) {
	for _, line := range []string{
		"[ERROR] Non-resolvable import POM: io.quarkiverse.langchain4j:quarkus-langchain4j-bom:pom:1.14.2 (absent)",
		"[ERROR] /workspaces/repository/rest-villains/src/main/java/io/quarkus/sample/superheroes/villain/VillainResource.java:[42,9] cannot find symbol",
		"[ERROR] Tests run: 96, Failures: 1, Errors: 0, Skipped: 2",
		"[INFO] BUILD FAILURE",
		"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-surefire-plugin:3.5.2:test (default-test) on project rest-villains",
		"[ERROR]   VillainResourceTests.shouldGetRandomVillain:118 expected: <200> but was: <404>",
	} {
		if got := Redact(line); got != line {
			t.Fatalf("over-redacted %q to %q", line, got)
		}
	}
}

// Redact is diagnostics only: the scan's rule set and Version are unchanged.
func TestRedactDoesNotChangeTheScanRuleSet(t *testing.T) {
	if Version != "secret-scan/v2" || len(Rules()) != 7 {
		t.Fatal("the scan rule set changed; bump Version with it")
	}
}
