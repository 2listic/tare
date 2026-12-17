package analyze

import (
	"strings"
	"testing"
)

// Every verdict has a meaning for the TUI legend: a verdict added without one
// would show as a bare word, which is the thing the legend exists to explain.
func TestEveryVerdictHasAMeaning(t *testing.T) {
	seen := map[string]Verdict{}
	for _, v := range ReportOrder() {
		got := VerdictMeaning(v)
		if got == "" {
			t.Errorf("%s has no meaning", v)
			continue
		}
		if !strings.HasSuffix(got, ".") {
			t.Errorf("%s: %q is not a sentence", v, got)
		}
		if w, dup := seen[got]; dup {
			t.Errorf("%s and %s have the same meaning", w, v)
		}
		seen[got] = v
	}
	if VerdictMeaning("NOT-A-VERDICT") != "" {
		t.Error("an unknown verdict has a meaning")
	}
}
