package report

import (
	"fmt"
	"strings"
	"testing"

	"github.com/2listic/tare/internal/analyze"
)

// Issue #20: the restart churn reason names the pod that kept restarting and
// the node it ran on. Neither is the workload's name nor necessarily one of
// its current nodes (the pod may be gone), so both must be hashed on their own.
func TestRedactHidesRestartPodAndNode(t *testing.T) {
	r := &Report{Findings: []analyze.Finding{{
		Namespace: "payments", Workload: "Deployment/ledger", Container: "api",
		RestartPod: "ledger-6d9f-x2kqp", RestartNode: "worker-gone-7",
		Reasons: []analyze.Reason{{
			Code: analyze.RestartChurn, Subject: "ledger-6d9f-x2kqp",
			Text: "pod ledger-6d9f-x2kqp on node worker-gone-7 restarted 5 times",
		}},
	}}}
	Redact(r)
	out := fmt.Sprintf("%+v", *r)
	for _, secret := range []string{"ledger-6d9f-x2kqp", "worker-gone-7"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q survived redaction: %s", secret, out)
		}
	}
	if !strings.Contains(r.Findings[0].Reasons[0].Text, "restarted 5 times") {
		t.Errorf("the prose did not survive: %s", r.Findings[0].Reasons[0].Text)
	}
}
