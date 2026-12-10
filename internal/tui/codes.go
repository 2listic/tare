package tui

import (
	"fmt"
	"strings"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/render"
)

// The codes of an open row are selectable. A code is the stable part of the
// evidence and fits on one line; its sentence is what --explain prints and
// does not. Showing every sentence of every open row at once was the 'e' key,
// and on a row with seven codes it pushed the numbers off the screen. Here the
// reader asks for one sentence at a time, for the code they are looking at.

// codeToken is one selectable code and the sentence --explain prints for it.
type codeToken struct {
	code string
	text string
}

// codeTokens lists the reasons, then the ceilings: the order the codes line
// has always used.
func codeTokens(f analyze.Finding) []codeToken {
	var out []codeToken
	for _, r := range f.Reasons {
		text := r.Text
		if text == "" {
			text = "no explanation was recorded for this code"
		}
		out = append(out, codeToken{string(r.Code), text})
	}
	for _, c := range f.Ceilings {
		out = append(out, codeToken{render.CeilingCode(c) + ":" + string(c.Kind), render.CeilingLine(c)})
	}
	return out
}

// codeFocus is the selected code. It belongs to one row, by index into rows,
// so a cursor that moves elsewhere leaves nothing selected rather than the
// same index on a different container's codes.
type codeFocus struct {
	row  int // index into rows, -1 for none
	code int // index into that row's codes
	open bool
}

var noFocus = codeFocus{row: -1}

// focusOn is the selected code and whether its sentence is open, for row ri.
// It is -1 unless ri is the cursor row, is open, and holds the focus.
func (m *tuiModel) focusOn(ri int, vis []int) (code int, open bool) {
	if m.focus.row != ri || m.cursor >= len(vis) || vis[m.cursor] != ri || !m.expanded[ri] {
		return -1, false
	}
	if m.focus.code >= len(m.rows[ri].codes) {
		return -1, false
	}
	return m.focus.code, m.focus.open
}

// codeKey handles ← and → (d = -1, +1). → on an open row enters its codes;
// ← on the first code leaves them. The open state is kept, so an explanation
// follows the selection from code to code.
func (m *tuiModel) codeKey(d int, vis []int) {
	if m.cursor >= len(vis) {
		return
	}
	ri := vis[m.cursor]
	n := len(m.rows[ri].codes)
	code, _ := m.focusOn(ri, vis)
	switch {
	case code < 0:
		if d > 0 && n > 0 && m.expanded[ri] {
			m.focus = codeFocus{row: ri}
		}
	case code+d < 0:
		m.focus = noFocus
	default:
		m.focus.code = min(code+d, n-1)
	}
}

// codeSpan is where a code sits on a screen line, in columns [from, to).
type codeSpan struct {
	from, to int
	code     int
}

const (
	codesIndent = 6  // the detail lines' indent
	codesLabel  = 15 // "codes" padded the way the other detail labels are
)

// codeLines lays out the codes of one row. The codes wrap inside the detail column instead of being
// clipped, so every code on the row can be reached. Each returned line comes
// with the screen columns of the codes on it.
func codeLines(toks []codeToken, width, focus int) ([]string, [][]codeSpan) {
	if len(toks) == 0 {
		return nil, nil
	}
	avail := max(width-7-codesLabel, 1)

	type placed struct{ tok, col, w int }
	var rows [][]placed
	var cur []placed
	col := 0
	for i, t := range toks {
		w := len([]rune(render.Clip(t.code, avail)))
		if col > 0 && col+1+w > avail {
			rows, cur, col = append(rows, cur), nil, 0
		}
		if col > 0 {
			col++
		}
		cur = append(cur, placed{i, col, w})
		col += w
	}
	rows = append(rows, cur)

	var lines []string
	var spans [][]codeSpan
	for li, row := range rows {
		label := ""
		if li == 0 {
			label = "codes"
		}
		var b strings.Builder
		b.WriteString(strings.Repeat(" ", codesIndent) + render.PadTo(label, codesLabel))
		var sp []codeSpan
		for k, p := range row {
			if k > 0 {
				b.WriteString(" ")
			}
			text := render.Clip(toks[p.tok].code, avail)
			if p.tok == focus {
				text = ansiRev + text + ansiReset
			}
			b.WriteString(text)
			from := codesIndent + codesLabel + p.col
			sp = append(sp, codeSpan{from, from + p.w, p.tok})
		}
		lines, spans = append(lines, b.String()), append(spans, sp)
	}
	return lines, spans
}

// explanation is the open code's sentence, dimmed and indented like the
// detail. It is drawn under the plots, so a long or short sentence never
// moves them.
func explanation(toks []codeToken, width, focus int) []string {
	if focus < 0 || focus >= len(toks) {
		return nil
	}
	var out []string
	for _, l := range explainLines(toks[focus], width-7) {
		out = append(out, ansiDim+strings.Repeat(" ", codesIndent)+l+ansiReset)
	}
	return out
}

// explainLines is one code's explanation as --explain prints it, the code and
// then the sentence, with the sentence wrapped under itself. When the code is
// too long to leave room beside it, the sentence goes underneath.
func explainLines(t codeToken, width int) []string {
	head := t.code + "  "
	hang := len([]rune(head))
	var out []string
	if width-hang >= 20 {
		for i, w := range render.Wrap(t.text, width-hang) {
			if i == 0 {
				out = append(out, render.Clip(head+w, width))
			} else {
				out = append(out, render.Clip(strings.Repeat(" ", hang)+w, width))
			}
		}
		return out
	}
	out = append(out, render.Clip(t.code, width))
	for _, w := range render.Wrap(t.text, width-2) {
		out = append(out, render.Clip("  "+w, width))
	}
	return out
}

// footerKeys is the help line, shortened until it fits: a help line that
// wraps breaks the frame, and one that is clipped hides the quit key.
func (m *tuiModel) footerKeys(width, n int, focused bool) string {
	shown := fmt.Sprintf("   (%d shown)", n)
	variants := []string{
		" ↑↓ move  ⏎ open  ←→ codes  / search  a s w i l u filter  ? help  q quit",
		" ↑↓ move  ⏎ open  ←→ codes  / search  ? help  q quit",
		" ↑↓ ⏎ ←→ codes  / search  ? help  q quit",
		" ↑↓ ⏎ ←→  ? help  q quit",
	}
	if focused {
		variants = []string{
			" ←→ codes  ⏎ explain  esc back  ↑↓ rows  q quit",
			" ←→ codes  ⏎ explain  esc back  q quit",
			" ←→ ⏎ explain  esc back",
		}
	}
	for _, v := range variants {
		if len([]rune(v+shown)) <= width {
			return v + shown
		}
	}
	return variants[len(variants)-1] + shown
}
