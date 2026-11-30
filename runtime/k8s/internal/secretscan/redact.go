package secretscan

import (
	"regexp"
	"strings"
)

// Redacted replaces every value Redact removes; a vendor rule's value
// becomes redactedAs(rule), for example "[redacted:github-token]".
const Redacted = "[redacted]"

func redactedAs(rule string) string { return "[redacted:" + rule + "]" }

// Generic shapes Redact removes besides the vendor rules. Diagnostics favour
// over-redaction: a lost identifier costs an operator a rerun, a leaked
// credential costs a rotation.
var (
	// A value assigned to a name that says it is a credential, such as
	// QUARKUS_DATASOURCE_PASSWORD=x, "token": "x y" or password => x. A
	// quoted value goes up to its closing quote (or the end of a cut line);
	// an unquoted one goes to the end of the line, since where a value with
	// spaces ends cannot be known.
	redactAssignment = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:passw(?:or)?d|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|authorization|auth[_-]?token)[A-Za-z0-9_.-]*["']?\s*(?::=|=>|[:=])\s*)("[^"]*(?:"|$)|'[^']*(?:'|$)|\S.*$)`)
	// placeholder is a value Redact already wrote, kept as it is so a second
	// pass changes nothing.
	placeholder = regexp.MustCompile(`^\[redacted(?::[a-z0-9-]+)?\]$`)
	// HTTP authorization schemes followed by their credential.
	redactScheme = regexp.MustCompile(`(?i)\b(bearer|basic|token)(\s+)[A-Za-z0-9._~+/=-]{8,}`)
	// Credentials in a URL's user information.
	redactUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^\s/@:]*:[^\s/@]*@`)
	// Long runs that look like encoded key material or random tokens: base64
	// or base64url with upper case, lower case and digits, or long hex.
	redactEncoded = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
)

// Redact removes credential-shaped values from one line of untrusted text,
// for operator diagnostics. It applies every vendor rule of Scan without its
// placeholder filters, a private key header (the whole line goes), assigned
// credentials, authorization schemes, URL user information and long encoded
// runs.
//
// Scan does not use Redact, so it does not change the rule set's Version.
func Redact(line string) string {
	if keyHeader.MatchString(line) {
		return redactedAs(RulePrivateKey)
	}
	for _, r := range rules {
		line = redactRule(r, line)
	}
	line = redactUserinfo.ReplaceAllString(line, "${1}"+Redacted+"@")
	line = redactScheme.ReplaceAllString(line, "${1}${2}"+Redacted)
	line = redactAssignment.ReplaceAllStringFunc(line, func(m string) string {
		parts := redactAssignment.FindStringSubmatch(m)
		if placeholder.MatchString(parts[2]) {
			return m
		}
		return parts[1] + Redacted
	})
	return redactEncoded.ReplaceAllStringFunc(line, func(m string) string {
		if encodedSecret(m) {
			return Redacted
		}
		return m
	})
}

// redactRule replaces each value of the rule (its first submatch). Like
// rule.matches it resumes at the end of each value, so a value right after
// another is found too.
func redactRule(r rule, line string) string {
	var out strings.Builder
	pos := 0
	for pos < len(line) {
		m := r.pattern.FindStringSubmatchIndex(line[pos:])
		if m == nil {
			break
		}
		out.WriteString(line[pos : pos+m[2]])
		out.WriteString(redactedAs(r.id))
		pos += m[3]
	}
	out.WriteString(line[pos:])
	return out.String()
}

// encodedSecret reports whether a long run looks like key material or a
// random token rather than a path, a package or an identifier: it must mix
// upper case, lower case and digits, or be hexadecimal with digits and
// letters. Paths and Maven coordinates break on '.' or ':' and rarely mix all
// three classes in 32 characters.
func encodedSecret(run string) bool {
	if keyMaterial(run) {
		return true
	}
	hex := strings.Trim(run, "0123456789abcdefABCDEF") == ""
	return hex && strings.ContainsAny(run, "0123456789") && strings.ContainsAny(run, "abcdefABCDEF")
}
