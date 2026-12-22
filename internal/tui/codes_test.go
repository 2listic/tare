package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/render"
	"github.com/2listic/tare/internal/report"
)

var (
	keyRight = []byte("\x1b[C")
	keyLeft  = []byte("\x1b[D")
	keyDown  = []byte("\x1b[B")
	keyEnter = []byte{'\r'}
	keyEsc   = []byte{0x1b}
)

// explainPairs is what `--explain` prints for each code of f, in the order the
// codes line lists them: the reasons, then the ceilings.
func explainPairs(f analyze.Finding) (codes, texts []string) {
	for _, r := range f.Reasons {
		codes, texts = append(codes, string(r.Code)), append(texts, r.Text)
	}
	for _, c := range f.Ceilings {
		codes = append(codes, render.CeilingCode(c)+":"+string(c.Kind))
		texts = append(texts, render.CeilingLine(c))
	}
	return codes, texts
}

// explained reports whether the frame shows code's explanation, formatted the
// way --explain prints it: the code, two spaces, then the sentence. The codes
// line separates codes with one space, so this cannot match it.
func explained(frame, code, text string) bool {
	words := strings.Fields(text)
	return strings.Contains(frame, code+"  "+strings.Join(words[:min(3, len(words))], " "))
}

// openRow moves the cursor to the first visible row with at least n codes and
// opens it.
func openRow(t *testing.T, m *tuiModel, n int) analyze.Finding {
	t.Helper()
	for vi, ri := range m.visible() {
		if codes, _ := explainPairs(m.rows[ri].finding); len(codes) >= n {
			m.cursor = vi
			m.key(keyEnter)
			if !m.expanded[ri] {
				t.Fatal("Enter at row level did not open the row")
			}
			return m.rows[ri].finding
		}
	}
	t.Fatalf("no demo row has %d codes", n)
	return analyze.Finding{}
}

// TestTUICodeExplanationByKeyboard is issue #21: on an open row, → walks onto
// the codes, Enter shows the selected code's sentence, and ←/→ carry the
// explanation along to the neighbouring code.
func TestTUICodeExplanationByKeyboard(t *testing.T) {
	m := demoModel(t)
	f := openRow(t, m, 3)
	codes, texts := explainPairs(f)

	m.key(keyRight)
	fr := frame(m, 120, 40)
	if explained(fr, codes[0], texts[0]) {
		t.Fatal("→ alone opened the explanation; it should only select the code")
	}
	m.key(keyEnter)
	fr = frame(m, 120, 40)
	if !explained(fr, codes[0], texts[0]) {
		t.Fatalf("Enter on %s did not show its explanation:\n%s", codes[0], fr)
	}
	if !strings.Contains(fr, "RECOMMENDED") {
		t.Fatal("Enter on a code collapsed the row instead of explaining the code")
	}

	m.key(keyRight)
	fr = frame(m, 120, 40)
	if !explained(fr, codes[1], texts[1]) {
		t.Errorf("→ with an explanation open did not move it to %s:\n%s", codes[1], fr)
	}
	if explained(fr, codes[0], texts[0]) {
		t.Errorf("the explanation of %s stayed open after moving to %s", codes[0], codes[1])
	}

	m.key(keyLeft)
	if fr = frame(m, 120, 40); !explained(fr, codes[0], texts[0]) {
		t.Errorf("← did not carry the explanation back to %s", codes[0])
	}

	m.key(keyEnter)
	fr = frame(m, 120, 40)
	for i := range codes {
		if explained(fr, codes[i], texts[i]) {
			t.Errorf("Enter on the open code did not close %s", codes[i])
		}
	}

	// 'e' is gone: it neither opens anything nor changes the frame.
	before := frame(m, 120, 40)
	m.key([]byte{'e'})
	if after := frame(m, 120, 40); after != before {
		t.Error("'e' still changes the frame")
	}

	// ← on the first code returns to row level, where Enter closes the row.
	m.key(keyLeft)
	m.key(keyEnter)
	if strings.Contains(frame(m, 120, 40), "RECOMMENDED") {
		t.Error("← on the first code did not return to row level")
	}
}

