package externalreview

import "regexp"

// Replies are fixed templates: no review text, path or model output is ever
// echoed back to the forge.
const replyPrefix = "ai-sdlc: "

// AddressedReply is posted on a thread the pushed repair addressed. commit is
// the fast-forward commit on the pull request branch.
func AddressedReply(commit string) (string, bool) {
	if !sha1Hex.MatchString(commit) {
		return "", false
	}
	return replyPrefix + "addressed in " + commit + " after fresh verification and independent review.", true
}

var notApplicable = map[string]string{
	CodeOutdated:       "the thread is outdated by later changes.",
	CodeAuthor:         "the reviewer is not on this installation's reviewer list.",
	CodeOutsideScope:   "the file is outside what this installation may change.",
	CodeHarness:        "the file is part of the test harness, which an automatic repair may not change.",
	CodeUnreadable:     "the comment has no readable text after filtering.",
	CodeOverLimit:      "the pull request has more threads than one automatic repair round considers.",
	CodeNotReproduced:  "the repaired candidate did not change the commented code; a person should decide.",
	CodeOutsideRequest: "the finding is outside the issue's acceptance criteria; a person should decide.",
}

// NotApplicableReply is the bounded reply for a thread judged not
// applicable, by code.
func NotApplicableReply(code string) (string, bool) {
	reason, ok := notApplicable[code]
	if !ok {
		return "", false
	}
	return replyPrefix + "not applied automatically: " + reason, true
}

// ShouldResolve reports whether a replied thread may be resolved: an
// addressed thread always; a not-applicable one only when the policy allows.
func ShouldResolve(c Config, addressed bool) bool {
	return addressed || c.ResolveNotApplicable
}

var replyShape = regexp.MustCompile(`^ai-sdlc: (addressed in [a-f0-9]{40} after fresh verification and independent review\.|not applied automatically: [a-z ,.;'-]{1,120})$`)

// ValidReply reports whether body is one of the templates. The forge writer
// refuses anything else.
func ValidReply(body string) bool {
	if !replyShape.MatchString(body) {
		return false
	}
	if sub := replyShape.FindStringSubmatch(body)[1]; len(sub) > 0 && sub[0] == 'n' {
		for _, reason := range notApplicable {
			if body == replyPrefix+"not applied automatically: "+reason {
				return true
			}
		}
		return false
	}
	return true
}
