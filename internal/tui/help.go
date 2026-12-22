package tui

import (
	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/render"
)

// The help screen. '?' replaces the list with the keys and a legend of the
// verdicts, since a verdict is the first thing on every row and the one word
// nothing on screen explains. The meanings are analyze.VerdictMeaning. The
// header and the footer stay, so the screen still says which report this is.
// The legend comes first: it is what the help is opened for.

// helpKeys are the keys as the footer abbreviates them, written out.
var helpKeys = [][2]string{
	{"↑ ↓  j k", "move between rows (PgUp/PgDn by ten, g/G first/last)"},
	{"⏎  space", "open or close a row; on a selected code, show or hide its explanation"},
	{"← →", "select the codes of an open row; ← on the first code, or esc, leaves them"},
	{"/", "search by namespace, kind, workload or container (⏎ keeps it, esc clears it)"},
	{"a s w i l u", "filter: all, saturated, waste, idle, leaking, unverified (again to clear)"},
	{"mouse", "click a row to open it, a code to explain it; the wheel scrolls"},
	{"?", "this help (? or esc closes it)"},
	{"q", "quit"},
}

// helpLines is the whole help, before scrolling.
func helpLines(width int) []string {
	section := func(t string) string { return ansiBold + render.Clip(" "+t, width) + ansiReset }
	out := []string{section("Verdicts")}
	for _, v := range analyze.ReportOrder() {
		head := "   " + render.PadTo(string(v), 10) + " "
		out = append(out, hanging(head, verdictColour(string(v)), analyze.VerdictMeaning(v), width)...)
	}
	out = append(out, "", section("Keys"))
	const keyW = 12
	for _, k := range helpKeys {
		out = append(out, hanging("   "+render.PadTo(k[0], keyW)+" ", "", k[1], width)...)
	}
	out = append(out, "")
	for _, l := range render.Wrap("The evidence codes are explained on each row (← → then ⏎), and by kubectl tare report --explain.", width-2) {
		out = append(out, ansiDim+render.Clip(" "+l, width)+ansiReset)
	}
	return out
}

// hanging puts text beside head and wraps it under itself, with head in the
// given colour. Widths are measured before any colour goes on.
func hanging(head, colour, text string, width int) []string {
	hang := len([]rune(head))
	if width-hang < 20 { // too narrow to hang: the text goes underneath
		out := []string{colour + render.Clip(head, width) + ansiReset}
		for _, w := range render.Wrap(text, width-4) {
			out = append(out, render.Clip("    "+w, width))
		}
		return out
	}
	var out []string
	for i, w := range render.Wrap(text, width-hang-1) {
		if i == 0 {
			out = append(out, colour+head+ansiReset+render.Clip(w, width-hang))
		} else {
			out = append(out, render.Clip(render.PadTo("", hang)+w, width))
		}
	}
	return out
}

// helpBody is the help scrolled to m.helpOffset, exactly body lines. The
// offset is clamped here, where the screen size is known.
func (m *tuiModel) helpBody(width, body int) []string {
	all := helpLines(width)
	m.helpOffset = min(m.helpOffset, max(len(all)-body, 0))
	m.helpOffset = max(m.helpOffset, 0)
	out := make([]string, 0, body)
	for i := m.helpOffset; i < m.helpOffset+body; i++ {
		if i < len(all) {
			out = append(out, all[i])
		} else {
			out = append(out, "")
		}
	}
	return out
}

// helpKey handles a key while the help is open. Nothing reaches the list
// behind it: a filter or an Enter typed at the help would change a screen the
// reader cannot see.
func (m *tuiModel) helpKey(b []byte) (quit bool) {
	if len(b) >= 3 && b[0] == 0x1b && b[1] == '[' {
		switch b[2] {
		case 'A':
			m.helpOffset--
		case 'B':
			m.helpOffset++
		case '5':
			m.helpOffset -= 10
		case '6':
			m.helpOffset += 10
		}
		return false
	}
	switch b[0] {
	case 'q', 0x03:
		return true
	case '?', 0x1b, '\r', '\n':
		m.help = false
	case 'j', ' ':
		m.helpOffset++
	case 'k':
		m.helpOffset--
	}
	return false
}

// helpMouse: the wheel scrolls the help, a click closes it.
func (m *tuiModel) helpMouse(b []byte) {
	for _, ev := range parseMouse(b) {
		switch {
		case !ev.press:
		case ev.button&64 != 0:
			if ev.button&1 != 0 {
				m.helpOffset += 3
			} else {
				m.helpOffset -= 3
			}
		case ev.button&(3|32) == 0:
			m.help = false
		}
	}
}
