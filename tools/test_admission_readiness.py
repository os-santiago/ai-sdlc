"""The Python readiness mirror (admission_readiness.py) agrees with the Go
rules on the cases the Go tests use (testdata/readiness/cases.json)."""
import json
import unittest

import admission_readiness as readiness

CASES = readiness.READINESS.parent / 'testdata' / 'readiness' / 'cases.json'


class ReadinessMirrorTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.cases = json.loads(CASES.read_text())

    def test_vague_class(self):
        for criterion in self.cases['notVague']:
            self.assertFalse(readiness.vague(criterion), criterion)
        for criterion in self.cases['vague']:
            self.assertTrue(readiness.vague(criterion), criterion)

    def test_contradictions(self):
        for a, b in self.cases['contradictory']:
            self.assertEqual(readiness.contradictions([a, b]), [(1, 2)], (a, b))
        for a, b in self.cases['consistent']:
            self.assertEqual(readiness.contradictions([a, b]), [], (a, b))

    def test_nested_criteria_keep_their_condition(self):
        for case in self.cases['nested']:
            section = case['body'].split('## Acceptance criteria', 1)[1]
            codes = readiness.refusals(readiness.section_items(section))
            self.assertEqual('criteria-contradictory' in codes, case['contradictory'], case['body'])
            self.assertNotIn('criteria-not-observable', codes)
        self.assertEqual(readiness.in_context([(0, 'When it works correctly:'), (2, 'Heroes are sorted by name.')]),
                         [('When it works correctly:', 'When it works correctly:', False),
                          ('Heroes are sorted by name.', 'When it works correctly: Heroes are sorted by name.', True)])
        # Labels give context, are never judged, and vague reads each
        # criterion alone (readiness_test.go TestNestedCriteriaKeepTheirCondition).
        items = readiness.section_items('\n**As an admin**\n- Faster\n\nFor heroes:\n- Heroes are sorted by name.\n')
        self.assertEqual(readiness.in_context(items), [
            ('As an admin', 'As an admin', False), ('Faster', 'As an admin Faster', True),
            ('Heroes are sorted by name.', 'For heroes: Heroes are sorted by name.', True)])
        # Hard-wrapped lines join the label or bullet they continue, in
        # context only (#1345 fourth audit).
        items = readiness.section_items('For a villain, on the public\nheroes endpoint:\n- It works correctly\n'
                                        '  and returns `400` for an empty `name`.\n')
        self.assertEqual(readiness.in_context(items), [
            ('It works correctly and returns `400` for an empty `name`.',
             'For a villain, on the public heroes endpoint: It works correctly and returns `400` for an empty `name`.',
             True)])
        self.assertEqual(readiness.refusals(items), [])
        self.assertEqual(readiness.refusals(readiness.section_items('- It works correctly\n')), ['criteria-not-observable'])

    def test_sub_headings_and_plus_bullets(self):
        # #1347: a deeper sub-heading inside the section is a label that
        # gives its group context (readiness.go criteriaInContext), and
        # '+' is a bullet marker like '-' and '*'.
        items = readiness.section_items('\n### Villains\n- `GET /v` returns `404`\n+ `GET /h` returns `404`\n')
        self.assertEqual(items, [(-1, 'Villains', 'label'), (0, '`GET /v` returns `404`', 'criterion'),
                                 (0, '`GET /h` returns `404`', 'criterion')])
        self.assertEqual(readiness.in_context(items)[0][1], 'Villains `GET /v` returns `404`')
        # Distinct sub-headings give distinct contexts: the same statement
        # with a different outcome in another group is not contradictory.
        items = readiness.section_items('\n### Villains\n- `GET /x` returns `404`\n### Heroes\n- `GET /x` returns `200`\n')
        self.assertEqual(readiness.in_context(items)[1][1], 'Heroes `GET /x` returns `200`')
        self.assertNotIn('criteria-contradictory', readiness.refusals(items))
        # Under one sub-heading the same pair is contradictory.
        items = readiness.section_items('\n### Villains\n- `GET /x` returns `404`\n- `GET /x` returns `200`\n')
        self.assertIn('criteria-contradictory', readiness.refusals(items))

    def test_contradiction_needs_the_same_numbers(self):
        # readiness_test.go TestContradictionNeedsTheSameNumbers.
        for pair in (['The endpoint returns 1#2', 'The endpoint returns 3##'],
                     ['The endpoint returns 3##', 'The endpoint returns 1#2'],
                     ['The endpoint returns #1', 'The endpoint returns 2#']):
            self.assertEqual(readiness.contradictions(pair), [], pair)

    def test_bounds_match_go(self):
        many = ['`GET /x` returns `%d`.' % (200 + i) for i in range(readiness.MAX_PAIRWISE)]
        self.assertEqual(len(readiness.contradictions(many)), readiness.MAX_PAIRS)
        self.assertEqual(readiness.contradictions(many + ['`GET /x` returns `999`.']), [])

    def test_refusals(self):
        self.assertEqual(readiness.refusals([]), [])
        self.assertEqual(readiness.refusals(['The thing is fixed.']), ['criteria-not-observable'])
        self.assertEqual(readiness.refusals(['The thing is fixed.', 'Heroes are sorted by name.']), [])
        self.assertEqual(readiness.refusals(['`f(2)` returns 5.', '`f(2)` returns 6.']), ['criteria-contradictory'])


if __name__ == '__main__':
    unittest.main()
