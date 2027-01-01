# Generic inner loop (M1 design)

Status: in progress. This design lets a repository that is not a built-in
reference go from an authorized issue to a merged, verified and independently
reviewed pull request **without code changes to ai-sdlc**. It is the core of
the v1 [roadmap](../roadmap.md).

## Project manifest

A per-repository declaration, `ai-sdlc.project/v1` (`runtime/k8s/internal/project`).
It is installation configuration, reviewed like the authority policy. It is
never read from the target repository, an issue or model output.

| Section | Content |
|---|---|
| `repository`, `baseBranch` | Lowercase GitHub repository and target branch |
| `verification` | Pinned toolchain image (`repo@sha256:`), argv test command, working directory, timeout, resources, `network: none`, exit code and optional JUnit report, repeat count, test globs, harness globs, reviewed toolchain environment, optional static analysis commands (`analysis`, omitted when absent), optional read-only dependency cache (`dependencies`, omitted when absent) |
| `publication` | Allow and deny path globs, file and byte limits, and the optional `commitIdentity` of published commits (default `ai-sdlc[bot] <noreply@ai-sdlc.invalid>`; omitted when absent, so existing digests do not change) |
| `merge` | Ruleset, required checks, strict checks, resolved threads, human approvals |
| `recipes` | Optional reviewed verification plug-ins (the per-issue oracles of the references) |
| `generation` | Optional. `toolchain.root` names a self-contained toolchain inside the verification image and `toolchain.path` the directories under it for the generation worker's `PATH`. Requires `verification`; omitted when absent, so existing digests do not change. The executor copies it in init containers and the generator runs the verification command before export |

**Parsing:**
- strict: unknown fields and duplicate keys are refused, object keys must be
  ASCII, and the merge booleans and `humanApprovals` must be explicit;
- capped at 16 KiB;
- one canonical form, whose sha256 is the manifest digest.

**Globs** match clean, relative paths in a conservative character set. Deny
wins. A path no allow pattern matches is denied. `.github/**`, `.gitmodules`,
`.gitattributes` and `CODEOWNERS` (at any depth) are always denied. Matching is polynomial.

