package intake

import (
	"regexp"
	"strings"
)

// findingLine is the check's reported-finding line grammar
// (tools/vuln_disposition.py FINDING, matched in full): a quoted line naming
// a module, a CVE or GHSA advisory, a severity, a Maven package with an
// optional installed version, and the fixed version. A shared corpus
// (tools/fixtures/vulnerability-intake/dependency-disposition/finding-lines.json)
// keeps the two equal.
var findingLine = regexp.MustCompile(`^(?:> [A-Za-z0-9_.][A-Za-z0-9_./-]{0,199}: (?:CVE-[0-9]{4}-[0-9]{4,7}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}) ` +
	`(?:critical|high|medium|low|unknown), package [A-Za-z0-9_][A-Za-z0-9_.-]{0,99}:` +
	`[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}(?:@[0-9][0-9A-Za-z._+-]{0,63})?, ` +
	`fixed in [0-9][0-9A-Za-z._+-]{0,63}\.)$`)

// markerPrefix opens the check's advisory marker line (vuln_disposition
// MARKER_PREFIX), which is never a reported finding.
const markerPrefix = "<!-- ai-sdlc-dependency-check: "

// reportsFinding is the gate's shape pre-filter (issue #1732 stage 3 part
// 2b): whether body has at least one visible reported-finding line, read as
// the check's parse_findings reads lines (CR and spaces trimmed, lines inside
// an HTML comment and the marker line skipped). It only narrows: a body it
// passes may still be refused by the check, which stays the single parser,
// and a marker-only body never applies.
func reportsFinding(body string) bool {
	hidden := false
	for _, raw := range strings.Split(body, "\n") {
		line := strings.Trim(strings.TrimRight(raw, "\r"), " ")
		opened := hidden
		if i := strings.LastIndex(line, "<!--"); i >= 0 {
			hidden = !strings.Contains(line[i+len("<!--"):], "-->")
		} else if hidden && strings.Contains(line, "-->") {
			hidden = false
		}
		if strings.HasPrefix(line, markerPrefix) {
			continue
		}
		if !opened && findingLine.MatchString(line) {
			return true
		}
	}
	return false
}
