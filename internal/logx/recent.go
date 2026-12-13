package logx

// recent is the last lines written, in a ring, for `layerdeck logs`: the
// daemon keeps them (KeepRecent) and serves them on the control socket.
// Guarded by std.mu.
type recentLines struct {
	lines []string // a ring of cap(lines) lines
	next  int      // where the next line goes
	total int      // lines kept since KeepRecent: the newest line's number
}

var recent *recentLines

// KeepRecent keeps the last n lines written from now on, in memory; 0 or
// less keeps none.
func KeepRecent(n int) {
	std.mu.Lock()
	defer std.mu.Unlock()
	if n <= 0 {
		recent = nil
		return
	}
	recent = &recentLines{lines: make([]string, 0, n)}
}

// keep adds line to the ring. Called with std.mu held.
func keep(line string) {
	r := recent
	if r == nil {
		return
	}
	if len(r.lines) < cap(r.lines) {
		r.lines = append(r.lines, line)
	} else {
		r.lines[r.next] = line
	}
	r.next = (r.next + 1) % cap(r.lines)
	r.total++
}

// Recent is at most n of the kept lines numbered after after, oldest
// first, and the number of the newest line kept (0 for none). Lines are
// numbered from 1 since KeepRecent; a caller that follows the log passes
// the number it got last.
func Recent(n int, after int) ([]string, int) {
	std.mu.Lock()
	defer std.mu.Unlock()
	r := recent
	if r == nil || n <= 0 {
		if r == nil {
			return nil, 0
		}
		return nil, r.total
	}
	have := len(r.lines)
	first := r.total - have + 1 // the number of the oldest line kept
	from := max(after+1, first, r.total-n+1)
	var out []string
	for seq := from; seq <= r.total; seq++ {
		i := seq - first + r.oldest()
		out = append(out, r.lines[i%len(r.lines)])
	}
	return out, r.total
}

// oldest is the index of the oldest line in the ring.
func (r *recentLines) oldest() int {
	if len(r.lines) < cap(r.lines) {
		return 0
	}
	return r.next
}
