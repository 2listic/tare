package discover

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// A node matches required node affinity the way the scheduler reads it: the
// terms are ORed, the requirements inside a term ANDed. KubeVirt keeps a VM
// off nodes it cannot run on with DoesNotExist terms rather than selector
// labels, and a replay that ignored them moved VMs where the scheduler would
// refuse them.
func TestNodeMatchesAffinity(t *testing.T) {
	req := func(key string, op corev1.NodeSelectorOperator, vals ...string) corev1.NodeSelectorRequirement {
		return corev1.NodeSelectorRequirement{Key: key, Operator: op, Values: vals}
	}
	term := func(rs ...corev1.NodeSelectorRequirement) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: rs}
	}
	n := Node{Name: "worker-1", Labels: map[string]string{
		"zone": "a", "cpus": "16", "cpu-feature.node.kubevirt.io/svm": "true"}}
	for _, tc := range []struct {
		name  string
		terms []corev1.NodeSelectorTerm
		want  bool
	}{
		{"no terms", nil, true},
		{"In", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpIn, "a", "b"))}, true},
		{"In, other value", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpIn, "b"))}, false},
		{"NotIn", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpNotIn, "a"))}, false},
		{"NotIn, label absent", []corev1.NodeSelectorTerm{term(req("rack", corev1.NodeSelectorOpNotIn, "1"))}, true},
		{"Exists", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpExists))}, true},
		{"DoesNotExist, absent", []corev1.NodeSelectorTerm{term(req("node-labeller.kubevirt.io/obsolete-host-model", corev1.NodeSelectorOpDoesNotExist))}, true},
		{"DoesNotExist, present", []corev1.NodeSelectorTerm{term(req("cpu-feature.node.kubevirt.io/svm", corev1.NodeSelectorOpDoesNotExist))}, false},
		{"Gt", []corev1.NodeSelectorTerm{term(req("cpus", corev1.NodeSelectorOpGt, "8"))}, true},
		{"Lt", []corev1.NodeSelectorTerm{term(req("cpus", corev1.NodeSelectorOpLt, "8"))}, false},
		{"Gt, not a number", []corev1.NodeSelectorTerm{term(req("zone", corev1.NodeSelectorOpGt, "8"))}, false},
		{"requirements are ANDed", []corev1.NodeSelectorTerm{term(
			req("zone", corev1.NodeSelectorOpIn, "a"),
			req("cpu-feature.node.kubevirt.io/svm", corev1.NodeSelectorOpDoesNotExist))}, false},
		{"terms are ORed", []corev1.NodeSelectorTerm{
			term(req("zone", corev1.NodeSelectorOpIn, "b")),
			term(req("cpus", corev1.NodeSelectorOpExists))}, true},
		{"an empty term matches nothing", []corev1.NodeSelectorTerm{{}}, false},
		{"matchFields on the name", []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			req("metadata.name", corev1.NodeSelectorOpIn, "worker-1")}}}, true},
		{"matchFields on another name", []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{
			req("metadata.name", corev1.NodeSelectorOpNotIn, "worker-1")}}}, false},
	} {
		if got := n.MatchesAffinity(tc.terms); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The pod's required node-affinity terms reach the replay whether or not
// they pin it: KubeVirt's own are ignored for pinning but still decide where
// a migratable VM can go. Preferred terms do not stop the scheduler and are
// not carried.
func TestPodCarriesRequiredNodeAffinity(t *testing.T) {
	p := launcher("vms", "virt-launcher-db-abcde", "db", "compute")
	p.Spec.Affinity = kubevirtLauncherAffinity()
	got := podFromVM(p, "VirtualMachine/db", nil, &VMSpec{LiveMigratable: true, LiveMigratableKnown: true, EvictionStrategy: "LiveMigrate"})
	if got.Pinned {
		t.Fatalf("KubeVirt's own affinity pinned the VM: %s", got.PinReason)
	}
	if len(got.NodeAffinity) != 1 || len(got.NodeAffinity[0].MatchExpressions) != 2 {
		t.Errorf("required terms not carried: %+v", got.NodeAffinity)
	}
	if got := podFrom(launcher("vms", "virt-launcher-x-abcde", "x", "compute"), "VirtualMachine/x", nil); got.NodeAffinity != nil {
		t.Errorf("a pod without affinity carries %+v", got.NodeAffinity)
	}
}