// Esc leaves the codes, and ↑/↓ forget the selection: the next row does not
// inherit a code index that belongs to another container.
func TestTUICodeFocusResets(t *testing.T) {
	m := demoModel(t)
	f := openRow(t, m, 2)
	codes, texts := explainPairs(f)

	m.key(keyRight)
	m.key(keyEnter)
	m.key(keyEsc)
	if explained(frame(m, 120, 40), codes[0], texts[0]) {
		t.Error("Esc left the explanation open")
	}
	m.key(keyEnter)
	if strings.Contains(frame(m, 120, 40), "RECOMMENDED") {
		t.Error("after Esc, Enter did not act on the row")
	}

	m.key(keyEnter) // reopen
	m.key(keyRight)
	m.key(keyEnter)
	cursor := m.cursor
	m.key(keyDown)
	if m.cursor == cursor {
		t.Fatal("↓ did not move the cursor")
	}
	if explained(frame(m, 120, 40), codes[0], texts[0]) {
		t.Error("↓ left the explanation of the previous row open")
	}
}

// Many codes wrap inside the detail column, so every one of them stays
// reachable at 80 columns rather than clipped off the right edge.
func TestTUIManyCodesWrap(t *testing.T) {
	f := analyze.Finding{Namespace: "p", Workload: "Deployment/a", Container: "a", Verdict: analyze.Waste, RecCPU: 10, RecMem: 1 << 20}
	for i := range 14 {
		f.Reasons = append(f.Reasons, analyze.Reason{
			Code: analyze.Code(fmt.Sprintf("SOME_FAIRLY_LONG_CODE_%02d", i)),
			Text: fmt.Sprintf("explanation number %d of a long list", i),
		})
	}
	m := newTUIModel(&report.Report{Findings: []analyze.Finding{f}})
	m.key(keyEnter)
	ls := m.lines(80, 60)
	fr := render.StripANSI(strings.Join(ls, "\n"))
	for _, r := range f.Reasons {
		if !strings.Contains(fr, string(r.Code)) {
			t.Errorf("%s is not on screen at 80 columns:\n%s", r.Code, fr)
		}
	}
	for i, l := range ls {
		if n := len([]rune(render.StripANSI(l))); n > 80 {
			t.Errorf("line %d is %d columns wide: %q", i, n, render.StripANSI(l))
		}
	}
	// The last code is reachable by keyboard too.
	for range f.Reasons {
		m.key(keyRight)
	}
	m.key(keyEnter)
	last := f.Reasons[len(f.Reasons)-1]
	if fr := frame(m, 80, 60); !explained(fr, string(last.Code), last.Text) {
		t.Errorf("→ past the end did not stop on the last code:\n%s", fr)
	}
}

// The frame contract holds with an explanation open, for every code of a row
// with a ceiling in it, at every size including the narrowest.
func TestTUIFrameFitsWithExplanation(t *testing.T) {
	m := demoModel(t)
	var ri int
	for i, r := range m.rows {
		if len(r.finding.Ceilings) > 0 && len(r.finding.Reasons) > 2 {
			ri = i
			break
		}
	}
	m.cursor = ri
	m.key(keyEnter)
	codes, _ := explainPairs(m.rows[ri].finding)
	m.key(keyRight)
	m.key(keyEnter)
	for range codes {
		for _, size := range [][2]int{{80, 24}, {120, 40}, {200, 60}, {40, 10}} {
			w, h := size[0], size[1]
			ls := m.lines(w, h)
			if len(ls) != h {
				t.Errorf("%dx%d: rendered %d lines", w, h, len(ls))
			}
			for i, l := range ls {
				if n := len([]rune(render.StripANSI(l))); n > w {
					t.Errorf("%dx%d: line %d is %d columns wide: %q", w, h, i, n, render.StripANSI(l))
				}
			}
		}
		m.key(keyRight)
	}
}

