package tui

import (
	"strings"
	"testing"

	"github.com/2listic/tare/internal/analyze"
	"github.com/2listic/tare/internal/render"
)

var keyHelp = []byte{'?'}

// '?' opens a help screen whose verdict legend names every verdict with its
// meaning, in the order a report lists them; '?' again closes it.
func TestTUIHelpListsEveryVerdict(t *testing.T) {
	m := demoModel(t)
	if strings.Contains(frame(m, 200, 60), "Verdicts") {
		t.Fatal("the help is on screen before '?' was pressed")
	}
	m.key(keyHelp)
	fr := frame(m, 200, 60)
	if !strings.Contains(fr, "Verdicts") {
		t.Fatalf("'?' did not open the help:\n%s", fr)
	}
	last := -1
	for _, v := range analyze.ReportOrder() {
		i := strings.Index(fr, " "+string(v)+" ")
		if i < 0 {
			t.Errorf("%s is not in the legend:\n%s", v, fr)
			continue
		}
		if i < last {
			t.Errorf("%s is out of report order", v)
		}
		last = i
		// The first words of the meaning, which the wrapper leaves on one line.
		words := strings.Fields(analyze.VerdictMeaning(v))
		if head := strings.Join(words[:min(4, len(words))], " "); !strings.Contains(fr, head) {
			t.Errorf("%s: meaning %q not shown", v, head)
		}
	}
	m.key(keyHelp)
	if strings.Contains(frame(m, 200, 60), "Verdicts") {
		t.Error("'?' again did not close the help")
	}
}

// The help also lists the keys, and Esc closes it without quitting.
func TestTUIHelpListsKeysAndEscCloses(t *testing.T) {
	m := demoModel(t)
	m.key(keyHelp)
	fr := frame(m, 200, 60)
	for _, k := range []string{"search", "filter", "codes", "quit"} {
		if !strings.Contains(fr, k) {
			t.Errorf("the help does not mention %q", k)
		}
	}
	if m.key(keyEsc) {
		t.Fatal("esc quit the program")
	}
	if strings.Contains(frame(m, 200, 60), "Verdicts") {
		t.Error("esc did not close the help")
	}
}

// While the help is open the row keys do not act on the list behind it, and q
// still quits.
func TestTUIHelpKeysDoNotLeak(t *testing.T) {
	m := demoModel(t)
	m.key(keyHelp)
	m.key([]byte{'s'})
	m.key(keyEnter)
	if m.filter != "" || len(m.expanded) != 0 {
		t.Errorf("keys reached the list behind the help: filter %q, expanded %v", m.filter, m.expanded)
	}
	if !m.key([]byte{'q'}) {
		t.Error("q did not quit from the help")
	}
}

// On a small terminal the help scrolls: ↓ reaches its last line, and ↑ the
// legend again.
func TestTUIHelpScrolls(t *testing.T) {
	m := demoModel(t)
	m.key(keyHelp)
	const end = "--explain."
	if strings.Contains(frame(m, 60, 12), end) {
		t.Fatal("the whole help fits in 60x12; the test needs a smaller frame")
	}
	for range 100 {
		m.key(keyDown)
	}
	if fr := frame(m, 60, 12); !strings.Contains(fr, end) {
		t.Errorf("↓ never reached the end of the help:\n%s", fr)
	}
	for range 100 {
		m.key([]byte("\x1b[A"))
	}
	if fr := frame(m, 60, 12); !strings.Contains(fr, "Verdicts") {
		t.Errorf("↑ did not come back to the top:\n%s", fr)
	}
}

// The frame keeps its exact size with the help open.
func TestTUIFrameFitsWithHelp(t *testing.T) {
	m := demoModel(t)
	m.key(keyHelp)
	for _, size := range [][2]int{{80, 24}, {120, 40}, {200, 60}, {40, 10}} {
		w, h := size[0], size[1]
		for range 3 {
			ls := m.lines(w, h)
			if len(ls) != h {
				t.Errorf("%dx%d: rendered %d lines", w, h, len(ls))
			}
			for i, l := range ls {
				if n := len([]rune(render.StripANSI(l))); n > w {
					t.Errorf("%dx%d: line %d is %d columns wide: %q", w, h, i, n, render.StripANSI(l))
				}
			}
			m.key(keyDown)
		}
	}
}

// The footer says how to open the help.
func TestTUIFooterNamesHelp(t *testing.T) {
	m := demoModel(t)
	if fr := frame(m, 120, 30); !strings.Contains(fr, "? help") {
		t.Errorf("the footer does not mention '? help':\n%s", fr)
	}
}
