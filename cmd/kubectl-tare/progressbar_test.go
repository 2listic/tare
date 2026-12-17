package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// The bar line fits the terminal at every width, so a redraw never wraps onto
// a second line that the next \r cannot reach.
func TestBarLineFits(t *testing.T) {
	for width := 10; width <= 200; width++ {
		for _, d := range []int{0, 1, 26, 51, 52} {
			l := barLine(d, 52, 12300*time.Millisecond, "cpu-wait self-check", width)
			if n := len([]rune(l)); n >= width {
				t.Fatalf("width %d, %d/52: line is %d columns: %q", width, d, n, l)
			}
		}
	}
}

// The bar fills in proportion, and says how far along and what finished last.
func TestBarLineFills(t *testing.T) {
	count := func(l, r string) int { return strings.Count(l, r) }
	empty := barLine(0, 10, 0, "memory", 100)
	half := barLine(5, 10, time.Second, "memory", 100)
	full := barLine(10, 10, 2*time.Second, "memory", 100)
	if count(empty, "█") != 0 || count(full, "░") != 0 {
		t.Errorf("empty or full bar is wrong:\n%q\n%q", empty, full)
	}
	f, e := count(half, "█"), count(half, "░")
	if f == 0 || e == 0 || f-e > 1 || e-f > 1 {
		t.Errorf("half bar is not half: %d filled, %d empty: %q", f, e, half)
	}
	for _, want := range []string{"5/10", "memory", "1.0s"} {
		if !strings.Contains(half, want) {
			t.Errorf("%q does not say %q", half, want)
		}
	}
	if l := barLine(0, 0, 0, "", 80); strings.Contains(l, "NaN") {
		t.Errorf("an empty run draws %q", l)
	}
}

// The bar redraws one line in place; a message printed while it is up goes
// above it on its own line; finish leaves one summary line.
func TestQueryBarDrawsInPlace(t *testing.T) {
	var out bytes.Buffer
	clock := time.Unix(0, 0)
	b := &queryBar{out: &out, cols: func() int { return 80 }, now: func() time.Time { return clock }}
	b.update(1, 3, "memory")
	clock = clock.Add(time.Second)
	b.update(2, 3, "cpu-peak")
	if s := out.String(); strings.Contains(s, "\n") || strings.Count(s, "\r") < 2 {
		t.Fatalf("updates are not redrawn in place: %q", s)
	}
	out.Reset()
	b.printf("%d containers", 83)
	s := out.String()
	if !strings.Contains(s, "... 83 containers\n") || !strings.HasSuffix(s, barLine(2, 3, time.Second, "cpu-peak", 80)) {
		t.Errorf("a message did not go above the bar and the bar back under it: %q", s)
	}
	out.Reset()
	clock = clock.Add(time.Second)
	b.update(3, 3, "cpu-wait")
	b.finish()
	s = out.String()
	if !strings.HasSuffix(s, "\n") || !strings.Contains(s, "3 queries in 2.0s") {
		t.Errorf("finish did not leave a summary line: %q", s)
	}
	out.Reset()
	b.finish()
	b.printf("after")
	if s := out.String(); s != "... after\n" {
		t.Errorf("after finish, output is not plain: %q", s)
	}
}

// Nothing drawn means nothing to finish: a run with no queries prints no
// summary.
func TestQueryBarSilentWithoutQueries(t *testing.T) {
	var out bytes.Buffer
	b := &queryBar{out: &out, cols: func() int { return 80 }, now: time.Now}
	b.finish()
	if out.Len() != 0 {
		t.Errorf("finish printed %q with no queries", out.String())
	}
}
