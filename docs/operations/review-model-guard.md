# Independent reviewer model delivery

`modelbroker.ReviewDispatcher` connects the separate review model journal to the
bounded provider and original-Pod mailbox capabilities. It is an inactive
component: no installed role gains journal access, no controller invokes it,
and it does not mark a review passed or publish a PR.

A trusted controller must supply `ReviewAuthority`, rechecking the original
signed verification, current issue/policy, immutable candidate and behavior
proof, configuration, profile and claim. Each request is bound to the review
profile, original Pod/start acknowledgement and next sequence. Claim expiry,
mailbox expiry and provider timeouts bound delivery. The generation ledger is
never reused.

Each call requires a fresh committed journal entry. Provider invocation occurs
once. The broker inspects the exact provider bytes before recording completion
and before handing them to SCC. It accepts one complete assistant choice:

- Up to four `read_file`, `list_dir`, `search_text` or `code_query` calls, with
  explicit bounded arguments and relative workspace paths. Shell, writes, Git
  mutations, absolute/parent paths, ambiguous arguments and regex search fail.
- An explicit terminal `VERDICT: approve` or `VERDICT: request_changes`, only
  after an inspection response. Implicit, duplicate or truncated verdicts fail.

The model is offered only these four tools: on installations with
`review.narrowModelTools`, the verifier's review gateway removes every other SCC
tool definition before the upstream call (see
[Review tool allowlist](model-gateway-adapters.md#review-tool-allowlist)). The
journal's request hash still covers the exact request the broker sent to the
gateway, with SCC's full tool list; the narrowed upstream payload is not
recorded. This policy is unchanged and still rejects a call to any other tool.

## Final turn: no tool calls

The signed reviewer profile's `maxSteps` (at most 8) bounds the conversation.
On the last permitted turn (`sequence == maxSteps`, from turn 2), the broker
sends the provider the request with `tool_choice: "none"`, followed by one
fixed user message, `ReviewFinalTurnNote`: "This is your last turn: give the
final verdict now in the required format." The tool definitions stay, because
the history holds tool calls and results, and the Messages API (the
`anthropic` adapter) refuses tool blocks without tool definitions; that adapter
maps `"none"` to `{"type": "none"}`. A request without tools carries no
`tool_choice`. Earlier turns are sent unchanged. The broker decides this from
the envelope sequence it has already bound and the signed profile, never from
the model or the worker.

- **Binding.** The request is bound (envelope digest, attempt, Pod, model and
  token limits) before the change, and the changed request is checked again
  against the same limits. The journal's request hash and input bytes record
  the payload actually sent; the mailbox reply keeps the worker's own request
  digest, so SCC still matches the reply to its request. The journal does not
  keep the worker's digest of the final turn (no schema change): it is the
  reply envelope's `requestSHA256`, and on every earlier turn the two are
  equal.
- **Read-only.** Only `tool_choice` changes, and the review gateway's tool
  allowlist still narrows the definitions. The response policy refuses any
  tool call on the last turn outright, on top of the usual four-tool check:
  the review ended at its step budget without a verdict, and stops as
  `model-review-budget-exhausted` with reason `review-budget-exhausted` (see
  [Step budget](#step-budget-forced-verdict)).
- **Verdict.** The answer is parsed by the same policy; it must still be one
  complete choice ending in exactly one verdict line.

The OpenAI-compatible adapter passes `tool_choice` to the upstream unchanged.
The llama.cpp server honours `"none"`: it builds no tool-call grammar or
parser, so a tool call written anyway stays plain text and fails the verdict
check (`model-response-policy`).

## Format re-ask (opt-in)

A reviewer answer can be refused only for its format: one complete,
well-formed assistant choice that finished with text the verdict parser
refuses (no `VERDICT` line, a second `verdict:` mention, a fence or a line
starting with `<`, but also empty or oversized text, a carriage return or a
NUL byte), or a well-formed read-only tool proposal on the last turn. (A
read tool call with refused arguments has its own re-ask, which shares this
one: see [read tool arguments](#read-tool-arguments).) On the quarkus evaluation fork on 2026-11-30, three independent
reviews of one issue whose verification had passed stopped this way
(`model-response-policy`); the model service's answer shapes showed a fenced
answer, an answer with two `verdict:` mentions and a 72-character answer
without a verdict on a non-final turn.

With `verdictReask: true` in the signed reviewer profile (installer option
`--review-verdict-reask`, configuration field `reviewVerdictReask`; off by
default), the broker re-asks such a turn once:

- **Deterministic and fixed.** The re-sent request is the request already
  sent for that turn (including a last turn's `tool_choice: "none"` and final
  note) plus one fixed user message, `ReviewReaskNote`:
  "Your previous answer was refused because it did not follow the answer format, and it was discarded. Answer this turn again. If you still need to read files and this is not your last turn, request read-only tools and write no verdict. Otherwise write the final answer as plain text: no code fences, no line that starts with "<", and the word "verdict" followed by a colon only once, in the last line, which is exactly VERDICT: approve or VERDICT: request_changes."
  It carries no source, model or repository content, and the refused answer
  is not included.
- **Narrow.** Only the format class above qualifies. Wrong model, truncation,
  unknown fields, unsafe or malformed tools, and a verdict on the first turn
  stop the review as before.
- **Once per review.** Neither a second re-ask in the same turn nor one in a
  later turn of the same review: the broker checks the recorded observations,
  and `store.ReserveReviewReask` refuses again when any recorded observation
  holds a re-ask, or when one is already reserved on the started call (only
  call reservations and re-asks add to `reserved_input_bytes`, so a review
  without a re-ask has exactly the sum of its calls' input bytes reserved; a
  re-ask in flight or replayed breaks that balance).
- **Within the existing budget.** The re-ask answers the same worker turn, so
  it adds no journaled model call: `reserved_calls` still counts worker turns,
  and the provider receives at most one HTTP request more than
  `reserved_calls` per review. The call row's `input_bytes` keeps the first
  request's size. Each provider request, the re-ask included, is counted once
  in the `reviewer` model-call metrics. Its request bytes are added to the review's
  `reserved_input_bytes` (1 MiB bound) in a committed reservation before the
  re-send, and it runs inside the same claim, expiry and profile deadline,
  after a fresh authority check. A lost reservation or provider failure stops
  the review as `model-reask-reservation` or `model-reask-provider`; a refused
  authority check, as `model-reask-authorization`.
- **Never toward approval.** A re-asked `approve` is accepted only when the
  refused answer was unambiguously an approval: its last non-empty line
  outside fence lines reads `verdict: approve` (or `approved`), in any letter
  case and with Markdown emphasis or quoting around it (so a trailing
  retraction refuses); the text has exactly one verdict line, with no
  non-ASCII letter on it; and nothing in its prose leans the other way
  (`request` and `changes` with any separator or none, `changes requested`,
  `changes are required`, `change is required`, `changes needed` or
  `changes are needed`, `reject`,
  `deny`/`denied`, `block`, `not approve` and its contractions such as
  `don't approve` or `can’t approve`, `must fix`, `must be fixed`, `needs to
  be fixed`, `needs work` or `needs more`/`some work` (also `needs working`; the phrase ends at
  any non-letter, so `needs workflow` does not match but `_needs work_` does), `do not merge`,
  `don't merge`), read with invisible format
  characters and combining marks dropped and known look-alike letters
  (Cyrillic, Greek such as `ε` and `ο`, Latin small capitals and modifier
  letters such as `ᴿ`) folded to ASCII, so `I rеject`
  with a Cyrillic `е` refuses. A tool proposal never
  qualifies, whatever text accompanies it, and any strikethrough (`~~`) in
  the text refuses, because it can span lines. After any other refused
  answer the only accepted re-asked *verdict* is `request_changes`; a
  re-asked `approve` stops the review as `model-response-policy` (reason
  `response-policy-reask-approval`, see
  [response-policy stops](#response-policy-stops)). Before the
  last turn the re-ask may instead request read-only tools (as the fixed note
  allows), which the usual tool policy checks; on the last turn it must be a
  verdict.
- **What counts as a verdict line.** A line mentions a verdict when it
  contains `verdict` with up to three of its letters replaced by non-ASCII
  letters (a homoglyph such as Cyrillic `е`), or with any number replaced
  by known look-alikes and at most one by another non-ASCII letter (so
  `ѵеrԁісt`, five Cyrillic look-alikes, is a verdict); full-width letters
  read as ASCII, and invisible format characters or combining marks are
  ignored. Prose in another script (CJK, Cyrillic such as `вердикт`) on
  other lines does not refuse. Outside a fenced code block
  every such line is a verdict line, except a bare heading or label whose
  text, `#`, `*`, `_`, `>`, backticks and spaces aside, is just `verdict`
  (`## Verdict`, `**Verdict**`) and that introduces the verdict: the next
  line that is neither blank nor a fence line is itself a verdict line.
  `## Verdict` directly above `**VERDICT: approve**` approves; `## Verdict`,
  then `Needs work.`, then the approval does not, and neither does `My
  verdict follows.` above it. Inside a fenced block a verdict statement
  counts wherever the word appears in the line (letters may follow it, as
  in `verdicts`): the word, then a colon, `=`, a spaced `-`, a dash, an
  arrow (`→`), a spaced `(` or `is`, and a value, as in `VERDICT =
  approve`, `Overall verdict: needs work`, `Verdict - needs work`,
  `Verdict → needs work`, `Verdict (needs work)`, `My verdict is: needs
  work` or `{"verdict": "needs_work"}`. A colon always
  counts, even at the end of the line or as `::`, as before. Only
  code-shaped forms are excluded: the operators `:=`, `==`, `=>`, `->`,
  `-=` and `--`, a joined `-` (`verdict-free`) or `(` (a call such as
  `verdict(x)`), a comparison after `is` (`verdict is None`, `if verdict
  is x:`), and after anything but a colon a missing value, a call or
  parenthesis (`verdict = check(x)`, `Verdict verdict = Verdict.of(x);`)
  or a single token closed by `;`. The non-ASCII rule reads the verdict
  line before lower-casing,
  which maps some letters to ASCII (`İ` to `i`, the Kelvin sign to `k`), so
  `VERDİCT: approve` refuses; it does not apply to other lines.
- **Quoted code is not an opinion.** The negative wording scan, and only
  that scan, skips the body of a properly fenced code block: an opening line
  with no indentation and three or more backticks, an info string without
  backticks, and a closing line with at most three spaces of indentation, at
  least as many backticks and nothing else. Everything else stays strict:
  the fence lines themselves; an unclosed block (everything after its
  opener is scanned); an indented opener, including a fence inside a list
  item, where CommonMark would end the block with the item, so the simplest
  safe reading is to treat it as prose; tab-indented or quoted (`>`)
  fences; inline code; when any fenced body mentions a verdict, every
  block, so a fenced verdict never hides negative code in another block;
  and, when a line outside the fenced bodies starts with `<` or holds an
  HTML comment opener (`<!--`), every block, since an HTML block or comment
  changes which lines a renderer pairs as fences.
  The verdict-line, strikethrough and last-line rules still read the whole
  text. Why: Quarkus reviews quote code such as `@Blocking`,
  `BlockingQueue`, `reject()` or `"access denied"`, which matched the scan
  and made the re-ask of a fenced but approving answer (the commonest format
  refusal, since a fenced verdict is refused) end in `request_changes`
  whatever the code said. Measured on the quarkus-super-heroes fork at
  issue #888, whole files as the worst case: the code alone of 6 of its 120
  Java files (3 of 67 main sources) matched the scan, through
  `@NonBlocking`, `BlockingQueue`, `LinkedBlockingQueue` and
  `shouldRejectNonNumericPageQueryParam`; fenced, none do. No recorded
  reviewer answers from the fork were available, so the share of real
  re-asks affected was not measured. The cost is that a reviewer who writes
  its objection inside a fence and then approves can have the re-ask
  approve; its own last line was an approval, which is the reading the
  re-ask preserves.
- **Bound evidence.** The refused answer never reaches the worker. The journal
  keeps the call's original token and request digest (column grants forbid
  rewriting a request identity) and records the re-asked response's digest.
  The observation adds `reask: {requestSHA256, firstResponseSHA256}`, the
  digests of the re-sent request and of the refused answer; observations
  without a re-ask keep their exact encoding. `MatchObservations` requires both
  digests to be well formed when present. SCC receives, digests and reports
  the re-asked answer as usual, so the summary binding and the review proof
  are unchanged.

A re-asked answer that is still refused stops the review as
`model-response-policy`, as before. Enabling the option on an existing
installation changes the review configuration digest, so reviews queued under
the previous configuration stop; enable it while no review is in flight.

## Step budget: forced verdict

The same `maxSteps` is SCC's `--max-steps`, which counts read tool calls, not
model turns. A reviewer that asks for up to four reads per turn spends 8 steps
in two or three turns, long before the eighth model turn. SCC then ends the
review with exit 22 (budget exhausted) and no verdict in two ways, and the
review stopped as `model-worker-exit-22`, shown as `uncertain` (quarkus issue
23 in the epic #938 demo: verification passed on the first attempt, and the
candidate was never judged):

- a turn that requests more reads than remain: SCC refuses the whole batch
  before running any of it;
- a turn after exactly `maxSteps` reads: SCC sends one verdict request
  without tools and accepts only a plain verdict (no code fence, one verdict
  marker); it never re-prompts.

The broker counts the reads it has handed to the worker (the tool counts in
the recorded observations; the worker never receives more than `maxSteps`)
and now handles both:

- **SCC's verdict turn is a last turn.** After exactly `maxSteps` reads, the
  next request is treated like the profile's last turn for the response
  policy: a tool proposal there is refused, and a verdict with a code fence,
  which SCC would refuse, is a format refusal. The request itself is sent
  unchanged (SCC already removed the tools). With the format re-ask enabled,
  either is re-asked once, as above.
- **Forced verdict turn.** A well-formed read request that the remaining
  budget cannot hold never reaches the worker. With `verdictReask: true`, and
  when no earlier turn of the review used its re-ask and the reviewer has
  read at least once, the broker sends exactly one forced verdict request:
  the request already sent for that turn with `tool_choice: "none"` (tool
  definitions kept, as on the last turn) and one fixed user message,
  `ReviewForcedVerdictNote`:
  "Your read budget is spent: the reads you just requested cannot run, and no tools remain. Return your verdict now from what you have read. If that is not enough to approve, request changes. Write the final answer as plain text: no code fences, no line that starts with "<", and the word "verdict" followed by a colon only once, in the last line, which is exactly VERDICT: approve or VERDICT: request_changes."
  It carries no source, model or repository content. The answer must be a
  verdict the response policy accepts. Unlike a format re-ask it may
  approve: the discarded answer was a read request that held no verdict, so
  there is no refused opinion for the forced turn to overturn, and the note
  asks for `request_changes` when the reads were not enough. The worker
  receives only the forced verdict, as the answer to its own request, and
  ends normally (exit 10).
- **Bounds.** The forced verdict is the re-ask mechanism with another note,
  so it shares every re-ask bound: one extra provider request per review
  (format re-ask or forced verdict, never both), no extra journaled call,
  its bytes reserved by `store.ReserveReviewReask` within the review's 1 MiB
  input budget before it is sent, a fresh authority check, and the same
  claim, expiry and profile deadline. Its steps stop as
  `model-reask-authorization`, `model-reask-reservation` or
  `model-reask-provider`, like a re-ask's. The observation binds it the same
  way (`reask: {requestSHA256, firstResponseSHA256}`, the latter being the
  discarded read request).
- **Distinct stop.** A review that still ends without a verdict stops as
  `model-review-budget-exhausted`, and its run records the reason
  `review-budget-exhausted` (migration 0057) instead of `uncertain`: a read
  request beyond the budget without the opt-in, after the review's one extra
  request, on the first turn, or whose forced verdict the input budget cannot
  hold; a forced turn without a valid verdict; and a last turn (either kind)
  that ends without a verdict, re-asked or not. Like `uncertain` it is a safe
  stop without a verdict, never a refusal of the work and never review
  feedback. A broker running against a schema without 0057 has the reason
  refused and stops the review as `uncertain`, as before.

The reviewer prompt states the budget the same way (`reviewBudgetGuidance`,
like the generator's step notice): `maxSteps` read steps and model turns in
total, a turn that asks for more reads than remain is not run, read the
changed files listed under "Verified candidate file paths" and their tests
first (there is no diff; the review data lists their changed lines and
changed test methods, and a compressed read of a changed file shows its
changed hunks first, see
[changed regions first](independent-review-controller.md#changed-regions-first)),
never request more reads than remain, and keep a turn for the verdict; from read step `maxSteps - LowSteps(maxSteps) + 1` (step
6 of 8) it reads nothing new unless the verdict depends on it.

The reviewer step cap stays at 8. Raising it to 12 would need more than the
parser bound: the journal's `review_model_calls.sequence` check (1 to 8, a
schema change), the summary and observation bounds in `reviewresult` and the
broker, and a new signed reviewer profile in the installer (`maxSteps=8`),
which changes the review configuration digest of every installation. More
steps also mean more and larger requests against the same 1 MiB input budget.
The failure was the step budget's meaning, not its size: the prompt promised
8 turns of up to 4 reads while SCC counted 8 reads. With the corrected
guidance and the forced verdict, a review that reads 8 files still ends with
a verdict; raise the cap only if reviews then still end
`review-budget-exhausted` on candidates that need more reading.

A request beyond `maxSteps` binds but is refused before any journal read,
reservation or provider call, as `model-request-turn-budget` rather than
`model-request-binding` (see
[review request stops](executor-failure-diagnostics.md#review-request-stops)).
Battery 31 (issue 227) spent all 8 turns on one read each, and its ninth
request was refused.

Independent observations retain only tool counts and final-message SHA-256 plus
verdict. The journal binds the exact request/response hashes and handoff. A final
verdict ends the conversation; a rejected answer cannot be followed by another
model request seeking approval (the opt-in format re-ask above is the broker's
own, fixed, once per review, and cannot turn a request for changes into an
approval). Every failed/uncertain delivery stops its parent,
including a lost successful handoff commit. No call is replayed or refunded.

`MatchReviewSummary` compares SCC's advisory summary with these trusted
observations: iterations, inspection count, exact final-message hash and verdict.
The function does not establish current authorization or semantic correctness.
A future controller must also validate unchanged candidate source, original
resource UIDs, confirmed cleanup and current behavior evidence before creating a
review proof and signed publication command.

## Model provider stops

A review call that fails at the model provider ends the review without a
verdict, as before, but no longer as a bare `uncertain` (issue #1650). The
broker stops the review with the model call stop it followed, the same fixed
set a generation's model-failure exit records
([model-failure exit](executor-failure-diagnostics.md#model-failure-exit-27)),
prefixed `model-`: `model-provider-rate-limited` (the provider still answered
HTTP 429 once the gateway's retry window or the call's budget was spent),
`model-provider` (any other provider failure, or a gateway deadline),
`model-provider-request-too-large` and `model-deadline` (migration 0093).
The migration admits `model-deadline` for the whole fixed set, but the
broker does not produce it today: a review provider call that runs out of
time is named `model-provider`. A
failed format re-ask or forced verdict call is named the same way. The
verifier's log line keeps its stage (`independent review stopped safely:
model-provider-rate-limited`, or `reask-provider` for a re-ask).

Each is a safe stop, never a refusal of the work and never review feedback:

- the [flow console](flow-console.md) shows the review verdict as
  `stopped-safely` with that diagnostic, the factory reads `review-stopped`
  with that cause, and the delivery funnel classes it
  `review-provider-stopped`, not `review-rejected`;
- the evaluation battery reads the reason as the stop's reason
  (`review/model-provider-rate-limited`), so a rate-limit stop is labelled
  an environment stop, as a generation's is;
- the [stop comment](admission-feedback.md#stop-feedback) of the lane is
  `review-stopped`, with a cause line naming the model provider.

A broker running against a schema without migration 0093 has the reason
refused and stops the review as `uncertain`, as before. Before it fails, a
review call gets the gateway's
[transient retry](model-gateway-adapters.md#transient-upstream-failures),
including the one last-chance retry every gateway call gets when a long
provider stall leaves less than 30 s of the call.

## Response-policy stops

A reviewer answer the response policy refuses ends the review without a
verdict, as before, but no longer as a bare `uncertain` (issue #1856). The
broker stops the review with `response-policy-` and the rule that refused
the answer, from a fixed set (migration 0109). The reason names the rule,
never the answer:

| Rule | The answer that it refused |
|---|---|
| `envelope` | Not one bounded, valid UTF-8, strict JSON chat completion with one assistant choice at index 0 (unknown fields, duplicate keys), or text whose content is null |
| `served-model` | The served `model` is not the signed profile's model |
| `finish-reason` | Tool calls without `finish_reason: tool_calls`, or text without `stop` (truncation included) |
| `tool-count` | More than 4 tool calls in one turn |
| `tool-text` | Text next to tool calls that is 4,000 bytes or longer, holds NUL or CR, or contains `verdict:` |
| `tool-id` | A tool call ID that is invalid or repeated, or a type other than `function` |
| `tool-outside-surface` | A tool other than `read_file`, `list_dir`, `search_text` and `code_query` |
| `tool-arguments` | Arguments the read rules refuse: a path that is absolute, starts with `./`, ends with `/` or holds `..`; an unknown field; an offset or limit out of range; `search_text` without exactly one of `path` or `glob`, or with `path: "."` |
| `verdict-length` | Empty text, or text of 4,000 bytes or more |
| `verdict-control-character` | Invalid UTF-8, NUL or CR in the text |
| `verdict-fence` | Unbalanced, indented, inline or decorated code fences |
| `verdict-marker-count` | Not exactly one `verdict:` and one verdict marker (no verdict at all included) |
| `verdict-html` | A line that starts as an HTML block |
| `verdict-last-line` | A last line that is not exactly `VERDICT: approve` or `VERDICT: request_changes` (bold, a trailing note or punctuation) |
| `fenced-verdict-tool-final` | A verdict with a code fence on SCC's tool-final turn |
| `verdict-on-first-turn` | A verdict on the first turn, before any read |
| `reask-approval` | A re-asked `approve` after a first answer that was not an unambiguous approval |
| `reask-request` | The re-ask request could not be built, or the profile's request limits refuse it |
| `forced-request` | The forced verdict request could not be built |
| `observation-encoding` | The accepted answer's observation could not be encoded |

The format refusals are the six verdict format rules (`verdict-length`,
`verdict-control-character`, `verdict-fence`, `verdict-marker-count`,
`verdict-html` and `verdict-last-line`) and `fenced-verdict-tool-final`.
Only they can be [re-asked](#format-re-ask-opt-in), together with a
well-formed tool proposal on the last turn and `tool-arguments` on a turn
that may still read ([read tool arguments](#read-tool-arguments));
`verdict-on-first-turn` and every other rule are never re-asked. When a re-ask was sent, the reason names the
rule that refused the re-asked answer. These ends are not response-policy
stops; each stops as `review-budget-exhausted`
([step budget](#step-budget-forced-verdict)):

- a well-formed tool proposal on the last turn that is not re-asked;
- a re-ask of such a last-turn proposal whose answer is refused for any
  reason, and a re-asked answer that is again only a tool proposal;
- a forced verdict turn whose answer is refused for any reason or holds no
  verdict.

Text without a valid verdict on the last turn (not the forced verdict turn)
breaks a verdict format rule, so without a re-ask it stops as that
`response-policy-verdict-*` reason.

The verifier's stop line keeps its stage and adds the rules:
`independent review stopped safely: model-response-policy refusal=tool-arguments`,
or `refusal=reask-approval first=verdict-last-line` when a re-ask was sent
(the `first` rule refused the first answer). A `tool-arguments` rule adds the
argument check that failed: `refusal=tool-arguments
argument=search_text:path-and-glob`, or `first-argument=` for the first
answer ([read tool arguments](#read-tool-arguments)). The stop metric keeps the stage
alone. Each is a safe stop, never a refusal of the work and never review
feedback:

- the [flow console](flow-console.md) shows the review verdict as
  `stopped-safely` with the reason (for example
  `response-policy-verdict-last-line`) as its diagnostic and `reason`
  attribute; the factory reads `review-stopped` with that cause, and the
  delivery funnel classes it `review-rejected`, like `uncertain` (it is not
  a provider stop);
- the evaluation battery reads it as a policy stop (`policy-stop`) from
  the stop line's first word, `model-response-policy`, not from the reason;
- the [stop comment](admission-feedback.md#stop-feedback) of the lane is
  `review-stopped`, as it was for `uncertain`.

The rule tells a model-format mismatch (`verdict-*`, usually fixed by the
prompt or the re-ask) from a policy violation (`tool-*`,
`verdict-on-first-turn`, `reask-approval`). A broker running against a
schema without migration 0109 has the reason refused and stops the review as
`uncertain`, as before. The stop line still names the rule.

## Read tool arguments

The review's read tools are `read_file`, `list_dir`, `search_text` and
`code_query`, and the response policy accepts only these argument shapes
(`reviewArguments`):

| Tool | Accepted arguments |
|---|---|
| `read_file` | `path` (a file), and optionally `offset` and `limit`, integers from 1 to 100000 |
| `list_dir` | `path` (a directory), or no `path` for the root (`.`) |
| `code_query` | `path` (a file) |
| `search_text` | `pattern` (literal text, 1-512 bytes, no control characters) and exactly one of `path` or `glob`; `regex` absent or `false` |

Every path and glob is relative to the workspace root and is valid UTF-8 of
at most 512 bytes: no leading `/`, `./` or `-`, no `.`, `..` or `.git`
segment (a lone `.` is accepted only as the `list_dir` root), no empty
segment (so no trailing slash), no control characters, none of
`\ ~ : ! { } ( )`, and glob characters (`* ? [ ]`) only in a `search_text`
path or glob. No other key is accepted.

SCC's own tool definitions are looser: `search_text` calls `path` and `glob`
aliases of each other and offers `regex`, line ranges are any `number`, and
no tool refuses extra keys. So since issue #1860 the broker sends every
review turn with its own definitions of these four tools instead of SCC's
(their `description` and `parameters`). Those definitions state the rules
above: `additionalProperties: false`, integer line ranges within bounds
(described as written without a decimal point, since `1.0` is refused),
`regex` limited to `false`, a `pattern` with `minLength: 1` described as at
most 512 bytes of UTF-8 without control characters (`maxLength` counts
characters, not bytes), and the path rules (including the forbidden
characters) and the path-or-glob choice in the descriptions, without a top-level `oneOf`, which the Messages API refuses.
They are guidance only. The policy still checks every answer, and SCC runs
the calls with its own parser, which accepts every shape the definitions
allow. The `search_text` pattern is described as case-insensitive, as SCC
matches it (pin `1f2367ab`). Every other tool, message and field of the
request keeps its value.
The broker's definitions are a few hundred bytes larger than SCC's. A worker
request that fits 128 KiB only with SCC's definitions is refused before any
reservation as `request-too-large`, the same as on the final turn. A request
whose `tools` cannot be decoded is refused as `request-binding`; its own bytes
are never sent instead.

An answer whose read tool call breaks these rules is refused as
`tool-arguments`. The check that failed is named from a closed set
(`<tool>:<check>`, never a value):

| Check | Refused arguments |
|---|---|
| `<tool>:envelope` | Empty, over 2,048 bytes, invalid UTF-8, or not one strict JSON object |
| `<tool>:path` | A `path` the rules above refuse (for `list_dir` and `search_text` as well) |
| `<tool>:unknown-key` | A key the tool does not accept (`recursive`, `start_line`, `case_sensitive`, ...) |
| `read_file:line-range` | An `offset` or `limit` that is not an integer from 1 to 100000 |
| `search_text:pattern` | An empty, long or control-character pattern |
| `search_text:regex` | `regex` present and not `false` |
| `search_text:path-and-glob` | Both `path` and `glob` |
| `search_text:no-scope` | Neither `path` nor `glob` |
| `search_text:glob` | A `glob` the rules above refuse (braces, `..`) |

On a turn that may still read (not the profile's last turn and not SCC's
verdict turn), when the signed profile permits re-asks (`verdictReask`) and
the review has not used its re-ask, the broker re-asks a `tool-arguments`
refusal once. It sends the same request plus `ReviewArgumentsReaskNote`, a
fixed note that lists the accepted shapes and asks for the tool calls again.
The refused answer never reaches the worker. The re-ask shares the review's
single re-ask with the [format re-ask](#format-re-ask-opt-in) and the
[forced verdict](#step-budget-forced-verdict), so a review still makes at
most one extra model call. It goes through the same authority check,
reservation, claim, expiry and profile deadline. A re-asked answer that is
accepted goes to the worker. A re-asked approval is refused
(`reask-approval`): a tool proposal is never an approval. A re-asked answer
that is refused again stops the review with its own rule (and check), and a
re-asked read that the tool budget cannot hold stops as
`review-budget-exhausted`. On a turn that may not read, a `tool-arguments`
refusal stops the review as `response-policy-tool-arguments`, as before.

Two kinds of unsent re-ask keep the refusal they were meant to repair, with
its check and without `first=`:

- The request plus the note exceeds 128 KiB. The stop stage is
  `request-too-large` and the stored stop reason is `uncertain`. The stop
  line still shows `refusal=tool-arguments argument=<tool>:<check>`.
- The review's input budget refuses the reservation, a deterministic
  refusal that reserved nothing. The stop stage is `response-policy`, and
  the stored stop reason is `response-policy-tool-arguments`.

Any other re-ask that is not sent keeps no refusal or check. That covers an
authority check that fails before the retry (stage `reask-authorization`)
and a reservation failure, which may have reserved bytes (stage
`reask-reservation`). Both store `uncertain`.

The check is recorded on the verifier's stop line only
(`refusal=tool-arguments argument=<tool>:<check>`): the review's stop reason
stays `response-policy-tool-arguments`, which the flow console, the funnel
and stop feedback already read.

## Validation and limits

The real PostgreSQL/HTTP integration test covers successful two-call review,
mutation/implicit-response rejection, authority revocation, failed provider,
failed/mutated mailbox delivery and deliberately lost reservation, completion
and handoff COMMIT replies. Replay is rejected and failed parents cannot yield
review evidence. Separate real SCC/gVisor tests compare actual summaries against
provider observations for approve/request-changes and reject implicit/mutation
responses. Negative transport fixtures deliberately deliver synthetic unsafe
responses to exercise SCC too; the broker test confirms production delivery
rejects those responses before publishing them.

These are isolated component tests with synthetic issues/model responses. They
do not advance the live Homedir workflow or demonstrate an autonomous E2E.
