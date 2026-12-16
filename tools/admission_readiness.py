"""The refusing admission readiness rules (spec/definition-of-ready.md RD2
and RD4, issue #1340), for tools that check an issue body before filing it.

The regular expressions are read from the Go source admission runs
(runtime/k8s/components/admission-controller/internal/admission/readiness.go),
so this mirror cannot drift from the patterns; only the few lines of logic
around them are repeated here, and tests compare both on the same cases.
Go's RE2 classes are ASCII-only, so every pattern is compiled with re.ASCII.

    refusals(criteria) -> ['criteria-not-observable', 'criteria-contradictory'] (a subset)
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
CONCRETE = go_regex('concreteEvidence')
KEEP_CASE = go_regex('keepCase')
NUMBER = go_regex('numberToken')
OUTCOME_LEAD = go_regex('outcomeLead')
SPACE_RUN = go_regex('spaceRun')
MAX_PAIRWISE = go_constant('maxPairwiseCriteria')
MAX_PAIRS = go_constant('maxContradictionPairs')


def vague(criterion):
    return VAGUE.search(criterion) is not None and CONCRETE.search(criterion) is None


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
    return len(differing) == 1 and OUTCOME_LEAD.search(a[:differing[0][0].start()]) is not None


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


def refusals(criteria):
    """The readiness codes that refuse these criteria (none for no criteria:
    acceptance-criteria-missing covers that)."""
    codes = []
    if criteria and all(vague(c) for c in criteria):
        codes.append('criteria-not-observable')
    if contradictions(criteria):
        codes.append('criteria-contradictory')
    return codes
