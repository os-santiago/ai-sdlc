package candidate

import (
	"fmt"
	"strings"
)

// maxDiffEdits bounds the edit distance the line diff searches for between
// the common head and tail of two files; its search keeps one row per edit
// step, so memory grows with the square of this bound (about 4 MiB here).
// Beyond it the whole differing middle becomes one change, which is still
// exact, only larger.
const maxDiffEdits = 1024

// lineOp is one line of a line diff: ' ' keeps old[i] (= updated[j]), '-'
// removes old[i], '+' adds updated[j].
type lineOp struct {
	kind byte
	i, j int
}

// lineDiff returns an edit script from old to updated: the common head and
// tail kept, and between them a shortest edit script (Myers) when it has at
// most maxDiffEdits edits. Within each run of changes removals come first.
func lineDiff(old, updated []string) []lineOp {
	head := 0
	for head < len(old) && head < len(updated) && old[head] == updated[head] {
		head++
	}
	tail := 0
	for tail < len(old)-head && tail < len(updated)-head && old[len(old)-1-tail] == updated[len(updated)-1-tail] {
		tail++
	}
	ops := make([]lineOp, 0, len(old)+len(updated)-head-tail)
	for k := 0; k < head; k++ {
		ops = append(ops, lineOp{' ', k, k})
	}
	a, b := old[head:len(old)-tail], updated[head:len(updated)-tail]
	middle, ok := myers(a, b, maxDiffEdits)
	if !ok {
		middle = middle[:0]
		for i := range a {
			middle = append(middle, lineOp{'-', i, 0})
		}
		for j := range b {
			middle = append(middle, lineOp{'+', len(a), j})
		}
	}
	for _, op := range middle {
		ops = append(ops, lineOp{op.kind, op.i + head, op.j + head})
	}
	for k := 0; k < tail; k++ {
		ops = append(ops, lineOp{' ', len(old) - tail + k, len(updated) - tail + k})
	}
	// Removals before additions in every run of changes, as git writes them.
	for start := 0; start < len(ops); {
		if ops[start].kind == ' ' {
			start++
			continue
		}
		end := start
		for end < len(ops) && ops[end].kind != ' ' {
			end++
		}
		// The run's first op holds both positions where it starts.
		i, j := ops[start].i, ops[start].j
		removed := 0
		for _, op := range ops[start:end] {
			if op.kind == '-' {
				removed++
			}
		}
		k := start
		for r := 0; r < removed; r++ {
			ops[k] = lineOp{'-', i + r, j}
			k++
		}
		for a := 0; k < end; a++ {
			ops[k] = lineOp{'+', i + removed, j + a}
			k++
		}
		start = end
	}
	return ops
}

// myers is the greedy shortest edit script of Myers (1986) over interned
// lines. It reports false when the edit distance exceeds limit.
func myers(a, b []string, limit int) ([]lineOp, bool) {
	ids := map[string]int{}
	intern := func(lines []string) []int {
		out := make([]int, len(lines))
		for i, line := range lines {
			id, ok := ids[line]
			if !ok {
				id = len(ids)
				ids[line] = id
			}
			out[i] = id
		}
		return out
	}
	x, y := intern(a), intern(b)
	n, m := len(x), len(y)
	offset := n + m + 1
	v := make([]int, 2*offset+1)
	// trace[d] keeps v[-d..d] as it was before step d.
	var trace [][]int
	for d := 0; d <= n+m; d++ {
		if d > limit {
			return nil, false
		}
		trace = append(trace, append([]int(nil), v[offset-d:offset+d+1]...))
		for k := -d; k <= d; k += 2 {
			var i int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				i = v[offset+k+1]
			} else {
				i = v[offset+k-1] + 1
			}
			j := i - k
			for i < n && j < m && x[i] == y[j] {
				i, j = i+1, j+1
			}
			v[offset+k] = i
			if i >= n && j >= m {
				return backtrack(trace, n, m), true
			}
		}
	}
	return nil, false
}

func backtrack(trace [][]int, n, m int) []lineOp {
	var reversed []lineOp
	i, j := n, m
	for d := len(trace) - 1; d >= 0; d-- {
		row := trace[d]
		at := func(k int) int { return row[k+d] }
		k := i - j
		var previous int
		if k == -d || (k != d && at(k-1) < at(k+1)) {
			previous = k + 1
		} else {
			previous = k - 1
		}
		pi := 0
		if d > 0 {
			pi = at(previous)
		}
		pj := pi - previous
		for i > pi && j > pj {
			i, j = i-1, j-1
			reversed = append(reversed, lineOp{' ', i, j})
		}
		if d > 0 {
			if i == pi {
				reversed = append(reversed, lineOp{'+', i, j - 1})
			} else {
				reversed = append(reversed, lineOp{'-', i - 1, j})
			}
		}
		i, j = pi, pj
	}
	ops := make([]lineOp, len(reversed))
	for k, op := range reversed {
		ops[len(reversed)-1-k] = op
	}
	return ops
}

// writeHunks writes the hunks of the line diff from old to updated, which
// differ: changes closer than twice the context are one hunk, as in git, and
// each hunk has up to patchContext lines of context on each side, fewer only
// at the start or the end of the file.
func writeHunks(out *strings.Builder, old, updated []string) {
	ops := lineDiff(old, updated)
	var changes []int
	for k, op := range ops {
		if op.kind != ' ' {
			changes = append(changes, k)
		}
	}
	for c := 0; c < len(changes); {
		last := c
		for last+1 < len(changes) && changes[last+1]-changes[last]-1 <= 2*patchContext {
			last++
		}
		from, to := changes[c], changes[last]
		for lead := 0; lead < patchContext && from > 0 && ops[from-1].kind == ' '; lead++ {
			from--
		}
		for trail := 0; trail < patchContext && to+1 < len(ops) && ops[to+1].kind == ' '; trail++ {
			to++
		}
		writeHunk(out, old, updated, ops[from:to+1])
		c = last + 1
	}
}

func writeHunk(out *strings.Builder, old, updated []string, ops []lineOp) {
	oldCount, newCount := 0, 0
	for _, op := range ops {
		if op.kind != '+' {
			oldCount++
		}
		if op.kind != '-' {
			newCount++
		}
	}
	// The line before a hunk: its first op's old and new positions.
	oldStart, newStart := ops[0].i, ops[0].j
	fmt.Fprintf(out, "@@ -%s +%s @@\n", hunkRange(oldStart, oldCount), hunkRange(newStart, newCount))
	for _, op := range ops {
		switch op.kind {
		case ' ':
			writeLines(out, ' ', old[op.i:op.i+1])
		case '-':
			writeLines(out, '-', old[op.i:op.i+1])
		case '+':
			writeLines(out, '+', updated[op.j:op.j+1])
		}
	}
}
