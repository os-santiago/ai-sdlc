package secretscan

import (
	"regexp"
	"strings"
)

// Redacted replaces every value Redact removes; a vendor rule's value
// becomes redactedAs(rule), for example "[redacted:github-token]".
const Redacted = "[redacted]"

func redactedAs(rule string) string { return "[redacted:" + rule + "]" }

// credentialName matches the part of a name that says its value is a
// credential.
const credentialName = `(?:passw(?:or)?d|passphrase|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential)`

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
	// An XML element whose name says it holds a credential, such as Maven's
	// <password>x</password>: the text up to the next tag (or the end of a
	// cut line).
	redactElement = regexp.MustCompile(`(?i)(<[A-Za-z0-9_.:-]*` + credentialName + `[A-Za-z0-9_.:-]*>)[^<]*`)
	// A command-line option whose name says it takes a credential, such as
	// --password x or --token "x y" (--password=x is an assignment).
	redactOption = regexp.MustCompile(`(?i)(\s|^)(--?[A-Za-z0-9_.-]*` + credentialName + `[A-Za-z0-9_.-]*\s+)("[^"]*(?:"|$)|'[^']*(?:'|$)|\S+)`)
	// A URL: its user information is redacted by redactURL.
	redactUserinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)(\S*)`)
	// Long runs that look like encoded key material or random tokens: base64
	// or base64url with upper case, lower case and digits, or long hex.
	redactEncoded = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
)

// Redact removes credential-shaped values from one line of untrusted text,
// for operator diagnostics. It applies every vendor rule of Scan without its
// placeholder filters, a private key header (the whole line goes), assigned
// credentials, credential XML elements and command-line options,
// authorization schemes, URL user information and long encoded runs.
//
// Scan does not use Redact, so it does not change the rule set's Version.
func Redact(line string) string {
	if keyHeader.MatchString(line) {
		return redactedAs(RulePrivateKey)
	}
	for _, r := range rules {
		line = redactRule(r, line)
	}
	line = redactUserinfo.ReplaceAllStringFunc(line, redactURL)
	line = redactElement.ReplaceAllString(line, "${1}"+Redacted)
	line = redactOption.ReplaceAllStringFunc(line, func(m string) string {
		parts := redactOption.FindStringSubmatch(m)
		if placeholder.MatchString(parts[3]) {
			return m
		}
		return parts[1] + parts[2] + Redacted
	})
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

// redactURL redacts a URL's user information: everything before the last
// '@' of the token, so a password holding '/' or '@' goes whole, and a
// user-only token (https://token@host) goes too. A part before that '@'
// with a '/' and no ':' is a path (https://host/@scope/pkg) and is kept.
func redactURL(m string) string {
	parts := redactUserinfo.FindStringSubmatch(m)
	at := strings.LastIndexByte(parts[2], '@')
	if at < 0 {
		return m
	}
	if user := parts[2][:at]; strings.Contains(user, "/") && !strings.Contains(user, ":") {
		return m
	}
	return parts[1] + Redacted + parts[2][at:]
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
