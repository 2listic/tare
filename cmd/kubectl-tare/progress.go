package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// progressf says what the run is waiting for.
//
// A cluster-wide report is mostly a pod list and a dozen range queries, and on
// a large cluster that is minutes of complete silence followed, at worst, by a
// timeout. Silence is indistinguishable from a hang, and the first thing a new
// user does about a hang is kill it.
//
// It writes to stderr, and only to a terminal: a report piped into jq or a file
// belongs to a script, and a script does not need to be told what is happening.
func progressf(format string, args ...any) {
	if bar := stderrBar(); bar != nil {
		bar.printf(format, args...)
	}
}

// queryProgress feeds the Prometheus queries to the progress bar. A line per
// query was fifty lines of scrolling for one report; the bar is one line that
// still says how far along the run is and what finished last.
func queryProgress(done, total int, name string, _ time.Duration) {
	if bar := stderrBar(); bar != nil {
		bar.update(done, total, name)
	}
}

// queriesDone ends the bar with its summary line, before the report is
// written under it.
func queriesDone() {
	if bar := stderrBar(); bar != nil {
		bar.finish()
	}
}

var (
	barOnce sync.Once
	theBar  *queryBar
)

// stderrBar is the run's bar, or nil when stderr is not a terminal.
func stderrBar() *queryBar {
	barOnce.Do(func() {
		fd := int(os.Stderr.Fd())
		if !term.IsTerminal(fd) {
			return
		}
		theBar = &queryBar{out: os.Stderr, now: time.Now, cols: func() int {
			if w, _, err := term.GetSize(fd); err == nil && w > 0 {
				return w
			}
			return 80
		}}
	})
	return theBar
}

// queryBar is one status line redrawn in place. Messages printed while it is
// up go above it, and finish replaces it with a summary, so what is left on
// the screen is the messages and one line about the queries.
type queryBar struct {
	out  io.Writer
	cols func() int
	now  func() time.Time

	mu          sync.Mutex
	start       time.Time
	done, total int
	name        string
	shown       bool // the bar is on screen, on the current line
}

const eraseLine = "\r\x1b[K"

func (b *queryBar) update(done, total int, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.start.IsZero() {
		b.start = b.now()
	}
	b.done, b.total, b.name = done, total, name
	b.draw()
}

func (b *queryBar) draw() {
	fmt.Fprint(b.out, eraseLine+barLine(b.done, b.total, b.now().Sub(b.start), b.name, b.cols()))
	b.shown = true
}

func (b *queryBar) printf(format string, args ...any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.shown {
		fmt.Fprint(b.out, eraseLine)
	}
	fmt.Fprintf(b.out, "... "+format+"\n", args...)
	if b.shown {
		b.draw()
	}
}

func (b *queryBar) finish() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.shown {
		return
	}
	fmt.Fprintf(b.out, eraseLine+"... %d queries in %.1fs\n", b.done, b.now().Sub(b.start).Seconds())
	b.shown = false
	b.start, b.done, b.total = time.Time{}, 0, 0
}

// barLine is the bar for done of total queries, shorter than width so the
// terminal never wraps it: "... querying [████░░░░] 12/52  3.4s  memory".
func barLine(done, total int, elapsed time.Duration, name string, width int) string {
	count := fmt.Sprintf(" %d/%d  %.1fs", done, total, elapsed.Seconds())
	room := width - 1 - len([]rune("... querying []")) - len([]rune(count))
	cells := min(30, room)
	bar := ""
	if cells >= 4 {
		filled := 0
		if total > 0 {
			filled = min(cells*done/total, cells)
		}
		bar = " [" + strings.Repeat("█", filled) + strings.Repeat("░", cells-filled) + "]"
	}
	line := "... querying" + bar + count
	if name != "" {
		line += "  " + name
	}
	if r := []rune(line); len(r) > width-1 {
		line = string(r[:max(width-1, 0)])
	}
	return line
}

func scopeName(namespaces []string) string {
	if len(namespaces) == 0 {
		return "every namespace"
	}
	return "namespace " + strings.Join(namespaces, ", ")
}

// deadlineHint turns the one error a large cluster is most likely to produce
// into an instruction. A bare "context deadline exceeded" tells the user
// nothing about which of the two knobs to reach for.
func deadlineHint(ctx context.Context, err error, timeout time.Duration) error {
	if err == nil {
		return nil
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w\n  the run did not finish within --timeout %s.\n"+
		"  Narrow it:  kubectl tare report -n <namespace>\n"+
		"  Or wait longer:  kubectl tare report --timeout 30m\n"+
		"  A shorter --window also makes the Prometheus queries cheaper", err, timeout)
}
