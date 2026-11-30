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

// notApplicable holds the template of every code ai-sdlc answers. Two codes
// have none, so they are never answered:
//   - CodeAuthor: a thread by someone the policy does not list (a maintainer,
//     another person or bot) is not ours to answer or resolve; it stays for
//     the people on the pull request.
//   - CodeOverLimit: the thread is from a listed reviewer and only waits for
//     a later round; a permanent reply would keep it from ever being
//     addressed.
var notApplicable = map[string]string{
	CodeOutdated:       "the thread is outdated by later changes.",
	CodeOutsideScope:   "the file is outside what this installation may change.",
	CodeHarness:        "the file is part of the test harness, which an automatic repair may not change.",
	CodeUnreadable:     "the comment has no readable text after filtering.",
	CodeNotReproduced:  "independent review did not confirm that the repair addressed this finding; a person should decide.",
	CodeOutsideRequest: "the finding is outside the issue's acceptance criteria; a person should decide.",
}

// resolvable holds the not-applicable codes resolveNotApplicable may resolve
// after a sent reply. Each code is in or out for a stated reason:
//   - CodeOutdated, in: the forge itself reports that the commented lines
//     changed after the comment, the thread is by a listed reviewer, and
//     resolving an outdated thread is what such a reviewer does itself.
//   - CodeOutsideScope, CodeHarness, out: the finding may be valid; only a
//     person may change those files, so the thread stays open for one.
//   - CodeUnreadable, out: nobody read the comment; hiding it could hide a
//     valid finding.
//   - CodeNotReproduced, CodeOutsideRequest, out: the reply asks a person to
//     decide.
//   - CodeAuthor, CodeOverLimit, out: never answered at all (notApplicable).
var resolvable = map[string]bool{CodeOutdated: true}

// Answered reports whether ai-sdlc posts a not-applicable reply for code.
func Answered(code string) bool {
	_, ok := notApplicable[code]
	return ok
}

// Resolvable reports whether a not-applicable thread with code may be
// resolved when the policy enables resolveNotApplicable.
func Resolvable(code string) bool { return resolvable[code] && Answered(code) }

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
// addressed thread always; a not-applicable one only when the policy allows
// and its code is Resolvable.
func ShouldResolve(c Config, addressed bool, code string) bool {
	return addressed || (c.ResolveNotApplicable && Resolvable(code))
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
