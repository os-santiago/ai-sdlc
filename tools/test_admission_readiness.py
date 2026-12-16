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
        bullet = __import__('re').compile(r'^(\s*)(?:[-*]|\d+[.)])\s*(?:\[[ xX]\]\s*)?(.+?)\s*$')
        for case in self.cases['nested']:
            items = [(readiness.indentation(m.group(1)), m.group(2)) for m in map(bullet.match, case['body'].split('\n')) if m]
            self.assertEqual('criteria-contradictory' in readiness.refusals(items), case['contradictory'], case['body'])
            self.assertNotIn('criteria-not-observable', readiness.refusals(items))
        self.assertEqual(readiness.in_context([(0, 'When it works correctly:'), (2, 'Heroes are sorted by name.')]),
                         [('When it works correctly:', False), ('When it works correctly: Heroes are sorted by name.', True)])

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
