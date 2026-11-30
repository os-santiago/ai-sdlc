package secretscan

import (
	"regexp"
	"strings"
)

// Redacted replaces every value Redact removes; a vendor rule's value
// becomes redactedAs(rule), for example "[redacted:github-token]".
const Redacted = "[redacted]"

func redactedAs(rule string) string { return "[redacted:" + rule + "]" }

// assignedName is a credential word in an assigned name, and assignedValue
// the value: quoted up to its closing quote (or the end of a cut line), or
// unquoted to the end of the line.
const (
	assignedName  = `(?:passw(?:or)?d|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|credential|authorization|auth[_-]?token)`
	assignedValue = `("[^"]*(?:"|$)|'[^']*(?:'|$)|\S.*$)`
)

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
	// A ':' after an unquoted name needs whitespace after it (password: x),
	// so test locations such as TokenServiceTest.shouldRefresh:42 do not
	// match; after a quoted name ("password":"x", compact JSON) it needs
	// none, and neither do '=', ':=' and '=>'.
	redactAssignment = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*` + assignedName + `[A-Za-z0-9_.-]*(?:["']\s*(?::=|=>|[:=])|\s*(?::=|=>|=|:\s))\s*)` + assignedValue)
	// A bare ':' (password:x, quarkus.datasource.password:x) counts when the
	// credential word ends the name, at its start or after '.', '_' or '-'
	// (the leading boundary character is part of the match), or when the
	// value is quoted (dbPassword:"x"). TokenServiceTest.shouldRefresh:42
	// matches neither.
	redactBareColon   = regexp.MustCompile(`(?i)((?:^|[^A-Za-z0-9_.-])(?:[A-Za-z0-9_.-]*[._-])?` + assignedName + `:\s*)` + assignedValue)
	redactQuotedColon = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*` + assignedName + `[A-Za-z0-9_.-]*:\s*)("[^"]*(?:"|$)|'[^']*(?:'|$))`)
	// plainValue is a boolean or a short number (three digits at most), which
	// a flag such as token.enabled=true or tokens=3 assigns; a longer number
	// (password=12345678) can be a credential and is redacted.
	plainValue = regexp.MustCompile(`(?i)^["']?(true|false|yes|no|on|off|null|[0-9]{1,3})["']?$`)
	// placeholder is a value Redact already wrote, kept as it is so a second
	// pass changes nothing.
	placeholder = regexp.MustCompile(`^\[redacted(?::[a-z0-9-]+)?\]$`)
	// HTTP authorization schemes followed by their credential.
	redactScheme = regexp.MustCompile(`(?i)\b(bearer|basic|token)(\s+)[A-Za-z0-9._~+/=-]{8,}`)
	// An XML element named as a credential, exactly or as the last '.' or
	// '-' part of its name, such as Maven's <password>x</password> or
	// <db.password>: the text up to the next tag (or the end of a cut line).
	// <tokenizer> and other names that only contain a word do not match.
	redactElement = regexp.MustCompile(`(?i)(<(?:[A-Za-z0-9_]+[.-])*(?:password|passwd|passphrase|token|secret|apiKey|api-key|accessKey|privateKey|credential|credentials)>)[^<]*`)
	// A command-line option named --password, --token or --secret (two
	// dashes), also as the last '.' or '-' part of its name (--db-password),
	// and its value, such as --token "x y" (--password=x is an
	// assignment). Short forms such as -p are ambiguous (Maven's -P, a port)
	// and are left to the other rules.
	redactOption = regexp.MustCompile(`(?i)(\s|^)(--(?:[A-Za-z0-9]+[.-])*(?:password|token|secret)\s+)("[^"]*(?:"|$)|'[^']*(?:'|$)|\S+)`)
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
	for _, rule := range []*regexp.Regexp{redactAssignment, redactBareColon, redactQuotedColon} {
		line = redactAssignments(line, rule)
	}
	return redactEncoded.ReplaceAllStringFunc(line, func(m string) string {
		if encodedSecret(m) {
			return Redacted
		}
		return m
	})
}

// redactAssignments redacts each assigned credential value. The whole value
// decides: it is kept only when it is a placeholder, a boolean or a number
// (token.enabled=true), or when its first word is one and what follows starts
// another field (token.enabled=true password=x, tokens=3, failures=0), in
// which case the rest of the line is scanned again, so a credential later on
// the line still goes. password=1234 maple river goes whole.
func redactAssignments(line string, rule *regexp.Regexp) string {
	var out strings.Builder
	for line != "" {
		m := rule.FindStringSubmatchIndex(line)
		if m == nil {
			break
		}
		value := line[m[4]:m[5]]
		keep := len(value)
		if value[0] != '"' && value[0] != '\'' {
			if i := strings.IndexAny(value, " \t,;"); i >= 0 {
				keep = i
				if !nextField.MatchString(value[i:]) {
					keep = -1
				}
			}
		}
		if keep >= 0 && (placeholder.MatchString(value[:keep]) || plainValue.MatchString(value[:keep])) {
			out.WriteString(line[:m[4]+keep])
			line = line[m[4]+keep:]
			continue
		}
		out.WriteString(line[:m[4]] + Redacted)
		line = line[m[5]:]
	}
	out.WriteString(line)
	return out.String()
}

// nextField is what follows a kept first word when it starts another field:
// a separator, or a word that is itself an assignment or an option.
var nextField = regexp.MustCompile(`^(?:\s*[,;]|\s+(?:-|[A-Za-z0-9_."'-]+\s*(?:=|:\s)))`)

// redactURL redacts a URL's user information. It is everything before the
// last '@', when that part is user information
// rather than a path: it has no '/', or it has a ':' before its first '/'
// that is not a port (user:pa/ss@host). So a password holding '/' or '@'
// goes whole, a user-only token (https://token@host) goes too, and a path
// with an '@' after the host (https://host/@scope/pkg, https://host:8080/a@b,
// https://host/p/a:b@c) is kept.
func redactURL(m string) string {
	parts := redactUserinfo.FindStringSubmatch(m)
	rest := parts[2]
	at := strings.LastIndexByte(rest, '@')
	if at < 0 {
		return m
	}
	user := rest[:at]
	if slash := strings.IndexByte(user, '/'); slash >= 0 {
		colon := strings.IndexByte(user[:slash], ':')
		if colon < 0 || port.MatchString(user[colon+1:slash]) {
			return m
		}
	}
	return parts[1] + Redacted + rest[at:]
}

var port = regexp.MustCompile(`^[0-9]+$`)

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
