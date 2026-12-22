package tui

import (
	"bytes"
	"strconv"
)

// Mouse input is SGR (mode 1006) reports, ESC [ < button ; x ; y then M for a
// press or m for a release, with x and y counted from 1. SGR rather than the
// legacy X10 encoding because X10 packs a column into one byte and cannot say
// anything past column 223.
const (
	mouseOn  = "\x1b[?1000h\x1b[?1006h"
	mouseOff = "\x1b[?1006l\x1b[?1000l"
)

type mouseEvent struct {
	button int
	x, y   int // 0-based screen cell
	press  bool
}

// tuiHit is what one screen line of the last frame shows: which row it
// belongs to, whether it is that row's own line, and where its codes are.
type tuiHit struct {
	row   int // index into visible(), -1 for the header, the footer and blanks
	head  bool
	spans []codeSpan
}

// isMouse reports whether b is an SGR mouse report rather than a key.
func isMouse(b []byte) bool {
	return bytes.HasPrefix(b, []byte("\x1b[<"))
}

// A report split across two reads.
//
// A terminal writes a report in one go, but over SSH or under load a read can
// end in the middle of one. Its first half alone parses as nothing, and its
// second half, "2;34M", read as keys typed a digit into the search, or, split
// right after ESC [, cancelled the search as a lone Esc. So an unfinished
// report at the end of a read is kept, and the next read is joined to it.
//
// Only bytes that can still become a report are kept, ESC [ < and then
// digits and semicolons, so a fragment never swallows the keys that follow:
// a next read that does not continue it is taken on its own. A lone ESC that
// ends a read is the Esc key, unless reports came before it in that read.

// maxPartial bounds a kept fragment: a report is ESC [ < and three numbers.
const maxPartial = 32

// unfinished reports whether b is the start of an SGR report and no more.
func unfinished(b []byte) bool {
	if len(b) > maxPartial || !bytes.HasPrefix([]byte("\x1b[<"), b[:min(len(b), 3)]) {
		return false
	}
	if len(b) <= 3 {
		return len(b) >= 2 // ESC [ or ESC [ <: a lone ESC is a key
	}
	if bytes.Count(b, []byte(";")) > 2 {
		return false
	}
	for _, c := range b[3:] {
		if (c < '0' || c > '9') && c != ';' {
			return false
		}
	}
	return true
}

// mouseTail is where an unfinished report starts at the end of b, or len(b)
// when b ends with nothing unfinished.
func mouseTail(b []byte) int {
	i := 0
	for isMouse(b[i:]) {
		end := bytes.IndexAny(b[i+3:], "Mm")
		if end < 0 {
			break
		}
		i += 3 + end + 1
	}
	rest := b[i:]
	if unfinished(rest) || i > 0 && bytes.Equal(rest, []byte("\x1b")) {
		return i
	}
	return len(b)
}

// joinPartial puts a kept fragment in front of b when b continues it, and
// keeps the unfinished end of the result for the next read. What it returns
// is what this read means on its own.
func (m *tuiModel) joinPartial(b []byte) []byte {
	if m.partial != nil {
		if joined := append(m.partial, b...); continues(m.partial, joined) {
			b = joined
		}
		m.partial = nil
	}
	if t := mouseTail(b); t < len(b) {
		m.partial = bytes.Clone(b[t:])
		b = b[:t]
	}
	return b
}

// continues reports whether joined, a kept fragment and the next read, is
// one input: a report still unfinished (a third piece is coming), a whole
// well-formed report, or anything after a fragment that had not reached the
// < yet, which may as well have been an arrow key split the same way.
func continues(partial, joined []byte) bool {
	if mouseTail(joined) < len(joined) || !isMouse(partial) {
		return true
	}
	end := bytes.IndexAny(joined[3:], "Mm")
	return end >= 0 && unfinished(joined[:3+end])
}

// parseMouse reads every report in b: a terminal can deliver a press and its
// release, or a burst of wheel events, in one read. A malformed report ends
// the parse; whatever came before it still counts.
func parseMouse(b []byte) []mouseEvent {
	var out []mouseEvent
	for isMouse(b) {
		b = b[3:]
		end := bytes.IndexAny(b, "Mm")
		if end < 0 {
			return out
		}
		f := bytes.Split(b[:end], []byte(";"))
		if len(f) != 3 {
			return out
		}
		var n [3]int
		for i, s := range f {
			v, err := strconv.Atoi(string(s))
			if err != nil || v < 0 {
				return out
			}
			n[i] = v
		}
		if n[1] < 1 || n[2] < 1 {
			return out
		}
		out = append(out, mouseEvent{button: n[0], x: n[1] - 1, y: n[2] - 1, press: b[end] == 'M'})
		b = b[end+1:]
	}
	return out
}

// mouse applies the reports in b. A click on a code selects it and opens or
// closes its explanation; a click on a row's own line selects the row and
// opens or closes it, as Enter would; a click on a row's detail only selects
// the row. The wheel moves the cursor, which is what keeps the view in step.
func (m *tuiModel) mouse(b []byte) {
	for _, ev := range parseMouse(b) {
		vis := m.visible()
		switch {
		case !ev.press:
		case ev.button&64 != 0: // wheel: 64 up, 65 down
			d := -3
			if ev.button&1 != 0 {
				d = 3
			}
			m.focus = noFocus
			m.move(d, vis)
		case ev.button&(3|32) == 0: // a left press, not a drag
			m.click(ev.x, ev.y, vis)
		}
	}
}

func (m *tuiModel) click(x, y int, vis []int) {
	if y >= len(m.hits) {
		return
	}
	h := m.hits[y]
	if h.row < 0 || h.row >= len(vis) {
		return
	}
	ri := vis[h.row]
	for _, s := range h.spans {
		if x < s.from || x >= s.to {
			continue
		}
		m.cursor = h.row
		if code, open := m.focusOn(ri, vis); code == s.code {
			m.focus.open = !open
		} else {
			m.focus = codeFocus{row: ri, code: s.code, open: true}
		}
		return
	}
	if m.cursor != h.row {
		m.focus = noFocus
	}
	m.cursor = h.row
	if h.head {
		m.focus = noFocus
		m.toggleRow(vis)
	}
}
