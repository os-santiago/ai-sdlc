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
    section_items(text under the acceptance criteria heading) -> criteria for refusals

criteria are strings, or (indent, text) pairs for nested bullets, or the
(indent, text, kind) entries section_items returns (readiness.go
criteriaInContext): a child is read with its ancestors' text as context; a
line that is not a bullet ("For heroes:"), a bold-only bullet ("**As an
admin**") and a deeper sub-heading inside the section ("### Villains" gives
"Villains") are labels at indent -1 that give context and are never judged;
a parent that ends with ":" and has children only introduces them;
hard-wrapped lines join what they continue; fenced blocks are skipped. The
vague rule reads each criterion with its own wrapped lines; two criteria
contradict only under the same context.
"""
from pathlib import Path
import re

READINESS = Path(__file__).resolve().parents[1] / \
    'runtime/k8s/components/admission-controller/internal/admission/readiness.go'
REVIEWABILITY = READINESS.parent / 'reviewability.go'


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


VAGUE = go_regex('vagueCriterion')
EMPHASIS = go_regex('emphasisLine')
NORMALIZED = READINESS.parents[4] / 'internal/normalizedevent/normalizedevent.go'
# The bullet grammar the extraction itself uses (normalizedevent.bulletLine):
# '-', '*' and '+' markers and numbered items (#1347).
BULLET = go_regex('bulletLine', NORMALIZED)
HEADING = go_regex('heading', REVIEWABILITY)
_fence = re.search(r'var fenceOpen = regexp\.MustCompile\("([^"\\]*)"\)', NORMALIZED.read_text())
if not _fence:
    raise RuntimeError('fenceOpen not found in %s' % NORMALIZED)
FENCE_OPEN = re.compile(_fence.group(1), re.ASCII)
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
    """The whole criterion is a vague predicate and names nothing concrete."""
    return not CONCRETE.search(criterion) and VAGUE.search(criterion.lower()) is not None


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
    if NUMBER.sub('\0', a) != NUMBER.sub('\0', b):
        return False
    numbers_a, numbers_b = list(NUMBER.finditer(a)), list(NUMBER.finditer(b))
    if len(numbers_a) != len(numbers_b):
        return False
    differing = [(x, y) for x, y in zip(numbers_a, numbers_b) if _canonical(x.group()) != _canonical(y.group())]
    if len(differing) != 1:
        return False
    before, after = a[:differing[0][0].start()].lower(), a[differing[0][0].end():].lower()
    if not OUTCOME_LEAD.search(before):
        return False
    return STATUS_LEAD.search(before) is not None or OUTCOME_AFTER.search(after) is None


def contradictions(criteria, contexts=None):
    """readiness.go contradictionsUnder: pairs (1-based) that are the same
    statement with another outcome under the same context."""
    if len(criteria) > MAX_PAIRWISE:
        return []
    contexts = contexts or [''] * len(criteria)
    prepared = []
    for context, criterion in zip(contexts, criteria):
        text = normalize(criterion)
        prepared.append((normalize(context), text, NUMBER.sub('\0', text)))
    pairs = []
    for i, (context, text, masked) in enumerate(prepared):
        for j in range(i + 1, len(prepared)):
            other = prepared[j]
            if context == other[0] and masked == other[2] and same_statement_other_outcome(text, other[1]):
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


def fenced_lines(text):
    """normalizedevent.FencedLines: per line, a fence delimiter or inside one."""
    fenced, opening = [], ''
    for line in text.split('\n'):
        line = line.rstrip('\r')
        match = FENCE_OPEN.match(line)
        if not opening and match and not (match.group(1)[0] == '`' and '`' in match.group(2)):
            opening = match.group(1)
            fenced.append(True)
        elif opening:
            fenced.append(True)
            if match and match.group(1)[0] == opening[0] and len(match.group(1)) >= len(opening) \
                    and not match.group(2).strip():
                opening = ''
        else:
            fenced.append(False)
    return fenced


def section_items(section):
    """(indent, text, kind) for each entry under the acceptance criteria
    heading; kind is 'criterion', 'emphasis' (a bold-only bullet: a criterion
    to admission, but a label here) or 'label' (not a bullet). A hard-wrapped
    line joins the entry above it: one more line of a label, or an indented
    line right after a bullet. A fenced block is skipped. A sub-heading
    inside the section ('### Villains', #1347) is a label with its title:
    it ends a hard-wrapped entry and gives its group context."""
    items, last = [], None
    lines = section.split('\n')
    for line, fenced in zip(lines, fenced_lines(section)):
        line = line.rstrip('\r')
        match = BULLET.match(line)
        heading = HEADING.match(line)
        depth = len(line) - len(line.lstrip('#'))
        spaced = depth < len(line) and line[depth] in ' \t'
        if fenced or not line.strip():
            last = None
        elif heading and spaced and depth <= 6:
            items.append((-1, heading.group(1), 'label'))
            last = len(items) - 1
        elif heading:
            last = None
        elif not match and last is not None and (items[last][2] != 'criterion' or indentation(line) > items[last][0]):
            indent, text, kind = items[last]
            items[last] = (indent, text + ' ' + line.strip(), kind)
        elif match and EMPHASIS.match(line):
            items.append((-1, line.strip().strip('*_ \t'), 'emphasis'))
            last = len(items) - 1
        elif match:
            items.append((indentation(line), match.group(1), 'criterion'))
            last = len(items) - 1
        else:
            items.append((-1, line.strip(), 'label'))
            last = len(items) - 1
    return items


def _entries(criteria):
    for c in criteria:
        if isinstance(c, str):
            yield 0, c, 'criterion'
        elif len(c) == 2:
            yield c[0], c[1], 'criterion'
        else:
            yield c


def _contextual(criteria):
    """[(own, context, judged)] for each criterion (readiness.go criteriaInContext)."""
    entries = list(_entries(criteria))
    if sum(1 for e in entries if e[2] != 'label') > MAX_PAIRWISE:
        return [(text, '', True) for _, text, kind in entries if kind != 'label']
    out, stack = [], []
    for i, (indent, text, kind) in enumerate(entries):
        while stack and stack[-1][0] >= indent:
            stack.pop()
        if kind != 'label':
            following = next((e for e in entries[i + 1:] if e[2] != 'label'), None)
            children = following is not None and following[0] > indent
            judged = kind == 'criterion' and not (children and text.strip().endswith(':'))
            out.append((text, ' '.join(t for _, t in stack), judged))
        stack.append((indent, text))
    return out


def in_context(criteria):
    """[(own text, text in context, judged)] for each criterion."""
    return [(own, (context + ' ' + own).strip(), judged) for own, context, judged in _contextual(criteria)]


def refusals(criteria):
    """The readiness codes that refuse these criteria (none for no criteria:
    acceptance-criteria-missing covers that)."""
    contextual = _contextual(criteria)
    if not contextual:
        return []
    judged = [(own, context) for own, context, keep in contextual if keep]
    codes = []
    if judged and all(vague(own) for own, _ in judged):
        codes.append('criteria-not-observable')
    if len(contextual) <= MAX_PAIRWISE and contradictions([own for own, _ in judged], [c for _, c in judged]):
        codes.append('criteria-contradictory')
    return codes
