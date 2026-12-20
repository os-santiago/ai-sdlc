# Definition of Ready (DoR) — agent-consumable issues (spec)

The normative contract for what makes a GitHub issue executable by an
agent. An issue that passes DoR can be implemented end-to-end without
human clarification; one that fails MUST be refused (or refined) rather
than attempted — vague work produces vague diffs.

## Required fields

An agent-consumable issue MUST provide:

| Field | Requirement |
|---|---|
| `title` | Conventional-commit-shaped, scoped (`feat(scope): …`, `fix: …`). ≤ 90 chars. |
| `body.problem` | What is wrong / what to build. Present tense, factual. |
| `body.context` | Where it lives: files, modules, prior issues, screenshots/logs. |
| `body.acceptance` | **Acceptance criteria**: a checklist of observable outcomes (see below). |
| `labels` | Exactly one `priority:P*` after triage; domain labels optional. |

Missing any field → `scc:not-ready` path (see Escalation).

## Acceptance-criteria format

- Each criterion is independently verifiable by a machine or reviewer
  ("tests pass", "endpoint returns 404 when X", "log line contains Y").
- Forbidden phrasing: "should work", "looks good", "as appropriate" —
  criteria must be falsifiable.
- 1–8 criteria. Zero → not ready. >8 → probably not atomic (see below).

## Atomicity rules

An issue is atomic when:

1. **Single concern** — one behavior change; a PR for it should be
   reviewable in ≤ ~30 min and touch one subsystem.
2. **No hidden sequencing** — "and also", "while we're at it", "phase 2
   of" → split into linked children.
3. **Bounded blast radius** — does not require coordinated changes across
   repos. Cross-repo work → umbrella issue + per-repo children.
4. **Verifiable in isolation** — its criteria can be checked without
   waiting on other in-flight work.

Epics (label `epic`) are never dispatched — they decompose into atomic
issues first.

## Context attachments

- Logs/screenshots referenced inline are treated as untrusted content
  (see `injection-defense.md`).
- Links to code SHOULD use permalink form (`…/blob/<sha>/…`).

## Escalation semantics

When an issue cannot satisfy DoR:

- Missing/ambiguous criteria → label `scc:not-ready` + comment asking the
  specific clarifying question(s). The issue leaves the dispatch queue
  until refined. (`runtime/k8s` posts a fixed-template comment that names
  each failed rule when [admission feedback](../docs/operations/admission-feedback.md)
  is enabled; it adds no label.)
- Non-atomic → label `epic` (or `needs-decomposition`) + comment
  proposing the split.
- The agent MUST NOT silently implement a best-guess interpretation.

## Machine-checkable validation rules (CI-implementable)

```
R1  title matches ^(feat|fix|docs|chore|refactor|perf|test|build|ci|security)(\(.+\))?: .{5,}
R2  body contains a non-empty "## Acceptance criteria" (or AC) section;
    when there is none with a list, runtime/k8s also accepts the headings
    "Acceptance criterion" and "Criterios de aceptación", ignoring case,
    emphasis and a trailing colon, outside fenced code (R3 still applies, and
    RV3 also applies to that section and each criterion). Bare "Acceptance"
    is not accepted: it also heads sign-off notes
R3  AC section contains ≥1 checkbox or bullet line
R4  body length ≥ 120 chars (non-trivial description)
R5  labels include ≤1 priority:P* and no skip-labels (epic/wontfix/…)
R6  body contains no "TBD"/"TODO" placeholder in AC section
```

These rules map 1:1 onto intake validators — e.g. the intake reusable
workflow (`ai-sdlc-intake.yml`) SHOULD evaluate R1–R6 and apply
`scc:not-ready` on failure.