// The help line names the new keys and no longer mentions 'e', and still fits
// the narrowest frame.
func TestTUIFooterNamesCodeKeys(t *testing.T) {
	m := demoModel(t)
	fr := frame(m, 120, 30)
	if !strings.Contains(fr, "←→ codes") {
		t.Errorf("the help line does not mention ←→ codes:\n%s", fr)
	}
	if strings.Contains(fr, "e explain") {
		t.Error("the help line still advertises 'e explain'")
	}
}

// TestTUIExplanationSitsBelowThePlots: opening a code's explanation must not
// move the cpu and memory plots. The explanation goes under them, where the
// old 'e' evidence went, so sentences of different lengths only change what
// is below the plots.
func TestTUIExplanationSitsBelowThePlots(t *testing.T) {
	m := demoModel(t)
	f := openRow(t, m, 2)
	m.fetchPending()
	codes, texts := explainPairs(f)
	const w, h = 160, 200 // tall enough that nothing scrolls

	m.key(keyRight)
	before := strings.Split(frame(m, w, h), "\n")
	plotAt := -1
	for i, l := range before {
		if strings.Contains(l, "per column") {
			plotAt = i // the last plot's header: the memory plot
		}
	}
	if plotAt < 0 {
		t.Fatalf("no plot in the frame:\n%s", strings.Join(before, "\n"))
	}

	for i := range codes[:2] {
		if i > 0 {
			m.key(keyRight)
		}
		if i == 0 {
			m.key(keyEnter)
		}
		after := strings.Split(frame(m, w, h), "\n")
		at := -1
		for j, l := range after {
			if explained(l, codes[i], texts[i]) {
				at = j
			}
		}
		if at < 0 {
			t.Fatalf("%s: explanation not shown", codes[i])
		}
		if at <= plotAt {
			t.Errorf("%s: explanation on line %d, above the plot at line %d", codes[i], at, plotAt)
		}
		for j := 0; j < at && j < len(before); j++ {
			if render.StripANSI(after[j]) != render.StripANSI(before[j]) && !strings.Contains(before[j], "codes") {
				t.Errorf("%s: line %d moved when the explanation opened:\nbefore %q\nafter  %q", codes[i], j, before[j], after[j])
				break
			}
		}
	}
}

// ← and → do not walk the codes while a search is typed: the search has no
// cursor, and a code selected behind it opened an explanation on the next
// Enters.
func TestTUIArrowsLeaveCodesAloneWhileSearching(t *testing.T) {
	m := demoModel(t)
	ri := m.visible()[0]
	m.key(keyEnter)
	m.key([]byte("/"))
	m.key(keyRight)
	if code, _ := m.focusOn(ri, m.visible()); code >= 0 {
		t.Fatalf("→ during a search selected code %d", code)
	}
	if !m.scanning {
		t.Fatal("→ ended the search")
	}
	m.key(keyEnter) // ends the search
	m.key(keyRight)
	if code, _ := m.focusOn(ri, m.visible()); code != 0 {
		t.Errorf("→ after the search did not select the first code: %d", code)
	}
}

// A filter change clears the selected code: kept, its explanation came back
// open when its row reached the cursor again.
func TestTUIFilterChangeClearsTheSelectedCode(t *testing.T) {
	m := demoModel(t)
	ri := m.visible()[0]
	m.key(keyEnter)
	other := "w"
	if m.rows[ri].finding.Verdict == analyze.Waste {
		other = "s"
	}
	// A filter and back, a search typed and erased, the last row and back:
	// each jump away returns the cursor to the same row.
	for _, keys := range [][]string{{other, "a"}, {"/", "x", "\x7f", "\r"}, {"G", "g"}} {
		m.key(keyRight)
		m.key(keyEnter)
		if _, open := m.focusOn(ri, m.visible()); !open {
			t.Fatalf("%q: setup: no explanation open", keys)
		}
		for _, k := range keys {
			m.key([]byte(k))
		}
		if m.visible()[m.cursor] != ri {
			t.Fatalf("%q: cursor not back on the row", keys)
		}
		if code, open := m.focusOn(ri, m.visible()); code >= 0 || open {
			t.Errorf("%q: code %d (open %v) survived the jump", keys, code, open)
		}
	}
}