**Binding** (slices 2 and 3, in review in #674 and #675; not yet on `main`).
The authority policy carries `projectSHA256` (omitted when
empty, so existing revisions are unchanged). Every component resolves the
manifest from the same authenticated policy on each load, and records it only
when the whole load succeeds:
- a bound digest selects only an installed manifest with that digest and
  repository;
- reference repositories always use their built-in manifests;
- a mounted manifest that the policy does not bind is refused.

## Verification with the repository's own tests (`repository-tests/v1`)

Status: decision rules and runner in review (slices 4 and 5); the sandbox
and controller follow (slice 6).

The sandboxed verifier runs the manifest's command on three trees:

| Run | Tree | Purpose |
|---|---|---|
| baseline | base revision | which tests passed before |
| cross | base revision plus only the candidate's test files | the new tests must fail on the old code |
| candidate | candidate revision, repeated | the change passes, consistently |

Before a candidate reaches verification, a generator offered CI tools must
have built its last edit: after SCC's clean exit the executor launcher
compares the candidate with the passing `build_test` runs of the attempt and,
within the generation's budgets, asks the generator to build the modules it
changed since, or labels the candidate `unbuilt-final-edit` (issue #1097,
[build before finishing](../operations/verification-repair.md#build-before-finishing-build-check)).
Verification still decides every candidate.

The runner gives the command only fixed variables (PATH, HOME, TMPDIR,
LC_ALL, TZ, CI) plus the manifest's reviewed `env`, and never uses its
output as evidence. It
reads only a regular report file inside the workspace and emits one bounded
result: an exit code and per-test status keyed by the sha256 of the test
identity. A failed baseline or candidate run's result (never the cross
run's) also carries a sanitized excerpt of the output (the first `[ERROR]`
lines and the last lines, at most 4 KiB) that the decision ignores and the
verifier logs for operators; see
[why a refused run failed](../operations/executor-failure-diagnostics.md#why-a-refused-run-failed).

**Decision rules.** Each refusal has one reason, checked in this order:

| Reason | Meaning |
|---|---|
| `incomplete-evidence` | The number of candidate runs differs from `repeat`, other than a candidate that stopped repeating after a killed run (below) |
| `invalid-delta` | A changed path is invalid or contradictory |
| `harness-changed` | A path matching the manifest's `harnessGlobs` (build, dependency, test configuration, helper or data files) or its dependency `keyGlobs` was changed, other than a [dependency version update](#dependency-version-updates) of a `pom.xml` |
| `test-deleted` | A test file was deleted or renamed |
| `no-test-change` | No test file was changed |
| `verification-out-of-memory`, then `verification-timeout` | Not a refusal: the runner observed the baseline, the cross run or a candidate repetition being killed by the out-of-memory killer or by the verification timeout ([infrastructure kill rule](#infrastructure-kill-rule-decidev9-issue-1303)); the verifier stops safely, as `uncertain` |
| `uncertain` | Candidate runs disagree |
| `candidate-dependencies-unavailable` | Not a refusal: the candidate runs failed only because the offline cache lacks an artifact the candidate's dependency version update needs ([missing-dependency rule](#missing-dependency-rule-decidev6-issue-1082)). The verifier stops safely; the candidate is not repaired |
| `candidate-failed` | The candidate fails |
| `no-cross-report` | With a report, the candidate run produced none, or the cross run produced none and the compile-failure rule does not apply |
| `regression` | With a report, a test that passed on the baseline no longer passes |
| `baseline-failing` | Without a report, the baseline fails |
| `already-satisfied` | No test fails on the base code, the candidate changes only test files, and its new tests pass on the base code: the requested behaviour appears to exist already ([already-satisfied rule](#already-satisfied-rule-decidev7-issue-1100)). The verifier stops safely; the candidate is not repaired. Since issue #1337 the verifier records it only on the independent reviewer's explicit confirmation; otherwise it records `no-failing-test` |
| `no-failing-test` | No test passes on the candidate and either fails explicitly on the base code or, by the compile-failure rule, could not compile there |
| `dependency-maintenance` | Not a refusal: the candidate passed by the [dependency maintenance rule](#dependency-maintenance), an installation policy that is off by default |
| `candidate-analysis` | With the optional `verification.analysis`, an analysis command that passes on the baseline fails on the candidate |

Before any run, the verifier also refuses a candidate whose added lines hold
a high-confidence credential (`refused-candidate-secret`). That check and the
optional static analysis form the
[candidate quality and security baseline](candidate-quality-baseline.md).

A decision without a per-test report is marked **weak**, so the independent
reviewer judges whether the tests exercise the requested behaviour. The
summary (exit codes, counts, at most 64 sorted changed test files) has a
digest; binding it into the verification proof and giving it to the reviewer
is the last part of slice 6.

**Compile-failure rule (#972).** A test of new code (for example a new
`HeroService.count()`) does not compile against the base code, so the cross
run writes no report for it: it is missing, not failing. With a report, such a
test still counts as failing to pass when all of these hold:

| Condition | Why |
|---|---|
| The test passes on the candidate and is in neither the baseline nor the cross report | Only new tests count; an existing test missing only because its module did not compile is collateral, not evidence |
| The cross run exited non-zero, not 124 (timeout) or 125 (command could not run) | An infrastructure failure is not a compile failure |
| The cross runner's compile error list is complete and names at least one file | An error the runner cannot attribute could lie anywhere (see below) |
| Every file in that list is a test file the candidate adds or modifies | An error in a non-test file means the base code is broken on its own; one in an untouched test file means something other than the new tests failed |
| The test's class maps to one of those files | A new test in a module the build never reached (Maven stops at the first failing module) is missing for another reason |

*Class mapping.* With `locate`, the candidate runner also records, per test
identity, a 16-hex key of the test's class: the outer class (before `$`) with
`.` read as `/`, so `org.acme.HeroServiceTest$Count` keys `org/acme/HeroServiceTest`.
A compiler file maps when the key of any trailing part of its path without
the extension matches, so
`rest-heroes/src/test/java/org/acme/HeroServiceTest.java` maps that class
from any module or source root. This fits languages with one class per file
named after it (Java, Kotlin, Scala, Groovy). Go, TypeScript and a Kotlin
class in a file named otherwise never map, and are refused as before. The
keys are digests, so class names never leave the runner. The result line
bound is derived from the case bound (issue #1868): `MaxTests` (8192) times
160 bytes (a test's 64-hex identity and status, and its class key) plus a
20 KiB reserve for every other field (16 KiB before the analysis findings
of issue #1872), about 1.27 MiB. A tests pod's log of at
most three such lines (about 3.8 MiB) stays below the kubelet's default
10 MiB log rotation size, so rotation cannot cut a result set. The identity
and the encoding did not change: no digest was shortened, and a controller
built before the change refuses a longer line instead of misreading it.

*When the list is incomplete.* The runner names files from three compiler
forms: Maven's `[ERROR] path:[line,column]` (javac, kotlinc, scalac), Go's
`path:line:column:` and tsc's `path(line,column): error`. The list is marked
incomplete, and the rule does not apply, when:

- a named file is outside the workspace, has white space or a character
  outside the path charset, or looks like a credential;
- more than 16 files are named;
- a dependency is missing from the offline cache;
- the compiler says it stopped listing errors (Go's `too many errors`,
  javac's `only showing the first`);
- `[ERROR]` appears after other text on a line, which can hide a real error
  line;
- any other line looks like a compiler diagnostic: an error marker
  (`[ERROR]`, the word `error`, kotlinc's `e: `) together with a source file
  reference followed by a position, or Go's form with white space in the
  path. This covers Maven's kotlin forms (`[ERROR] file:///…:l:c`,
  `[ERROR] /…: (l, c)`), zinc's `[ERROR] /….scala:l:c:`, ts-jest's
  `file:l:c - error TS`, javac's and kotlinc's own forms, and similar ones.

A diagnostic in a form none of these rules recognizes is not seen. A test
output line that only looks like a diagnostic also marks the list
incomplete, so the rule then refuses: the safe side.

The cross and candidate pods' runner gets a new last argument, `locate`, in
every installation: a failed run's result line then carries `compileErrors`,
the sorted, unique repository files the compiler named (relative paths
resolved from the manifest's `workingDir`; at most 16, secret-shaped paths
refused), and a run with a report carries `classes`, the class keys above. Those tests are counted in `failToPass` and in
`compileFailToPass`, and the summary lists the files in `compileErrorFiles`;
both fields are omitted otherwise, so other summaries and their digests are
unchanged. The reviewer is told that these tests count only because the base
code could not compile them. The rule changes the decision rules, so
`RulesVersion` is now `decide/v2`: commands signed under `decide/v1` no
longer verify.

*Trade-off.* This is weaker evidence than an explicit failure. It shows the
tests depend on the candidate's change, not that they check the requested
behaviour; the independent reviewer judges that, as for a weak decision.

*Gaming.* The rule grants a candidate nothing an explicit failure could not.
Harness files cannot change, and the cross tree differs from the candidate
tree only in the candidate's non-test files, so a compile error confined to
the candidate's test files is caused by that change. A test can already
observe any such change and fail explicitly on the base code (reflection on a
new symbol, or reading a changed file), which the explicit rule accepts. A
deliberately broken extra test file fails the candidate run, unless a
non-test change excludes it from the candidate's build, which is itself a
change a test could observe. A test that runs in the cross run can print a
forged compiler line, but that only adds files, so it can make the rule
refuse, never apply where a real error lies elsewhere. The conditions
therefore guard against misattribution (a broken base, an untouched test file,
an incomplete error list, collateral tests), not against an adversary.

*Upgrade.* This is a rules-version bump: follow the
[in-flight work and drain procedure](candidate-quality-baseline.md#upgrade-and-default-behaviour)
(drain the inner loop first: no queued verification and no open runtime pull
request). Every component (verifier, `model-mailbox` runner, orchestrator,
reviewer and publication controllers) must come from the same revision. An
old runner refuses the unknown `locate` argument, so a verifier newer than
its runner fails every verification closed.

**Collection-failure rule (#1870).** This is the compile-failure rule for
pytest. The most direct failing test of a Python change is a new test module
that imports a name only the change adds. On the base code that module does
not import, so pytest writes one error case named after the module
(`<testcase classname="" name="tests.test_autoupdate"><error message="collection failure">`)
instead of the module's tests, and stops the session with exit code 2. Before
`decide/v14` the module's tests were therefore missing from the cross report,
not failing, and the candidate was refused `no-failing-test`. Run 12 of
context-peer#47 was refused this way twice: the cross run's only failed
digest was this error case. With a report, such a test now counts as failing
to pass when all of these hold:

| Condition | Why |
|---|---|
| The test passes on the candidate (every repetition agrees) and is in neither the baseline nor the cross report | Only new tests count. An existing test of a modified module is missing only because the module did not import, which makes it collateral, not evidence |
| The cross run exited non-zero, not 124 or 125, and its runner recorded at least one collection error | An infrastructure failure is not an import failure |
| Every collection error belongs to exactly one changed test file, which is a `.py` file, whose module key no other file of the candidate tree, and no directory holding a `conftest.py`, has (`SharedClassKeys`, now also computed for added test files) | An unchanged test file, helper or module that does not import means something other than the new tests failed. A key two files share cannot be attributed, and neither can the key of a directory that holds a `conftest.py`: pytest names an import error in `tests/sub/conftest.py` after the directory, `tests.sub`, which `tests/sub.py` would otherwise claim. An `__init__.py` that raises is reported under each module, and a data directory such as pytest-datadir's `tests/test_foo/` next to `tests/test_foo.py` shares nothing |
| The error is not in the baseline report | A module the base code cannot import with its own tests was broken already |
| The test's class is the module key of an attributed error | Only module functions of that module (classname `tests.test_autoupdate`) map. A pytest class method (`tests.test_autoupdate.TestX`) or a report with a classname prefix never maps, and is refused as before |

A harness file is never evidence: a candidate that changes one is refused
`harness-changed` before any rule reads the runs.

*Runner.* With `locate`, a failed cross run's result line carries
`collectionErrorModules`: the identity of each case with an empty classname whose
first failure element is `<error message="collection failure">`, mapped to
the 16-hex key of its name read as a path (`tests.test_autoupdate` keys
`tests/test_autoupdate`, which `tests/test_autoupdate.py` has). These are
digests only, like `classes`. `ParseRun` accepts the field only on a failed
run, only for failing tests, and only for identities that are not in
`classes`. So each test still adds at most 160 bytes to a line, and the
result line bound is unchanged.

*Summary and review.* The tests are counted in `failToPass` and in
`collectionFailToPass`, and their files are listed in `collectionErrorFiles`.
Both fields are omitted otherwise, so other summaries and their digests are
unchanged. The reviewer is told that these tests count only because their
module could not be imported on the base code. This is file-level evidence
that the module depends on the change, not that any test checks the
requested behavior. The cross run's operator log line adds
`collectionErrors=N` (a count) when the run had collection errors.

*Gaming.* As with the compile-failure rule, a candidate gains nothing it
could not get from an explicit failure. The candidate's test code runs in the
cross run, so it can forge an error case, rewrite the report or fail to
import on purpose. But a module that imports on the candidate and not on the
base code observes the candidate's non-test change, and a test can already
observe that change explicitly (by importing the new name inside the test,
or by reading a changed file). A module whose tests assert nothing passes
this rule the same way those tests would pass the explicit one. The rules
never judge what a test asserts, which is why the reviewer is told the
evidence is file-level. The conditions guard against misattribution: an
unchanged file, a shared key, a base that was already broken, and collateral
existing tests.

*Upgrade.* The rule changes the decision rules, so `RulesVersion` is now
`decide/v14`: commands signed under `decide/v13` no longer verify. Drain the
inner loop first, or re-label the affected work, as for every rules version.
An older runner never records collection errors, so the rule does not
apply. An older verifier refuses a result line that carries them (strict
decoding), so it fails closed. Every component must come from the same
revision.

### Dependency version updates

Issue #1036, step 3 of epic #1035. A vulnerability fix often only moves a
dependency to a fixed release. A `pom.xml` that only
`verification.dependencies.keyGlobs` make harness (not the manifest's own
`harnessGlobs`), and that the candidate modifies (not adds or deletes), is not
a harness change when its change is a *dependency version update*. The
verifier builds the delta itself (`repositorytests.BuildTrees`) and compares
the base and candidate files as XML trees
(`project.DependencyVersionChanges`). Comments and whitespace-only text are
ignored, and values are trimmed as Maven reads them (Java's `String.trim`,
so only space, tab, CR and LF: U+00A0, U+0085, U+2028, U+3000 and other
Unicode spaces are content). Names are compared as written, prefix
included, because Maven reads POMs without namespace processing:
`<p:plugin>` is not `<plugin>`, and the project and its sections must be
unprefixed. The accepted grammar is:

- the trees are identical except inside the dependency elements at
  `project/dependencies/dependency` and
  `project/dependencyManagement/dependencies/dependency`, in the project's
  namespace, and the property values a
  [property version update](#property-version-updates) changes. Profiles,
  plugins, extensions, the parent, any other property and the project's own
  coordinates are not included;
- such a dependency keeps its attributes and every child other than
  `version`, in order and unchanged. Its `groupId`, `artifactId`, `type`,
  `classifier`, `scope`, `optional` and `exclusions` cannot change, so only a
  dependency the base already declares can move;
- the base declares exactly one leaf `version` (a literal or a property
  reference). The candidate either declares a literal release in its place,
  or removes it so the managed (BOM) version applies. A literal release starts
  with a digit, holds only letters, digits, `.`, `_`, `+` and `-` (at most 64),
  and is not a `SNAPSHOT` (also not a timestamped one such as
`1.0-20240101.123456-7`) or Maven's `LATEST` or `RELEASE`. A `version`,
`groupId` or `artifactId` value split by a comment or CDATA section is
refused. So no property, no
  range and no list;
- at most 32 changed dependencies in the whole candidate (a property counts
  once per dependency that reads it).

A file either side cannot read this way is not a version update: not UTF-8, a
`DOCTYPE` or any other directive (so no entity can be declared, and strict
parsing refuses undeclared ones), a processing instruction other than the
leading XML declaration, a comment holding `--`, an `xml:space` attribute
(Maven keeps that text untrimmed), more than one root, more than
64 levels, 65,536 tokens or 512 KiB. Pinning a version where the base had
none, adding or removing a dependency, and any change to `.mvn/**`, the
wrapper scripts or an npm key file stay `harness-changed`.

<a id="property-version-updates"></a>
*Property version updates* (`decide/v4`, issue #1073). The standard Maven way
to bump a version, and the one Dependabot and Renovate use, is to declare
`<version>${name}</version>` on the dependency and change only the value of
`<name>` in the project's `<properties>`. Such a change is accepted when all
of these hold:

- every changed child of `project/properties` is an unprefixed leaf, without
  attributes, whose value is read in one piece. Its base value is coordinate
  text and its new value is a literal release, as above. The `properties`
  element keeps its attributes and every other child, so no property is
  added, removed, renamed or reordered;
- the name is a plain property name (letters, digits, `_`, `.`, `-`; at most
  128) that says it holds a version: it ends in `.version`, `-version`,
  `_version` or `Version` (`fooVersion`). It must also be outside Maven's and
  common plugins' reserved namespaces: `project.`, `pom.`, `parent.`, `env.`,
  `settings.`, `maven.`, `java.`, `user.`, `os.`, `line.`, `file.`, `path.`,
  `surefire.`, `failsafe.`, `jacoco.`, `sonar.`, `quarkus.`, `kotlin.`, and
  `basedir`, `version`,
  `groupId`, `artifactId`. Plugins read some project properties by name, with
  no `${...}` in the POM (Surefire reads `surefire.rerunFailingTestsCount`,
  for example). No list can enumerate those names, but a property that is
  named as a version and holds a release can only select a release of
  something;
- in both the base and the candidate POM, the property is defined exactly
  once, in `project/properties`, so a profile cannot redefine it. Every text
  or attribute that mentions the name at all, as Maven reads it with
  character references decoded, is exactly `${name}`: the whole value of the
  `version` leaf of a dependency at one of the two dependency paths above.
  So another expression such as `${project.properties(name)}` is refused,
  and no plugin, parent, profile, repository, other property or build setting
  reads it. The candidate reads it from at least one such dependency;
- the referencing dependency has exactly one `version` child and exactly one
  `groupId` and `artifactId`, as in the literal grammar;
- no other file of the candidate tree reads it
  (`project.PropertyReferencesIsolated`):
  - every `pom.xml` of the tree is read as XML, UTF-8 only, with the same
    strict reader; one that cannot be read refuses the update;
  - **the parent chain must resolve inside the tree.** In Maven's effective
    model, a parent's inherited `build`, `pluginManagement` and profiles are
    interpolated with the child's properties, so the child's value reaches
    them. The POM's `parent` is followed the way Maven resolves it locally:
    no `relativePath` means `../pom.xml`, and a directory means its
    `pom.xml`. The POM found must carry the parent's `groupId`,
    `artifactId` and `version`. An empty `relativePath`, a path outside the
    tree, a missing POM or different coordinates mean a parent from the
    repository (for example `spring-boot-starter-parent`, whose
    `pluginManagement` reads `${flyway.version}` and similar properties).
    That parent cannot be checked, so the update is refused. Every in-tree
    ancestor must not mention the name at all, not even to define it;
  - any other `pom.xml` that mentions the name (in any text, attribute or
    element name, decoded) must define the property in its own
    `project/properties`. A sibling module with its own value is allowed,
    because its own value overrides an inherited one. A child module that
    reads the inherited value is refused;
  - any other file must not mention the name inside a `${...}` expression
    or as `@name@`, in its content or in its path, because
    `fileNameFiltering` also interpolates resource file names. This is a
    byte search, as resource filtering with the
    default delimiters reads the file. It does not see custom filter
    delimiters, a name split across lines or escapes, or character
    references in a filtered XML resource. Resource directories are usually
    `harnessGlobs` (`**/src/main/resources/application*`,
    `**/src/test/resources/**`), so a candidate change there is refused
    anyway, but an existing file with such a reference in a non-harness path
    is not detected.

Each dependency that reads the property is recorded as a version change from
the property's base value to its new value, with `property` set to its name.
The overlay therefore resolves exactly those coordinates through the
repository manager, and the reviewer sees each one
(`pom.xml g:a via property name 1.9 -> 1.10.0`). A property read by a plugin
version stays harness, like a literal plugin version, except in a platform
version move.

<a id="platform-version-moves"></a>
*Platform version moves* (issue #1499). A platform such as Quarkus is
upgraded through one property that both its BOM import and its build plugin
read:

```xml
<quarkus.version>3.32.1</quarkus.version>
...
<dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId>
  <version>${quarkus.version}</version><type>pom</type><scope>import</scope></dependency>
...
<plugin><groupId>${quarkus.platform.group-id}</groupId><artifactId>quarkus-maven-plugin</artifactId>
  <version>${quarkus.version}</version></plugin>
```

Moving the BOM alone does not build: the old plugin cannot read the new
platform's model. So the property moves the BOM and the plugin together.
Such a change is accepted (`project/pomplatform.go`) when all of these hold:

- exactly one property changes, from coordinate text to a literal release,
  and nothing else in the POM changes, not even a literal dependency version;
- its name is a plain version property, as above, or ends in `.version` in a
  namespace plugins read as parameters: `surefire.`, `failsafe.`, `jacoco.`,
  `sonar.`, `quarkus.` or `kotlin.` (so `quarkus.version` qualifies, and
  `quarkus.package.type` does not). Maven's and the JVM's own namespaces
  (`project.`, `maven.`, `java.` and the rest of the list above) and the
  reserved names stay refused;
- in both POMs the property is defined exactly once, in `project/properties`,
  and every mention of its name is exactly `${name}`, the whole `version`
  leaf of either at least one BOM import (a dependency of
  `project/dependencyManagement/dependencies` with one `scope` `import` and
  one `type` `pom`) or at least one plugin of `project/build/plugins` or
  `project/build/pluginManagement/plugins`. A plain dependency, a profile,
  another property, a plugin configuration or any other reader refuses it;
- every such BOM and plugin has one `groupId` and one `artifactId`, each a
  literal or `${p}` for a property `p` defined exactly once in the whole POM,
  in `project/properties`, with a literal value (not built-in, reserved or
  the moved property). All of them share the BOMs' `groupId`, so a plugin
  without a `groupId` (`org.apache.maven.plugins`) or of another group refuses
  it;
- no other file of the candidate tree reads the property, as above.

Relaxing the reserved namespaces is safe for this shape only. They are
reserved because a plugin may read a project property by name, without any
`${...}` in the POM, as a parameter or, for Quarkus, as build configuration.
A name that ends in `.version`, holds a release and is read only as the
version of the platform's own BOM and plugins can only select a release of
that platform, which is what the reviewer is shown. A property only BOM
imports read is a plain property version update and keeps refusing these
namespaces.

Each BOM is recorded as a managed `bom` change and each plugin as a change
with `plugin` set, all with `property`. The reviewer sees
`pom.xml io.quarkus.platform:quarkus-maven-plugin ... via property
quarkus.version 3.32.1 -> 3.33.5`, and the overlay resolves the candidate's
dependencies under the new BOM from coordinates, without running the
candidate's plugin
([candidate overlays](../operations/dependency-cache.md#candidate-overlays)).

<a id="advised-dependency-overrides"></a>
*Advised dependency overrides* (issue #1531). When the admitted issue's
body carries exactly one marker
`<!-- ai-sdlc-advised-override: <manifest> <groupId>:<artifactId>:<version> -->`
(filed by the [vulnerability intake](vulnerability-intake.md#advised-dependency-overrides)),
one more pom.xml change is accepted, for the pom.xml the marker names only
(`project/pomoverride.go`): `project/dependencyManagement/dependencies` gains
exactly one dependency with exactly the marker's literal `groupId`,
`artifactId` and release `version`, `type` `pom` and `scope` `import`, no
attributes and no other child, placed before every BOM import of the base;
the base lists at least one BOM import and not that BOM, and nothing else in
the POM changes. Like every POM comparison, both files must be well-formed.
Outside the root element only literal whitespace and comments are allowed;
a CDATA section or a character reference there is refused, even though it
decodes to whitespace. A second marker, even a malformed one, or a marker
anywhere but on a line of its own refuses. The change is recorded as a managed `bom`
change with `added` set (`from` empty), so the overlay resolves the candidate
POM's BOM imports in order, the override first, and the reviewer is told the
import was accepted only because the issue names it. It is never an upgrade
for the dependency maintenance rule, so the pass needs a test that fails on
the base code. The rules do not check what that test asserts, so the reviewer
is asked to check that it asserts the resolved version. Without
the marker every decision is unchanged. Accepting the override is a rules
change, `decide/v13`: as with every rules version, work signed under
`decide/v12` is not carried forward after the upgrade, so upgrade with no
lane in flight or re-label the affected work.

The decision summary lists every change as `dependencyVersionChanges`
(`path`, `groupId`, `artifactId`, `managed`, `bom`, `from`, `to`, which
is empty for a removal, `property` for a property version update,
`added` for an advised override's import, and
`plugin` for the plugin of a platform version move; each is omitted otherwise,
so literal changes and their digests are unchanged). `bom` marks a managed dependency with scope
`import`: moving it moves every version the BOM manages, and the reviewer's
note says so. The field is omitted otherwise, so other summaries and their
digests are unchanged. The reviewer gets an optional note (at most about
4 KiB, dropped when the review body would not fit) that names each change
(`pom.xml org.apache.commons:commons-text 1.9 -> 1.10.0`) and asks whether it
is the update the issue requests. A version update never counts as a changed
test, even when `testGlobs` match the POM, and the cross tree keeps the base
POM. The other rules still apply: the candidate
needs a changed test that fails on the base code, and its runs stay offline.
A release that is missing from the base cache and from the candidate's
[overlay](../operations/dependency-cache.md#dependency-version-updates) fails
the candidate run. When the run fails only at dependency resolution, the
verifier stops with `candidate-dependencies-unavailable`
([missing-dependency rule](#missing-dependency-rule-decidev6-issue-1082));
otherwise it refuses the candidate as `candidate-failed`.

*Gaming.* The update changes only which release of an already declared
artifact Maven resolves, from read-only volumes that a trusted stage filled.
Candidate code never resolves anything with network access. A plugin or
parent version, a property that anything but a dependency version reads, a
repository, a new dependency or a scope change could change what the build
runs or reaches, so each one stays harness. A property version update grants
nothing a literal update of the same dependencies would not, within what
can be checked. In this POM, the property reaches only those `version`
leaves. No in-tree ancestor's inherited build mentions it, and the update is
refused when an ancestor lies outside the tree. No other POM reads the
inherited value. The residual risks are a plugin that reads a
version-named, non-reserved property by name without any `${...}`, and a
filtered resource that the byte search above cannot see; the
rules in the list above narrow both, but no POM-level check can enumerate
every plugin parameter.
Reading both sides strictly guards against a parser differential: a file that
is valid for Maven but that `encoding/xml` reads otherwise is refused, never
reinterpreted.

*Upgrade.* The rule changes the decision rules, so `RulesVersion` was
`decide/v3`; the property version update makes it `decide/v4`. Commands
signed under an older rules version no longer verify. Drain the inner loop
first, as for any rules-version bump. The runner is unchanged.

*Operator log.* A `harness-changed` refusal names its kind in the stop line:
`refused-harness-changed harness=dependency-key-file` when the refused
change is to a file only `keyGlobs` make harness (a POM change that is not an
accepted dependency version update, or one whose property reaches another
file), and `harness=harness-glob` when a `harnessGlobs` path changed. The
refused change adds no coordinates to the overlay (other, accepted version
updates of the same candidate still do). So the operator-only excerpt that
follows often shows Maven failing offline on the refused change's release
(`Cannot access central in offline mode`). That is a consequence of the
refusal, not its cause.

<a id="dependency-maintenance"></a>
### Dependency maintenance (`decide/v5`, issue #1088)

A routine dependency upgrade ("upgrade X to 2.25.0", the change Dependabot or
Renovate proposes) cannot produce a test that fails on the base code and
passes on the candidate. Under the rules above, it always ends
`no-test-change` or `no-failing-test`, even when it compiles and every test
passes. This was observed live on a property bump of
`quarkus-openapi-generator-server` in `rest-villains`. A vulnerability fix can
still pass the normal way, because its regression test asserts the safe
version.

The **dependency maintenance rule** lets such a candidate pass. It is off by
default and is **installation policy only**: the installer's
`--verification-dependency-maintenance` (chart value
`verificationDependencyMaintenance.enabled`). The chart renders it as
`AI_SDLC_VERIFICATION_DEPENDENCY_MAINTENANCE=true` in the shared
configuration, which both the verifier (decision, review, handoffs) and the
release manager (publication, merge) read. The project manifest cannot enable
it, so a repository can never relax its own gate. The chart and installer
require verification mode and independent review. With the rule on, the
candidate passes with the reason `dependency-maintenance` only where `Decide`
would refuse it with `no-test-change`, and only when all of these hold:

1. **the candidate changes no test file at all**: nothing added, modified or
   deleted under `testGlobs`, test resources included. The repository's
   existing suite, unchanged, is the only evidence, so the candidate cannot
   rewrite it (gutted assertions, a `junit-platform.properties` or
   `META-INF/services` extension, a test `application.properties` disabling
   a feature). A test file outside `testGlobs` is a non-test change and
   refuses under condition 2;
2. every other change is an accepted dependency version update (literal or
   property, `Change.VersionOnly`, the same rule as above), with no other
   source change, added or deleted non-test file, or harness change;
3. at least one dependency version changes, and **every change is an
   upgrade to a strictly newer release** (`repositorytests.Upgrade`). Both
   versions must start with a dotted numeric release and keep the same
   qualifier (`3.2.0.Final` to `3.2.1.Final`, `32.1.2-jre` to `33.0.0-jre`),
   and the new numbers must be greater. A downgrade, a removed pinned
   version, an equal release, a changed qualifier or versions that cannot be
   ordered refuse;
4. the candidate runs mounted the sealed
   [candidate overlay](../operations/dependency-cache.md#candidate-overlays)
   resolved from those changes' coordinates. A candidate whose new release
   needed no overlay is refused as before;
5. the manifest declares a JUnit report. The baseline and the cross run
   (here the base code itself) exit zero, every candidate repetition agrees
   and exits zero, and the candidate's report lists at least one passing
   test and no regression. The version changes fit the existing bound (32);
   a larger update already is `harness-changed`.

A candidate that changes a test file is never a maintenance candidate: it is
decided by the normal rules and needs a test that fails on the base code.
Every earlier refusal applies unchanged and in the same order
(`incomplete-evidence`, `invalid-delta`, `harness-changed`, `test-deleted`,
`uncertain`, `candidate-failed`, `no-cross-report`, `regression`), and so does
the analysis rule (`candidate-analysis`). The one difference is a candidate
that qualifies under conditions 1 to 4. Its runs are evaluated instead of
being refused at once with `no-test-change`, so a broken upgrade reads
`candidate-failed` and a regression reads `regression`. If it then misses a
condition, the refusal is `no-test-change` as before. A base failure that
happens to turn green never passes it by the fail-to-pass rule.

**What the decision says.** A maintenance pass is `{"passed":true,
"reason":"dependency-maintenance"}`, with `"dependencyMaintenance":true` in its
summary. The behavior proof binds both, and they must agree. A maintenance
pass is also valid only while the installation enables the rule
(`verificationflow.ValidBehaviorProof`). If the operator turns the policy
off, review, publication and merge of such passes stop, including a
published one that is not merged yet. The rule shows up in these places:

- the operator log: `verification reconciliation: behavior-verified
  dependency-maintenance`;
- the independent reviewer's input: it is told this verification passed in
  dependency maintenance mode, without a failing test. That shows only that
  the existing tests still pass, not that behaviour is unchanged where they
  do not reach, nor that the update is the one requested or safe. The
  dependency note also flags any change that is not an upgrade (for passes
  by the normal rule);
- the signed publication command (`verificationMode`, omitted otherwise, so
  other commands keep their bytes and IDs);
- the pull request body: `Verification mode: dependency maintenance
  (installation policy). ...`.

A decision without the rule encodes exactly as before. The flow console's
verification verdict does not name the mode yet: the journal it reads keeps a
passed verification's reason empty by schema (follow-up #1090).

**Security argument.** The candidate can change nothing but dependency
versions, and only to newer releases. The version-update grammar admits
nothing but the release of a declared dependency, and its coordinates are
re-derived by the verifier from the base and candidate POMs, never taken from
the candidate. The overlay holds only those coordinates' releases, resolved
by the trusted stage through the repository manager. The evidence is the
repository's own unchanged suite, run offline: a broken or missing release
fails it, and the candidate cannot weaken it. The rule trusts the manifest's
`testGlobs` and the version-update grammar, as the other rules do; the
project manifest is bound by the installation's authority policy. What the
rule cannot show is behaviour the existing tests do not cover, nor that this
is the update the issue asked for and that the release is trustworthy.
Fail-to-pass could not show that for an upgrade either. The reviewer, told of
the mode, and the operator who enabled the policy keep that judgement.

**Upgrade.** The rule changes the decision rules, so `RulesVersion` is
`decide/v5`. Commands signed under `decide/v4` no longer verify. Drain the
inner loop first, as for any rules-version bump. With the policy off,
`decide/v5` decides exactly as `decide/v4`.

### Missing-dependency rule (`decide/v6`, issue #1082)

A dependency version update can need an artifact that neither the base cache
nor the candidate's overlay holds. For example, a Quarkus extension's
`-deployment` artifact is resolved by the Quarkus bootstrap at build time, and
no POM names it. The offline candidate run then fails before any test runs.
Before `decide/v6` that failure was refused as `candidate-failed`, so
[verification repair](../operations/verification-repair.md) spent the
issue's single repair on a failure no generation can fix (quarkus-super-heroes
#35: the repair failed the same way).

The candidate is now named `candidate-dependencies-unavailable`, instead of
`candidate-failed`, when all of these hold:

1. the manifest declares a JUnit report (`verification.result.junitPath`);
2. the baseline exits zero, so the base cache resolves the base tree;
3. the delta carries at least one accepted
   [dependency version update](#dependency-version-updates). Only a POM
   change makes the candidate resolve anything the baseline did not;
4. every candidate repetition exits non-zero, but not with 124 (timeout),
   125 (a command that could not run) or 128 and above (killed by a signal,
   since `decide/v8`). Its output must name an artifact missing from the
   offline cache on a line the capture kept whole, cut no such line (since
   `decide/v8`), and show no sign of a compiler error. The
   runner reports this as the result's `missingDependencies`, read from the
   same fixed strings that the CI tool's `maven-build-test` and
   `maven-dependencies` tasks grep for their `missingDependencies`. A test
   holds the two sets equal, so build_test and verification agree. The
   strings are Maven's `has not been downloaded from it before` and the
   Quarkus bootstrap's `could not be resolved from the available Maven
   repositories`;
5. no test in the candidate's report fails. Tests of another module that
   resolved and passed do not matter.

The outcome is an infrastructure stop, not a refusal:

- the verifier stops the verification as `uncertain`, like
  `dependencies-unavailable` before the runs, and records no decision, no
  failure record and no refusal fact. Verification repair therefore never
  sees it, and the issue keeps its repair;
- the operator log shows the reason, followed by the failed runs' sanitized,
  operator-only excerpts, which name the missing artifact. The metric
  `ai_sdlc_stops_total` uses the same stage:

  ```text
  verification reconciliation stopped safely: candidate-dependencies-unavailable
  verification diagnostic (operator only, untrusted repository output): run=candidate repetition=1 exitCode=1 output="..."
  ```

- the flow console shows the verification as stopped safely (`uncertain`)
  with cause `candidate-dependencies-unavailable`. Since migration 0069 the
  verification stop record carries this one decision on an uncertain stop
  (issue #1092); every other uncertain stop still records none;
- the work can be retried after the overlay is completed. Today that means
  an operator or the trusted resolution stage resolves the missing artifact
  ([candidate overlays](../operations/dependency-cache.md#candidate-overlays)).
  The [retry runbook](../operations/verification-repair.md#retry-or-close-after-an-infrastructure-stop)
  says how to retry and what happens to the work item, which stays open
  until then.

*Gaming.* The candidate's code runs in the candidate run, so it can print a
missing-dependency line. The rule cannot make anything pass: both outcomes
stop the work and the candidate is never delivered. A retry before the
overlay changes stops the same way. A forged line only trades the
candidate's own repair attempt for a safe stop that the operator sees,
together with the run's excerpt. To get there, a candidate with a real failure
must also keep every failing test out of the report (a test that fails is
reported) and change a dependency version, which is a reviewed POM change.
The opposite error is a genuine missing artifact classified as
`candidate-failed`, for example when the output capture cut the line before
the marker or a compiler error appears next to it. That error only spends the
repair, as before. Without a report, nothing tells a test that ran from one
that did not, so the rule does not apply. Such a refusal is not repairable
anyway, because repair requires a report. Of the two errors, the rule
therefore prefers the one that cannot hide a failure behind a pass: it falls
back to `candidate-failed` whenever the evidence is incomplete.

*Precision (issue #1092, `decide/v8`).* "Incomplete" is now strict about two
cases the first version still admitted:

- a marker line longer than the capture's per-line bound (1024 bytes) is cut.
  Its tail, which could hold anything, is gone, so a cut marker line no
  longer counts, even next to a whole one;
- a run killed by a signal after it printed the line (exit 128 and above,
  for example 137 after an OOM kill, or 143 after SIGTERM) may have failed
  for that reason, so it no longer counts.

One imprecision stays, and it costs yield only. The Quarkus bootstrap's
message is a disjunction: "either its POM could not be resolved from the
available Maven repositories or the artifact does not have any dependencies
...". So the marker also matches a deployment artifact that resolved but is
broken (it declares no dependencies). Such a candidate is stopped as an
infrastructure outcome instead of being repaired once. The stop passes
nothing, and the operator's excerpt names the artifact, so the operator can
tell the two cases apart (an artifact present in the overlay or the cache is
the broken case) and close the work instead of retrying it.

**Upgrade.** The rule changes the decision rules, so `RulesVersion` is
`decide/v6`. Commands signed under `decide/v5` no longer verify, so drain the
inner loop first. The runner's result gains `missingDependencies`, so the
verifier and mailbox images must come from the same revision, as they already
must. No schema, chart value or installer option changes. The CI tool's maven
tasks also count the Quarkus form as `missingDependencies` once they are
reinstalled, so build_test runs its
[base-dependency check](../operations/verification-repair.md#dependency-upgrades-and-build_test) for that failure
too.

### Already-satisfied rule (`decide/v7`, issue #1100)

An issue can ask for behaviour the base code already has. In
quarkus-super-heroes #43 (2026-12-08) the issue asked for an endpoint that
already existed on the default branch. The candidate added only tests,
which passed on the base code. Before `decide/v7` that candidate was
refused as `no-failing-test`, a repairable missing-tests refusal, so
[verification repair](../operations/verification-repair.md) spent the issue's
single repair asking for a test that fails on the base code. No such test
exists when nothing is missing, so the repair was refused the same way
(two full generation and verification attempts, about 19 minutes).

The candidate is now named `already-satisfied`, instead of
`no-failing-test`, when all of these hold:

1. the manifest declares a JUnit report (`verification.result.junitPath`);
2. the candidate changes at least one test file and nothing else: no
   non-test file, not even an accepted
   [dependency version update](#dependency-version-updates). A deleted test
   file or a harness change is refused earlier;
3. the baseline, the cross run and every candidate repetition exit zero,
   with no regression and no test failing on the base code;
4. at least one test is new (in the candidate's report but not in the
   baseline's) and passes on the candidate, and every such new test also
   passes on the base code: it is in the cross report with status pass. A
   new test skipped or missing there proves nothing, so the refusal stays
   `no-failing-test`. Since `decide/v12` a test file the candidate modified
   only by adding lines, whose tests all ran and passed on the candidate and
   on the base code, is evidence too, without a new test
   ([added assertions](#weakened-tests-are-no-evidence-added-assertions-are-decidev12-issue-1337));
5. no test was weakened (since `decide/v12`, issue #1337; see
   [weakened tests are no evidence](#weakened-tests-are-no-evidence-added-assertions-are-decidev12-issue-1337)).

Condition 4 is not a safeguard. For a test-only candidate,
`BuildTrees` makes the cross tree identical to the candidate tree (the base
revision plus the candidate's test files, which is the whole delta). So
"every new test also passes on the base code" holds whenever the candidate
run is green; it only filters a flaky or nondeterministic difference between
the two runs.

Any other `no-failing-test` refusal stands. In particular, a candidate with
a non-test change keeps it: the change did something its tests do not
show, and the repair's fixed feedback asks for the missing failing test.
Without a report nothing tells a new test from an existing one, so the rule
does not apply.

The outcome is a refusal that names an outcome rather than a defect:

- the verifier records it like any decision refusal (`comparison-failed`,
  with decision `already-satisfied` in the verification stop record), but
  with no failure record and no refusal fact. Verification repair therefore
  never sees it, whatever the installation enables: a repair generation
  cannot add behaviour the base code already has;
- the operator log names the outcome without the `refused-` prefix, and the
  metric `ai_sdlc_stops_total` uses the same stage. No diagnostic lines
  follow, because every run passed:

  ```text
  verification reconciliation stopped safely: already-satisfied
  ```

- the [flow console](../operations/flow-console.md) shows the verification
  verdict as `stopped-safely` with attribute `decision=already-satisfied`,
  so the flow's category is `verification-stopped` and its cause
  `already-satisfied`. It raises no andon incident;
- the requester learns it from the operator. The only component that writes
  to an issue is [admission feedback](../operations/admission-feedback.md),
  which comments on admission decisions only; no component posts
  verification outcomes, and this rule adds no forge write. The work item
  ends without a pull request. An operator who reads the cause confirms that
  the behaviour exists and closes the issue, or rewrites it if the
  generator missed what was asked. A later outcome comment would reuse
  admission feedback's fixed-template, off-by-default design.

**`already-satisfied` is evidence, not proof.** The rules cannot tell
whether the new tests check the requested behaviour. All of these also
qualify:

- a generator that writes trivially true or unrelated tests;
- a candidate that only renames a test class: its tests are new by identity;
- one trivial new test next to `@Disabled` ones: a skipped test is neither
  required nor counted.

The operator's confirmation, before the issue is closed, stays the final
safeguard. Since issue #1102 the independent reviewer is asked first.

**Reviewer confirmation (issue #1102).** Only an installation with
verification repair enabled wires the reviewer; there the verifier puts an
`already-satisfied` decision to the independent reviewer before it records
the stop. The question is fixed (worded since issue #1337 to cover a
modified test file):

> Does the candidate's change to the test files add tests or assertions
> that, run against the existing code, prove the issue's acceptance
> criteria hold?

The reviewer reads the signed issue's title, acceptance criteria and body and
the candidate's changed test files (all of the delta): an added file as
every line prefixed `+` (`ADDED`), and a modified file as unified diff hunks
(`MODIFIED`, three lines of context) against its content in the verified base
tree. Every content line starts with `+`, `-` or a space. A file line or
path that holds any other line break (a lone CR, which Java also ends a line
at, U+0085, U+2028 or U+2029) or a control character other than a tab makes
the question incomplete. So file content cannot forge a file or hunk header,
even for a reader that breaks lines at CR. The reviewer sees every changed line or
is not asked: if a file's rendering is over its bound (24 KiB), all of them
are over the total (64 KiB), a file is not UTF-8 text, holds such a
character, or a diff is too large to compute, nothing is cut or left out. The question is incomplete, the
verifier logs `already-satisfied review not asked: question incomplete` and
the answer is `uncertain`. The fixed text states what was established, a
sentence chosen by evidence kind (a new test passed on the base code, or
lines added to existing test files, whose mapped tests passed), tells the
reviewer to judge only what the candidate added and to answer NO for an
addition that would not run as a test or asserts nothing. One bounded call
goes to the installed reviewer model, through the same loopback gateway and
credential the review controller uses, with the reviewer profile's model and
call window. No pod runs and no run output is sent. The answer must end in
exactly one `ANSWER: YES` or `ANSWER: NO` line.

**Only a confirmation resolves (issue #1337).** The decision carries its
evidence kind (`Summary.AlreadySatisfiedEvidence`): `new-tests` (a new test
identity passes on the base code, the `decide/v7` evidence) or
`modified-files` (no new identity; the [added-assertion evidence](#weakened-tests-are-no-evidence-added-assertions-are-decidev12-issue-1337)).
The stop the verifier records:

| Reviewer | `new-tests` | `modified-files` |
| --- | --- | --- |
| `ANSWER: YES` (`confirmed`) | `already-satisfied` (resolved) | `already-satisfied` (resolved) |
| `ANSWER: NO` (`disagreed`) | `no-failing-test`, no failure record: not repaired | `no-failing-test` with the canonical empty summary: repaired once, exactly as `decide/v11` |
| anything else (`uncertain`) | `no-failing-test`, no failure record: not repaired | the repairable `no-failing-test`, as `decide/v11` |
| not asked (`not-asked`: verification repair off) | `no-failing-test`, not repaired (no installation without verification repair repairs) | `no-failing-test`, not repaired, as `decide/v11` |

So the flow console and the [delivery funnel](../operations/flow-console.md#delivery-funnel)
count `already-satisfied` as resolved only when the reviewer explicitly
confirmed it; every unconfirmed decision is an unresolved
`verification-refused` stop. Before issue #1337, `uncertain` and an
installation without verification repair recorded the resolved
`already-satisfied` stop on the rules' evidence alone.

The stop record keeps the reviewer's outcome and the evidence kind
(`verification_stops.review` and `evidence`, migration 0079, issue #1371),
the values the stop log prints. With admission feedback enabled, an
unconfirmed decision that ends the lane gets the fixed
[`already-satisfied-unconfirmed`](../operations/admission-feedback.md#already-satisfied-but-unconfirmed)
stop comment instead of the generic `verification-refused` one: the tests
already pass on the current code, so the author either closes the issue or
adds a criterion that fails today.

`uncertain` covers a missing reviewer configuration, an unavailable gateway,
a failed or timed-out call, an answer with no answer line or with both, and
a command too close to its expiry (30 seconds are kept for recording the
stop). The pods are removed before the question, and the verification
claim is renewed while the reviewer answers, so a stop is recorded only
under the live claim and current authority; a claim that cannot be renewed
stops the verification as uncertain (`already-satisfied-review-renew`).

The reviewer is untrusted model output used only to confirm. Its answer
selects between two refusals; it can never make a candidate pass, never adds
a failure record to any refusal, and its text is never logged, stored or
passed on. Issue and test text inside the question are delimited untrusted
blocks. A prompt injection in a test file can at most make the reviewer say
YES: a resolved `already-satisfied` stop that refuses the candidate, which
the operator confirms before closing the issue.

**No repair after an unconfirmed new-test decision (issue #1337).** Until
issue #1337 a disagreement with a `new-tests` decision was the repairable
`no-failing-test`. A repair asked for a test that fails on the base code
cannot add behaviour the base already has, and when the reviewer is right
that the new tests miss the criteria, the work needs a rewritten issue or an
operator, not a second generation from fixed feedback. So such a stop is not
repaired. The trade-off: when the requirement really is unmet and the
generator wrote irrelevant new tests, the one repair that might have found
the work is no longer spent; the flow stops unresolved for the operator.
`modified-files` evidence is weaker (see below), so an unconfirmed one keeps
`decide/v11`'s repair. A `no-failing-test` refusal decided by `Decide`
itself, for example one with a non-test change, keeps its repair.
The question is asked at most once per verification: a verification claim
is never reclaimed.

The log line names the outcome and the evidence kind after the stage, and
`ai_sdlc_already_satisfied_reviews_total{outcome}` counts each answer (not
`not-asked`) ([metrics](../operations/metrics.md)):

```text
verification reconciliation stopped safely: already-satisfied review=confirmed evidence=new-tests
verification reconciliation stopped safely: refused-no-failing-test review=disagreed evidence=modified-files
verification reconciliation stopped safely: refused-no-failing-test review=not-asked evidence=new-tests
```

The rate of `already-satisfied` stops, and how often the reviewer disagrees
with them, is the signal to watch for a generator that games the rule with
passing tests: an installation runs one generator model at a time, so read
the counter against the installed model.

*Gaming.* The rule passes nothing: both `already-satisfied` and
`no-failing-test` refuse the candidate, so it is never delivered. A
generator that writes only passing tests, to escape a repair or because it
did not find the work, costs at most the one repair the issue would
otherwise have had, and the stop is named in the operator log and the flow
console. Since issue #1337 it is counted as resolved only on the reviewer's
explicit confirmation, and the operator's confirmation before closing the
issue stays the final safeguard; the work can be requested again.

**Upgrade.** The rule changes the decision rules, so `RulesVersion` is
`decide/v7`. Commands signed under `decide/v6` no longer verify, so drain the
inner loop (no verification queued or claimed) before upgrading. The
reviewer confirmation (issue #1102) changes no rule: it runs after `Decide`,
in the verifier.
Migration 0067 lets the verification stop record carry the new decision. It
only relaxes a check, so a configuration upgrade may apply it
(`store.RelaxationMigrations`). A verifier running against a schema without
it still records the refusal, but not its stop record, and the flow console
then shows no decision for it. The verifier, migrator and flow console images
must come from the same revision. No chart value or installer option
changes.

### Weakened tests are no evidence, added assertions are (`decide/v12`, issue #1337)

`already-satisfied` reads a test-only candidate whose new tests pass on the
base code as evidence that the behaviour exists. A test-only candidate can
also make the suite pass on the base code by weakening it: deleting a test
method that fails there, disabling it, or rewriting an assertion in place
(the test keeps its identity and its pass). Since `decide/v12` such a
candidate is never `already-satisfied`; it keeps the `no-failing-test`
refusal and its repair, exactly as before `decide/v7`. Condition 5 of the
rule holds only when all of these hold:

- every test of the baseline report is in the candidate's report: a test
  the candidate removed is gone whatever its baseline status (removing a
  passing one already is a `regression`);
- no test that ran on the baseline (pass or fail) is skipped on the
  candidate: a disabled failing test is no evidence (disabling a passing one
  already is a `regression`). A test skipped on both stays neutral;
- no test file the candidate modifies lost a non-blank line of its base
  content (`Change.RemovesLines`, set by `BuildTrees` from the base file and
  the candidate file). The check counts lines, ignoring trailing whitespace,
  line endings, blank lines and moves, and reads no language. A rewritten
  assertion, a renamed import or a deleted check all count, so it errs
  towards refusing the name, never towards granting it. An added file never
  removes a line.

**Added assertions are evidence for the reviewer.** Before `decide/v12`
condition 4 needed a new test identity. quarkus-super-heroes #94
(2026-12-16) asked for a limit the base already enforced after #88. The
candidate added an assertion inside an existing test method of the
existing test file, so no identity was new; `Decide` refused it
`no-failing-test`, the reviewer gate never ran, and the repair regenerated
the same shape (verifier log of the repaired attempt: `2026/12/16 19:59:40
verification reconciliation stopped safely: refused-no-failing-test`, with
no `review=` detail; generator trace: one edit of one test file, then one
`build_test`). Since `decide/v12` condition 4 also holds, without a new
test, as `modified-files` evidence (`modifiedEvidence`), when every
modified test file:

- only gained lines (`Change.RemovesLines` is false, see above) and gained
  at least one non-blank line (`Change.AddsLines`). A change only to line
  endings, trailing whitespace or the final newline is ignored: it gains no
  line, so it is never `modified-files` evidence;
- has at least one test in the candidate run whose class maps to the file
  (the same class-to-file mapping as `Summary.ExecutedTestFiles`) and to no
  other changed test file, nor to another file of the candidate tree, such
  as an unchanged class with the same fully qualified name in another
  module (`Change.SharedClassKeys`, set by `BuildTrees` from the tree);
- has every such test passing on the candidate and in the cross run (the
  base code with the candidate's test files).

This shows only that the modified files' tests ran and passed on the base
code. It does **not** show that an added line ran or asserts anything: a
per-test report records one status per test, so a method the framework does
not run (no `@Test`, or a JUnit 4 annotation in a JUnit 5 project), a
commented-out assertion, an assertion inside a catch-all, after an early
return or in a helper nothing calls, and an added comment all qualify
exactly like a real assertion. That is why `modified-files` evidence is
recorded as `already-satisfied` only on the reviewer's explicit
confirmation, with every changed line of the file shown as diff hunks, and
otherwise keeps `decide/v11`'s repairable `no-failing-test` (see
[only a confirmation resolves](#already-satisfied-rule-decidev7-issue-1100)).
Without verification repair no reviewer is asked, so the #94 shape stays a
`no-failing-test` refusal there.

A modified file with no test that ran (a helper, a fixture, a report shape
whose class does not map to a path, such as a Go package or a pytest
class), a class another file shares, a test there that was skipped or
missing in either run, a blank-line-only addition, or a run without classes
leaves the evidence unproven, and the refusal stays `no-failing-test` as
before. New tests in added files are read as in `decide/v7`; when a new
test identity passes on the base code, the evidence is `new-tests`.

The weakening checks are fail-closed: they only remove the
`already-satisfied` name and keep the repairable `no-failing-test`. Neither
kind of evidence makes a candidate pass. Nothing in `Decide` involves a
model: a comparison of test identities, statuses and classes, and line
counts over the delta. The only model involvement is the existing reviewer
gate, whose answer can only confirm.

What the rules cannot see is listed above, and also a test whose body was
weakened by adding lines only (an early return) for `new-tests` evidence;
the reviewer's confirmation and the operator's confirmation before closing
the issue are the safeguards.

**Upgrade.** `decide/v12` changes the recipe revision, so work signed under
`decide/v11` is rejected or skipped after the upgrade at every later stage
that checks it, not only verification: a passed verification still waiting
for review, publication or merge, or a pull request already opened from
it, is not carried forward, and nothing converts its evidence. Upgrade with
no lane in flight (no work item between admission and merge), or re-label
the affected work afterwards, as for `decide/v11`
([independent review](../operations/independent-review-controller.md)).
The signature check is not relaxed. No schema, chart value, installer
option or image contract changes beyond the verifier's revision.

### Rules `decide/v8` (issue #1092)

`decide/v8` narrows the [missing-dependency rule](#missing-dependency-rule-decidev6-issue-1082):
a candidate run killed by a signal (exit 128 and above) or whose output
capture cut a missing-dependency line no longer qualifies, so it stays
`candidate-failed`. Every other rule is unchanged.

**Upgrade.** Commands signed under `decide/v7` no longer verify, so drain the
inner loop (no verification queued or claimed) before upgrading. The runner
computes `missingDependencies` in the mailbox image, so the verifier and
mailbox images must come from the same revision, as they already must.
Migration 0069 lets the verification stop record carry
`candidate-dependencies-unavailable` on an uncertain stop. It only relaxes a
check and the stop record's writer policy, so a configuration upgrade may
apply it (`store.RelaxationMigrations`). A verifier running against a schema
without it still records the stop, without its decision, and the flow
console then shows the generic `uncertain`. The verifier, migrator and flow
console images must come from the same revision. No chart value or installer
option changes.

### Infrastructure kill rule (`decide/v9`, issue #1303)

A run the runner kills decided the candidate before `decide/v9`. The runner
turns a command that outlives `timeoutSeconds` into exit code 124, and an
out-of-memory kill usually reaches it as 137 (a shell) or as a failed build.
A killed candidate run was then the repairable `candidate-failed`, a killed
cross run the repairable `no-failing-test` (its partial report shows no
failure) or `no-cross-report`, and a killed baseline left a partial report
against which regressions were counted, so a candidate could pass. Since
verification runs two Maven modules and their integration tests inside
Kata, close to the 600-second schema maximum, a timeout became likely, and
each one spent the issue's single repair on misleading feedback.

Now the runner reports what it observed, and the rules stop on it:

1. `timedOut` (result line, exit code 124 only): the runner's own deadline
   killed the command. A command that exits 124 by itself is not marked;
2. `outOfMemory` (result line, failed runs only): the `oom_kill` counter of
   the tests container's cgroup v2 `memory.events` grew across the run. It
   counts every process of the cgroup and its descendants that any
   out-of-memory killer killed. Without a readable counter before and after
   the run nothing is observed, so that run is decided as before. An exit
   code alone never sets it;
3. after the delta refusals (`invalid-delta`, `harness-changed`,
   `test-deleted`, `no-test-change`), which do not depend on the runs, any
   run with `outOfMemory` stops the verification as
   `verification-out-of-memory`, otherwise any run with `timedOut` as
   `verification-timeout`, whatever else the runs show. No later rule, the
   [dependency maintenance rule](#dependency-maintenance) included, decides
   on a killed run;
4. the candidate pod stops repeating after a killed repetition, so the
   candidate evidence may hold fewer than `repeat` runs, the last of them
   killed and no earlier one. Any other shortfall is `incomplete-evidence`,
   and the verifier's transport accepts fewer result lines only in that
   case.

The outcome is an infrastructure stop, exactly like
[`candidate-dependencies-unavailable`](#missing-dependency-rule-decidev6-issue-1082):
`uncertain`, with no failure record, refusal fact or repair; the stop record
names the decision (migration 0074), so the flow console shows the cause;
the operator log names the cause and the first killed run (`run=candidate
repetition=1`), followed by the failed runs' operator-only excerpts. Nothing
is retried automatically. The operator raises `timeoutSeconds` or
`verification.memory`, or waits for the cluster's load to ease, and gives
the issue a new revision
([runbook](../operations/verification-repair.md#retry-or-close-after-an-infrastructure-stop)).
An out-of-memory kill may also come from the candidate itself (a memory
leak, or a test that allocates without bound): check the excerpt and the
change before raising the limit, since a larger one only delays such a kill.

*Gaming.* The candidate's code runs in the cross and candidate runs, so it
can hang or exhaust memory. The rule cannot make anything pass: the stop
never delivers the candidate. A retry produces a new candidate, verified
from the start: a hang or a leak that it still contains is killed again. A
hang, deliberate or a genuine bug, only trades the candidate's own repair
attempt for a safe stop the operator sees, with the excerpt that
shows where the run hung. A printed 124 or 137 does nothing: only the
runner's observation counts, and the result line is the runner's, written
after the command and every process it started have ended.

**Upgrade.** Commands signed under `decide/v8` no longer verify, so drain the
inner loop (no verification queued or claimed) before upgrading. The runner
in the mailbox image writes the new result fields, and the verifier refuses
a result line with fields it does not know, so the verifier and mailbox
images must come from the same revision, as they already must (an older
verifier stops such a run as `uncertain` at `results`). Migration 0074 lets
the verification stop record carry the two decisions on an uncertain stop.
It only relaxes a check and the stop record's writer policy, as 0069 did, so
a configuration upgrade may apply it (`store.RelaxationMigrations`). A
verifier running against a schema without it still records the stop,
without its decision, and the flow console then shows the generic
`uncertain`. The verifier, migrator and flow console images must come from
the same revision. No chart value or installer option changes.

### Deterministic candidate collection failure precedence (`decide/v14`, issue #1832)

When a repository's baseline suite outgrows `timeoutSeconds`, a killed baseline
(or cross) run stops verification as `verification-timeout` (or
`verification-out-of-memory`) under `decide/v9` even when every candidate
repetition already failed immediately at test collection with a deterministic
syntax or import error in the candidate's own changed files. That turns a
repairable candidate defect into an infrastructure stop with no repair
feedback.

Since `decide/v14`, when `InfrastructureStop` fires on the baseline or cross
run, `Decide` returns the repairable `candidate-failed` instead of stopping as
infrastructure when **all** of these hold:

1. all `repeat` candidate repetitions completed (`len == repeat`) and none was
   killed (`InfrastructureKill() == ""`);
2. every candidate repetition exited non-zero, not by a timeout (124), a
   command that could not run (125), or a signal (128 or above), and reported
   no passing test;
3. every candidate repetition carries the same complete `CollectionError`
   (`Truncated == false`, non-empty `Files`, same `Kind` — `SyntaxError`
   including `IndentationError`/`TabError`, or `ImportError` including
   `ModuleNotFoundError` — and identical `Files` and `ExitCode`);
4. every file named in `CollectionError.Files` is a file the candidate added
   or modified (not deleted, not untouched, and not outside the workspace or
   inside a virtual environment).

Delta refusals (`invalid-delta`, `harness-changed`, `test-deleted`,
`no-test-change`) still apply first. When an infrastructure kill stop does
stand, the runner records the last observed progress percentage (`Run.Progress`,
0–100, operator-only diagnostic metadata never read by `Decide`) and the
verifier logs it in the stop detail (`run=baseline repetition=1 progress=49%`)
so operators can size `timeoutSeconds`.

*Gaming.* The rule can never make a candidate pass: it only turns an
infrastructure stop into a repairable `candidate-failed` refusal, and the
candidate is never delivered. A candidate that deliberately fakes a
`SyntaxError` or `ImportError` in its own changed files to avoid a timeout
stop only trades an infrastructure stop for a refusal and one repair attempt,
and any repaired candidate that avoids the collection error is still judged
against the full baseline and cross runs.

**Upgrade.** Commands signed under `decide/v13` no longer verify, so drain the
inner loop before upgrading. The verifier and mailbox images must come from
the same revision so both understand `Run.CollectionError` and `Run.Progress`.

### Executed test files (`decide/v11`, issue #1022)

`decide/v11` changes no outcome. It adds `Summary.ExecutedTestFiles`: the
changed test files of which the first candidate run's report has at least
one passing case whose recorded class maps to the file (the same mapping the
baseline noise rule uses). A changed file the runner skipped (an `*IT` class
outside Surefire, a disabled class), a helper or a fixture is not listed.
`Summary.ExecutedTestFilesUnmatched` is set when the report has passing
classed cases but none maps to a changed test file (a Go import path, a
pytest class). The independent review lets only listed files stand in for a
stronger level; same-level coverage does not depend on the list
([level substitution](../operations/independent-review-controller.md#level-substitution)).

### Baseline noise rule (`decide/v10`, issue #1317)

Before `decide/v10` a test that passed on the candidate and failed in the
cross run counted as fail-to-pass whatever the baseline showed. Since
verification runs Failsafe integration tests that start the packaged
application, such a test can fail because the application did not report
its start in time under load (quarkus-super-heroes#87: rest-villains
`UIResourceIT` errored with "Unable to determine the status of the running
process"). A test in a module the candidate never touched that failed that
way in the cross run (or in both the baseline and the cross run) and passed
on the candidate passed a candidate whose own tests failed nowhere.

With a report, a test that passes on the candidate and fails in the cross
run is no longer counted in `failToPass` when:

1. it already fails in the baseline report (`baselineNoise`): the base code
   fails it without the candidate's tests, so its cross failure says nothing
   about them;
2. it is in the baseline report and its class, as the candidate run recorded
   it, maps to none of the test source files the candidate adds or modifies
   (`crossNoise`). The test's own source is then the base code's in both
   runs, so a different result is either nondeterminism or an indirect
   effect of a changed test resource, helper or base class, and neither
   shows that the test checks the change. A modified test still counts.

A class maps to a changed test source file in two ways. A class-per-file
source (`.java`, `.kt`, `.scala`, `.groovy`, and a `.py` module, whose
classname is the dotted module path) maps through the same keys the
[compile-failure rule](#verification-with-the-repositorys-own-tests-repository-testsv1)
uses. A JavaScript or TypeScript source also maps when the classname is
the file's own path, or a trailing part of it (Vitest and Jest reporters
write `src/foo.test.ts`, relative to their root); the match is on whole
path components, so `oo.test.ts` does not map to `src/foo.test.ts`. Go and
pytest reporters never write a file path as the classname, so `.go` and
`.py` are not path extensions. Any other changed file, such as a test
resource, maps to nothing, so adding
`src/test/resources/.../UIResourceIT.txt` cannot bring a flaky, untouched
`UIResourceIT` back as evidence.

The trailing-part match can still over-attribute an untouched test's
cross-run failure to a file the candidate changed (issue #1321): a
basename-only JS classname (`foo.test.ts`) maps to a changed
`*/foo.test.ts`; a Python dotted suffix (`x.test_a`) maps to a changed
`*/x/test_a.py`; and the `.` of a classname folds to `/`, so a dotted
classname also maps to a same-named file of another language
(`tests.test_x` to a changed `*/tests/test_x.java`). Each case needs the
candidate to change a test source whose trailing components equal the
classname, and the reviewer sees that change in `changedTestFiles`.

New tests are read as before, and a test failing in the baseline was already
no regression. A candidate left without evidence is refused as the
repairable `no-failing-test`, also when the discarded test is one it
changed: a new test that fails on the base code answers it. The summary
carries both counts (omitted when zero, so other summaries are unchanged),
and the independent reviewer is told how many tests were not counted. An
empty baseline report (a base that does not build) makes every test new, so
neither exclusion applies; this is a known limit, not a change.

A baseline that fails only in an untouched test never refuses a candidate by
itself, before or after this rule: such a test is neither a regression nor
evidence. A flake in the candidate run stays `candidate-failed`, since one run
cannot tell it from a regression the candidate caused. Neither is an
infrastructure stop: unlike the [infrastructure kill rule](#infrastructure-kill-rule-decidev9-issue-1303),
the runner observes nothing, and the only signal is untrusted test output.
Lower the flake rate in the manifest instead (for Quarkus integration tests,
`quarkus.test.wait-time`; see
[project manifest installation](../operations/project-manifest-installation.md#run-the-tests-of-the-required-ci-check-integration-tests)).

*Fail-closed.* The rule only removes evidence: it can turn a pass into a
refusal, never a refusal into a pass. A candidate cannot produce baseline
noise, since the baseline runs the base code only; in the cross run, a
failure of an existing test it did not change is what the rule discards.
The cost is yield. These no longer count, so such a candidate gets the
repairable `no-failing-test` and needs a new failing test:

| Language | Evidence that no longer counts |
|---|---|
| any | a test the base code already fails, changed or not (a fix to a broken test, or an integration test that failed in both base code runs) |
| Go | a table case added to an existing test without `t.Run` (no new test identity; a Go classname is the package path); an existing test whose golden file under `testdata` changed while the test file did not |
| JavaScript, TypeScript | a modified existing `it()` whose reporter writes a classname other than the file's path |
| Python | a modified test method of a pytest class (its classname adds the class to the module path) |
| Java and other class-per-file languages | a resource-driven test whose resource changed but not its class; a test that fails on the base code only through a changed shared helper or base class; a class in a file named otherwise (a Kotlin file) |

**Upgrade.** Commands signed under `decide/v9` no longer verify, so drain the
inner loop (no verification queued or claimed) before upgrading. No result
line field, decision, migration, chart value or installer option changes.
The verifier and
reviewer images must come from the same revision, as they already must (the
reviewer decodes the summary strictly).

**Known limits, for the reviewer.** A test file can weaken assertions or define
its own entry point (for example `TestMain`). Rules cannot detect this; the
read-only reviewer receives the changed test files for that judgement.

## Sandbox

Status: in review (slice 6).

Each run (baseline, cross, candidate) is its own offline pod in the
`ai-sdlc-verifiers` namespace (single deny-all network policy, checked before
every effect) and the `ai-sdlc-offline` RuntimeClass (gVisor, `network=none`):

| Container | Image | Role |
|---|---|---|
| `install-runner` (init) | verifier | copies the static runner into a volume |
| `transfer` (native sidecar) | model mailbox | idles in `workspace-transfer hold`; the controller's exec target |
| `service-<name>` (native sidecar, optional) | pinned by the installation manifest | a backing service from `verification.services` (database, broker), reached on loopback |
| `tests` | toolchain pinned by the installation manifest | runs the runner, which runs the repository's command |

The candidate pod runs the command `repeat` times, each time on a fresh copy
of the verified tree.

- No service account token, no secrets, no service links, `restartPolicy: Never`.
- Non-root user, read-only root filesystem, all capabilities dropped,
  RuntimeDefault seccomp; `/tmp` is the size-limited scratch (HOME, TMPDIR).
- The tests container gets requests equal to the manifest's limits; a hard
  deadline covers the pull budget, ready wait, test timeout and margin.
- The repository command reaches the runner only through an immutable
  per-run settings ConfigMap, never the pod spec. The manifest may add a
  reviewed toolchain environment (`verification.env`, for example `PATH`).

**Backing services.** `verification.services` (at most 6) replaces Quarkus
Dev Services or Testcontainers, which need a container engine. Each service
is a native sidecar (an init container with `restartPolicy: Always`), started
after `transfer` and before `tests`. The kubelet stops it when the tests
container exits, so the pod still completes with the tests. Decisions:

- *Native sidecars, runner-side readiness.* The ordering and the clean stop
  come from native sidecars, which the pod already uses for `transfer`. The
  readiness check is not a kubelet probe. A kubelet TCP probe targets the
  pod IP, which the sandbox does not serve under `network=none`, and a
  probe would also add API defaults to the exact template comparison. Instead, the runner connects to
  `127.0.0.1:<port>` after verifying the tree and before any repository
  code runs, so the repository cannot open a port first.
- *Fresh state per pod.* Each run is a new pod with empty, size-limited
  `emptyDir` volumes, so baseline, cross and candidate never share service
  state. The candidate's repetitions share one set of services. Repetition
  1 always runs on fresh services, so the cross run and the first candidate
  run are unaffected. Later repetitions see what earlier ones left behind.
  Leftover state can make them disagree (`uncertain`, a possible false
  refusal). It can also make them agree when fresh services would not: a
  test may store a favourable result in repetition 1 and skip the flaky
  operation later. So shared services weaken the flakiness check of
  `repeat`. Fresh services per repetition would need one pod per
  repetition, a change to the effect ledger.
- *Fail closed.* A service that is not ready in time, exits or restarts
  fails the run as a transport failure, never as a decision. A service may
  be seen terminated only as a kubelet stop after the tests ended: it
  finished no earlier than the tests container, was not OOM-killed, and
  exited 0, 137 or 143. Otherwise its death could have made the tests fail,
  which the cross run would read as new failing tests on the old code
  (`observe-service`). The readiness port must open only once the service
  can serve.
- *Isolation.* Services inherit the pod's gVisor RuntimeClass, the missing
  token and service links, and RuntimeDefault seccomp. They run non-root
  (the namespace enforces Pod Security `restricted`) with every capability
  dropped, no privilege escalation and, unless the manifest opts out, a
  read-only root filesystem. They mount only their own volume. Images,
  arguments and environment come only from the installed manifest. `$` is
  refused so that Kubernetes expansion cannot change a reviewed value.
- *Budgets.* The pod deadline adds the longest `readySeconds` (at most
  180). Service requests equal their limits and are added to the verifier
  namespace quota for each of the three concurrent runs. The test timeout
  stays at 30–600 seconds. A manifest with services is refused
  (`ErrServiceBudget`) when the candidate run's deadline does not fit the
  signed command's 30-minute lifetime (`verification.MaxCommandAge`). That
  deadline is 600 s of pulls, import wait and margin, plus the longest
  `readySeconds`, `repeat` × `timeoutSeconds` and the analysis. Otherwise
  a run that could still finish would end as a failure. Manifests without
  services are not bounded this way, so their validity is unchanged.

- *Reusable definition.* `project.Service` holds no Kubernetes types.
  Only the repository-tests compiler turns it into a pod sidecar, so a
  Tekton task renderer can map the same manifest entry to Tekton `sidecars`.

**Sequence.** The controller:
1. imports the exact tree through the sidecar (verified workspace-bundle
   protocol), checking the receipt;
2. publishes a ready marker bound to the pod UID, source and tree.

The runner waits for that exact marker, verifies the tree digest again, waits
for the manifest's services (if any) on loopback, turns
non-dumpable (same-uid repository code cannot trace it or open its output),
runs the command, kills any leftover process (it is the pid namespace's init),
reads the report and prints one result line. No helper runs once the
repository's code may run. The controller accepts the result only from a
succeeded pod, from the same container instance, as exactly one line.

## Limits for adopters

- `repeat` is 1–3 and the test timeout 30–600 seconds.
- At most 6 backing services. Each one is non-root, uses a port of at least
  1024 and is ready within 180 seconds. A candidate's repetitions share them.
- The imported tree is bounded by the workspace-bundle limits (128 MiB of
  content, 16,384 files, 4 MiB per file; see
  [Large repositories](../operations/large-repositories.md)) and has no `.git`:
  builds that need git metadata fail.
  Dependencies must be vendored, in the toolchain image, or in a sealed
  dependency cache that every run mounts read-only (no network; see
  [the dependency cache](../operations/dependency-cache.md)).
- The workspace volume holds the tree and any build output (1 GiB, on disk).
- At most 8192 test cases, a 64 MiB report (decoded as a stream, see
  [report reasons](../operations/executor-failure-diagnostics.md)) and 16
  levels of suite nesting.
- The verifier namespace's resource quota bounds what a run can request; the
  installer must size it for the manifest (slice 7).
- The pod relies on Kubernetes native sidecars and the `ai-sdlc-offline`
  RuntimeClass, which the installer provides (slice 7).
- A failed pod or an unreadable result is a transport failure, not a
  decision; nothing is retried automatically.

## Slices

1. Manifest type, parsing, globs, built-ins (#672)
2. Policy binding, migrator compile step, chart value (#674)
3. Manifest-driven registry, publication and merge policy (#675)
4. Decision rules (#676)
5. Runner and JUnit parser (#677)
6. Sandboxed three-tree workload:
   - pod-side marker, hold and runner install (#679)
   - pod compiler (#680)
   - trees and pod transport (#681)
   - controller wiring, proof v2, reviewer input
7. Installer support and a local kind run on a sample repository
