"""The refusing admission readiness rules (spec/definition-of-ready.md RD2
and RD4, issue #1340), for tools that check an issue body before filing it.

The regular expressions are read from the Go source admission runs
(runtime/k8s/components/admission-controller/internal/admission/readiness.go),
so this mirror cannot drift from the patterns; only the few lines of logic
around them are repeated here, and tests compare both on the same cases.
Go's RE2 classes are ASCII-only, so every pattern is compiled with re.ASCII.
That also makes Python's IGNORECASE ASCII-only, while Go's (?i) folds Unicode
("MÁS" matches [aá]): text is lowercased before every case-insensitive
pattern runs, so both agree.

    refusals(criteria) -> ['criteria-not-observable', 'criteria-contradictory'] (a subset)

criteria are strings, or (indent, text) pairs for nested bullets: a child is
read with its ancestors' text, and a parent that ends with ":" and has
children only introduces them (readiness.go criteriaInContext).
"""
from pathlib import Path
import re

READINESS = Path(__file__).resolve().parents[1] / \
    'runtime/k8s/components/admission-controller/internal/admission/readiness.go'


def go_regex(name, path=READINESS):
    """One `var name = regexp.MustCompile(`...`)` pattern from a Go file."""
    match = re.search(r'var %s = regexp\.MustCompile\(`([^`]*)`\)' % re.escape(name), Path(path).read_text())
    if not match:
        raise RuntimeError('%s not found in %s' % (name, path))
    return re.compile(match.group(1), re.ASCII)


def go_constant(name, path=READINESS):
    match = re.search(r'\b%s\s*=\s*(\d+)' % re.escape(name), Path(path).read_text())
    if not match:
        raise RuntimeError('%s not found in %s' % (name, path))
    return int(match.group(1))


VAGUE = go_regex('vaguePhrase')
ANCHOR = go_regex('observableAnchor')
PURPOSE = go_regex('purposeClause')
STATUS_LEAD = go_regex('statusLead')
OUTCOME_AFTER = go_regex('outcomeAfter')
CONCRETE = go_regex('concreteEvidence')
KEEP_CASE = go_regex('keepCase')
NUMBER = go_regex('numberToken')
OUTCOME_LEAD = go_regex('outcomeLead')
SPACE_RUN = go_regex('spaceRun')
MAX_PAIRWISE = go_constant('maxPairwiseCriteria')
MAX_PAIRS = go_constant('maxContradictionPairs')


def vague(criterion):
    if CONCRETE.search(criterion) or ANCHOR.search(criterion.lower()):
        return False
    return VAGUE.search(PURPOSE.sub('', criterion.lower())) is not None


def normalize(criterion):
    """readiness.go normalizeCriterion."""
    text = SPACE_RUN.sub(' ', criterion).strip(' ').rstrip('.;: ')
    parts, last = [], 0
    for match in KEEP_CASE.finditer(text):
        parts += [text[last:match.start()].lower(), match.group()]
        last = match.end()
    return ''.join(parts + [text[last:].lower()])


def _canonical(number):
    return number.lstrip('0') or '0'


def same_statement_other_outcome(a, b):
    """readiness.go sameStatementOtherOutcome, on normalized criteria."""
    if NUMBER.sub('#', a) != NUMBER.sub('#', b):
        return False
    differing = [(x, y) for x, y in zip(NUMBER.finditer(a), NUMBER.finditer(b))
                 if _canonical(x.group()) != _canonical(y.group())]
    if len(differing) != 1:
        return False
    before, after = a[:differing[0][0].start()].lower(), a[differing[0][0].end():].lower()
    if not OUTCOME_LEAD.search(before):
        return False
    return STATUS_LEAD.search(before) is not None or OUTCOME_AFTER.search(after) is None


def contradictions(criteria):
    if len(criteria) > MAX_PAIRWISE:
        return []
    normalized = [normalize(c) for c in criteria]
    pairs = []
    for i, a in enumerate(normalized):
        for j in range(i + 1, len(normalized)):
            if same_statement_other_outcome(a, normalized[j]):
                pairs.append((i + 1, j + 1))
                if len(pairs) == MAX_PAIRS:
                    return pairs
    return pairs


def indentation(line):
    width = 0
    for character in line:
        if character == ' ':
            width += 1
        elif character == '\t':
            width += 4
        else:
            break
    return width


def in_context(criteria):
    """[(text in context, judged)] for strings or (indent, text) pairs."""
    entries = [(0, c) if isinstance(c, str) else c for c in criteria]
    if len(entries) > MAX_PAIRWISE:
        return [(text, True) for _, text in entries]
    out, stack = [], []
    for i, (indent, text) in enumerate(entries):
        while stack and stack[-1][0] >= indent:
            stack.pop()
        children = i + 1 < len(entries) and entries[i + 1][0] > indent
        out.append((' '.join([t for _, t in stack] + [text]), not (children and text.strip().endswith(':'))))
        stack.append((indent, text))
    return out


def refusals(criteria):
    """The readiness codes that refuse these criteria (none for no criteria:
    acceptance-criteria-missing covers that)."""
    if not criteria:
        return []
    contextual = in_context(criteria)
    judged = [text for text, keep in contextual if keep]
    codes = []
    if judged and all(vague(c) for c in judged):
        codes.append('criteria-not-observable')
    if len(criteria) <= MAX_PAIRWISE and contradictions(judged):
        codes.append('criteria-contradictory')
    return codes
