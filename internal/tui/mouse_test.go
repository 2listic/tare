package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/2listic/tare/internal/render"
)

// at finds the first screen cell, 1-based as the terminal reports it, where
// want starts on a line that also contains on. It fails the test if absent.
func at(t *testing.T, m *tuiModel, w, h int, on, want string) (x, y int) {
	t.Helper()
	for i, l := range m.lines(w, h) {
		l = render.StripANSI(l)
		if !strings.Contains(l, on) {
			continue
		}
		if b := strings.Index(l, want); b >= 0 {
			return len([]rune(l[:b])) + 1, i + 1
		}
	}
	t.Fatalf("%q is not on a line with %q", want, on)
	return 0, 0
}

// sgrClick is a left press and release at (x, y) in SGR (1006) encoding, the
// way a terminal delivers one click: both events in one read.
func sgrClick(x, y int) []byte {
	return []byte(fmt.Sprintf("\x1b[<0;%d;%dM\x1b[<0;%d;%dm", x, y, x, y))
}

// A click on a code opens its explanation, and a second click closes it.
func TestTUIClickOnCodeExplainsIt(t *testing.T) {
	m := demoModel(t)
	f := openRow(t, m, 3)
	codes, texts := explainPairs(f)

	x, y := at(t, m, 120, 40, "codes", codes[2])
	m.key(sgrClick(x+1, y)) // inside the token, not on its first cell
	if fr := frame(m, 120, 40); !explained(fr, codes[2], texts[2]) {
		t.Fatalf("clicking %s did not explain it:\n%s", codes[2], fr)
	}
	// The keyboard continues from the clicked code.
	m.key(keyLeft)
	if fr := frame(m, 120, 40); !explained(fr, codes[1], texts[1]) {
		t.Errorf("← after a click did not move to %s:\n%s", codes[1], fr)
	}
	x, y = at(t, m, 120, 40, "codes", codes[1])
	m.key(sgrClick(x, y))
	if fr := frame(m, 120, 40); explained(fr, codes[1], texts[1]) {
		t.Errorf("a second click on %s did not close it", codes[1])
	}
}

// A click on another row moves the cursor there and opens it, as Enter would.
func TestTUIClickOnRowSelectsIt(t *testing.T) {
	m := demoModel(t)
	vis := m.visible()
	target := len(vis) - 1
	name := m.rows[vis[target]].name
	_ = frame(m, 120, 60)
	x, y := at(t, m, 120, 60, name, name)
	m.key(sgrClick(x, y))
	if m.cursor != target {
		t.Fatalf("click on %q left the cursor at %d, want %d", name, m.cursor, target)
	}
	if !m.expanded[vis[target]] {
		t.Error("click on a row did not open it")
	}
	// Clicks outside any row (the header) change nothing.
	m.key(sgrClick(1, 1))
	if m.cursor != target {
		t.Error("a click on the header moved the cursor")
	}
}

// The wheel scrolls; a release or motion report does nothing.
func TestTUIWheelScrolls(t *testing.T) {
	m := demoModel(t)
	_ = frame(m, 120, 30)
	m.key([]byte("\x1b[<65;10;10M"))
	if m.cursor == 0 {
		t.Fatal("wheel down did not scroll")
	}
	m.key([]byte("\x1b[<64;10;10M"))
	if m.cursor != 0 {
		t.Errorf("wheel up did not scroll back, cursor %d", m.cursor)
	}
	m.key([]byte("\x1b[<0;10;10m"))
	if m.cursor != 0 {
		t.Error("a button release acted as a click")
	}
}

// Garbage after the SGR introducer must not panic or quit.
func TestTUIMalformedMouseIsIgnored(t *testing.T) {
	m := demoModel(t)
	_ = frame(m, 80, 24)
	for _, b := range []string{"\x1b[<", "\x1b[<0;", "\x1b[<0;x;yM", "\x1b[<0;999;999M", "\x1b[<0;-1;-1M"} {
		if m.key([]byte(b)) {
			t.Errorf("%q quit", b)
		}
	}
}

// A report split across two reads is one report: the second half never types
// into the search, the first never cancels it, and the click still lands.
func TestTUISplitMouseReport(t *testing.T) {
	for _, cut := range []int{1, 2, 3, 6, 9} {
		m := demoModel(t)
		vis := m.visible()
		target := len(vis) - 1
		name := m.rows[vis[target]].name
		_ = frame(m, 120, 60)
		x, y := at(t, m, 120, 60, name, name)
		click := []byte(fmt.Sprintf("\x1b[<0;%d;%dM", x, y))

		m.key([]byte("/"))
		m.key([]byte("a"))
		m.key([]byte("b"))
		m.key(click[:cut])
		m.key(click[cut:])
		// cut 1 leaves a lone ESC, which is the Esc key: a terminal never
		// splits there in practice, and holding every Esc would delay it.
		if cut == 1 {
			continue
		}
		if !m.scanning || m.search != "ab" {
			t.Errorf("cut %d: scanning %v, search %q; want the search ab untouched", cut, m.scanning, m.search)
		}
	}

	// Outside a search the split click lands where it was aimed.
	m := demoModel(t)
	vis := m.visible()
	target := len(vis) - 1
	name := m.rows[vis[target]].name
	_ = frame(m, 120, 60)
	x, y := at(t, m, 120, 60, name, name)
	click := []byte(fmt.Sprintf("\x1b[<0;%d;%dM", x, y))
	m.key(click[:5])
	m.key(click[5:])
	if m.cursor != target || !m.expanded[vis[target]] {
		t.Errorf("a split click did not select and open %q: cursor %d", name, m.cursor)
	}

	// A fragment the next read does not continue is dropped, and that read
	// is still a key.
	m = demoModel(t)
	m.key([]byte("\x1b[<0;1"))
	m.key([]byte("/"))
	if !m.scanning {
		t.Error("a key after a dangling fragment was swallowed")
	}
}
