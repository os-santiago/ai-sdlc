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
  tool call on the last turn outright (`model-response-policy`), on top of the
  usual four-tool check.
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
NUL byte), or a well-formed read-only tool proposal on the last turn. On the quarkus evaluation fork on 2026-11-30, three independent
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
  re-asked `approve` stops the review as `model-response-policy`. Before the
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