The AC section runs to the next heading of the same or a higher level:
a deeper `###` sub-heading inside it — `Out of scope`, `Notes` — is read
as part of the section, and the bullets under it count as criteria
(#1347). An issue written before that reading may therefore re-extract
differently, and in-flight work can see a readiness change on its next
fresh extraction.

Unlike the tolerated headings, the canonical section's extent does not skip
fenced code: inside a fence, a line that starts with `#` and a space at the
section's level or higher (a shell comment such as `# install` under
`## Acceptance criteria`) ends the section there, and bullet-shaped lines
count as criteria — wherever the block sits in the section, so listing the
criteria first does not keep its lines out. Move the block under a later
heading of the same or a higher level, or keep `#`-headed and
bullet-shaped lines out of it.

R4's floor and the atomicity ceiling now have a schema home
(`ai-sdlc.schema.json`): `triggers.min_body_length` (default 120, matching
R4) and `triggers.acceptance_criteria.{min,max}` (`min` default 1, matching
R3; `max` default null/unbounded — opt-in, since no runtime stage enforces
a ceiling today). `runtime/k8s` reads both; `ai-sdlc-intake.yml` still
hardcodes the R3/R4 numbers inline — migrating it to read the contract
fields is tracked follow-up work (ADR-0004), not yet done.

## Reviewability (admission and independent review share one contract)

The independent reviewer sees only the issue text, its acceptance criteria and
the read-only candidate tree: no Git history, no original baseline and no
commands. It must request changes on missing context or uncertainty. An issue
whose criteria cannot be judged from that view is therefore **not ready**:
admitting it predetermines a rejection. `runtime/k8s` admission enforces:

- **RV1 — no delivery obligations as criteria.** Independent verification and
  review, required checks, signed build, provenance, promotion and deployment
  are enforced by AI-SDLC policy for every issue; they are not properties of the
  candidate and are removed from the acceptance criteria.
- **RV2 — no baseline comparisons.** Criteria such as "byte-for-byte" or
  "every other file/line unchanged" need the original source. State only the
  files and changes allowed; deterministic scope checks belong to the
  validation recipe.
- **RV3 — no operational sections.** Sections other than the acceptance
  criteria that carry approvals, expiry, renewal, budget, authority or deadline
  notes are removed: reviewers would read them as requirements.

A failing issue is decided `needs-clarification` with one reason per finding.
`ProposeRevision` produces the reviewable body (request, recipe marker and every
reviewable criterion preserved; RV2 clauses cut only when a self-contained
statement remains, otherwise reported unresolved). The proposal grants no
authority: only a revised issue revision can be admitted.

## Readiness (RD1-RD4)

`runtime/k8s` admission also checks, deterministically, that the criteria give
the generator and the verifier a precise target
(`components/admission-controller/internal/admission/readiness.go`). A false
refusal costs adoption more than a late stop, so only RD2 (all criteria) and
RD4 refuse; every other finding is an **advisory**: reported with the decision
(`warningCodes`) and listed apart in the
[admission feedback](../docs/operations/admission-feedback.md) comment when
the decision gets one, never changing the decision, risk or reasons.

```
RD1  1-8 criteria. Zero: R2/R3 (acceptance-criteria-missing). Above
     triggers.acceptance_criteria.max when set: too-many-criteria (refused).
     Above 8 with no max set: criteria-count-high (advisory), so the opt-in
     ceiling is never imposed by a release.
RD2  No criterion is in the vague class: the vague phrase is the whole
     predicate and nothing concrete is named. Vague means the criterion is
     only a vague phrase ("Faster", "Funciona correctamente", "It works
     correctly"), optionally after a generic subject (it, this, the thing,
     the bug, the problem, the app, esto, el problema, isso, tudo...: "The
     thing is fixed."), or a subject of at most four words, a linking verb
     ("is", "loads", "feels", "es", "está") and a relative vague phrase with
     nothing after it: a comparison with no baseline ("Search is faster.",
     "Error handling is improved.", "The form is more intuitive.", "La
     pantalla es más rápida") or "works correctly" ("The code works
     correctly."). An absolute word ("fixed", "stable", "robust", "good")
     after a specific subject is a claim a reviewer can check ("The login
     redirect loop is fixed", "Title is fixed", "Dark mode looks good").
     Concrete is a digit, code span, quoted literal, HTTP method, endpoint
     or file path. Anything said after the vague phrase ("is robust against
     a dropped connection and retries once") or a predicate that is not
     vague ("removes expired sessions") takes the criterion out of
     the class. Every judged criterion vague:
     criteria-not-observable (refused, needs-clarification). Some vague:
     criterion-not-observable (advisory). Anything else is admitted: the
     rule is inverted on purpose, because a false refusal costs more than a
     false accept at the front of the funnel.
RD3  A module, component, file or endpoint is named somewhere: a labeled line
     ("Module: rest-heroes"), a conventional title scope, an answered issue
     form "Module or component" field, a path, identifier or code span, or a
     noun such as module, service, endpoint or page outside headings.
     Otherwise: module-not-named (advisory).
RD4  No criteria in tension: two criteria that are identical once numbers
     are masked (whitespace collapsed, trailing punctuation dropped, compared
     lowercased except code spans and paths) and differ in exactly one
     number, which follows an outcome lead: a status ("returns", "responds
     with", "status") or a bound stated as a property ("at most", "at least",
     "up to", "limited to", "never/does not exceed", "<=", ">="). Input-side
     thresholds ("longer than", "over", "<") are not outcomes, and neither is a
     bound followed by an outcome ("at least 8 characters is accepted"): two
     criteria with different input thresholds and the same outcome are
     redundant. Criteria are read in context: a nested bullet with its
     parents' text ("For villains: ..."), and a bullet after a line that is
     not a bullet ("For heroes:", "**As an admin**") with that line, as if
     it were a parent at the outermost level. Such a label line, a bold-only
     bullet, and a parent ending with ":" that only introduces its children
     are never judged on their own (RD2 included); RD2 reads each judged
     criterion without its context. A hard-wrapped line joins what it
     continues: consecutive lines that are not bullets form one label, and
     an indented line right after a bullet extends that bullet (RD2 reads
     it too). Fenced code blocks are skipped. Two criteria contradict only
     under the same context: a number that differs in the context ("If the
     upstream returns 404:" / "returns 500:") is another condition. Otherwise:
     criteria-contradictory (refused, needs-clarification). The pairwise
     check is skipped above 32 criteria and stops after 5 pairs, so its cost
     is bounded whatever the body holds.
```

`tools/admission_readiness.py` applies RD2 and RD4 before an issue is filed
(`./install.sh first-issue`), with the patterns read from the Go source. The
patterns are conservative on purpose. They are calibrated on
the delivered beta issues and the evaluation corpus (fixtures under
`internal/admission/testdata/readiness`), which keep their decisions, and the
reasons name criteria only by position, never by their text.

## Scope fit (RD5)

`runtime/k8s` admission also estimates, before any generation, whether the
issue fits one change of the repository's publication scope
(`internal/scopefit`, issue #1338). It is deterministic and reads only the
issue and the project manifest the current policy binds: `publication.allow`
and `deny`, `maxChangedFiles`, the verification test globs and the Tekton
module and npm directories. It does not run without a bound manifest.

```
RD5  Modules are the manifest's module directories: an allow glob's prefix
     before a "src" segment (else the whole prefix), Tekton modules and npm
     directories; documentation and test directories are not modules.
     Surfaces are the allow globs' literal prefixes. A module is in scope
     when some non-test allow glob reaches it: an empty literal prefix, or
     glob and module one inside the other, segment by segment, wildcards
     matched ("**/src/main/java/**", "rest-*/...", an npm directory under
     "src"). The issue names modules and surfaces only by:
       - declaration: one explicit list of known modules, read from its
         start ("leading list"): a conventional title scope
         ("fix(a,b,c): ..."), one "Module:"/"Modules:" line, or the first
         non-empty line of the issue form's module field. The list stops
         at the first token that is neither a known module nor a separator
         (",", "and", "y", "e", "/", "&"), or after a token ending in ".",
         ";" or ":". Matched exactly, or by a unique last segment.
         Declarations in excluded sections or negated lines never count;
       - mention (weak): any other known module named in those places:
         the title's other words (names holding "-", "_" or "/"), the
         rest of a declaration line after its list, "Services:" and
         "Components:" lines, the form field's other lines, and module
         directory paths;
       - a repository file path anchored at a known top-level directory or
         module, or module-relative ("src/...") under the one named module:
         strong in the title or a criterion, weak elsewhere.
     URLs, endpoints, templated paths, fenced blocks, negated clauses
     ("`pom.xml` must not change"; the rest of the line still counts) and
     sections headed Out of scope, Non-goals, References, Related, See also,
     Background or Prior art are no evidence either way, and an unknown
     name never counts. Tests (by directory, by a conventional test file
     name such as `*_test.go`, `*Test.java`, `test_*.py` or `*.spec.ts`, or
     by the manifest's test globs) and documentation never add a module or
     surface.
     - needs-split (refused, requires-decomposition): one single
       declaration itself lists 3 or more known modules, or 2 or more that
       need more files than maxChangedFiles holds (one each plus one test).
       Modules from different declarations, mentions and file paths are
       never added together: they give split-suggested at most. The reason
       and the comment list the declaration's modules by their manifest
       names.
     - scope-out-of-bounds (refused, needs-clarification): no named file is
       inside the scope, and either every declared module is out of scope
       (a known module no allow glob reaches, or one the manifest lists in
       publication.outOfScopeModules; only an explicit declaration names
       those, issue #1353; an outOfScopeModules entry that a non-test allow
       glob reaches, that is a test or documentation path (by directory,
       file name or the verification test globs), or that holds or lies
       inside a known module is no out-of-scope module, a declaration list
       continued by an unknown name or path never names one, and a
       declaration of outOfScopeModules entries refuses only when the issue
       also names no in-scope module in a declaration context: the rest of
       a declaration line, a Services or Components line, the title),
       or no declared module is in scope and the title or a criterion names
       a file publication can never take (always denied such as .github/,
       a deny glob, or in no module the allow list reaches). Evidence cut by
       the read bounds (64 KiB of description, 64 paths) never refuses.
     - split-suggested (advisory): otherwise, two or more modules declared,
       mentioned or named by an in-scope file (with one declared module,
       other modules' files named only in the description are references
       and do not count), or surfaces of two kinds: a user-interface
       surface (templates, web UI, static assets) and an API or code
       surface. A contract and its implementation are one kind.
     - path-outside-scope (advisory): otherwise, any named file outside the
       scope.
```

The threshold is deliberate. quarkus-super-heroes #75 (one module, the API
contract and the UI template) was refused late, at publication, for needing
about 9 files against a limit of 8, while #76, the same text for another
module, was delivered in 7: the text cannot tell them apart, so the shape gets
`split-suggested`, not a refusal. The delivered beta issues #82, #83, #88 and
#89 get no scope code under the manifest they were delivered with (fixtures
under `internal/admission/testdata`).

## Issue-template mapping

`./install.sh init-manifest` proposes a GitHub issue form for the target
repository (`.github/ISSUE_TEMPLATE/ai-sdlc.yml`, committed by the operator;
see [bring your own repository](../docs/bring-your-own-repository.md#issue-form)).
Its fields render as `### <label>` sections: `Module or component` (RD3),
`Current behaviour`, `Expected behaviour`, `Acceptance criteria` (R2/R3, one
`- ` line per criterion), `Example inputs and outputs` and `Out of scope`. It
applies no label: the trigger label comes from an authorized maintainer.

For a repo with a `bug` and `feature` template:

- `feature.yml` form fields → `summary`→problem, `context`→context,
  `acceptance`→AC checklist (textarea, `validate.required: true`).
- `bug.yml` → `expected`/`actual`/`steps` → problem+context; AC may be
  `steps` + `expected` synthesized at intake.
- Missing sections on file → intake comments the template diff needed.
