package analyze

import (
	"slices"
	"testing"
	"time"

	"github.com/2listic/tare/internal/discover"
	"github.com/2listic/tare/internal/metrics"
)

// KNOWN-FAILURES 72: a live migration leaves its source virt-launcher pod
// Completed on the old node, and the report listed the VM on both nodes.
// Likewise a pod a rollout replaced, or a Failed (evicted) one.
func TestFinishedPodsAreNotWhereAWorkloadRuns(t *testing.T) {
	vm := &discover.VMSpec{VM: "db", VMI: "db"}
	cs := []discover.Container{
		{Namespace: "vms", Pod: "virt-launcher-db-new", Name: "compute", Workload: "VirtualMachine/db",
			WorkloadKind: "VirtualMachine", Node: "n1", VM: vm},
		{Namespace: "vms", Pod: "virt-launcher-db-old", Name: "compute", Workload: "VirtualMachine/db",
			WorkloadKind: "VirtualMachine", Node: "n2", VM: vm, Finished: true},
		{Namespace: "web", Pod: "api-1", Name: "app", Workload: "Deployment/api",
			WorkloadKind: "Deployment", Node: "n1"},
		{Namespace: "web", Pod: "api-0", Name: "app", Workload: "Deployment/api",
			WorkloadKind: "Deployment", Node: "n3", Finished: true},
	}
	fs := Run(cs, map[metrics.Key]*metrics.Observation{}, time.Hour, DefaultThresholds())
	if len(fs) != 2 {
		t.Fatalf("%d findings, want 2", len(fs))
	}
	for _, f := range fs {
		if !slices.Equal(f.Nodes, []string{"n1"}) {
			t.Errorf("%s: Nodes = %v, want [n1]: a finished pod holds no node", f.Workload, f.Nodes)
		}
		if f.Pods != 1 {
			t.Errorf("%s: Pods = %d, want 1: a finished pod is not one of its pods", f.Workload, f.Pods)
		}
	}
}

// A pod waiting for a node holds nothing a smaller request would free, so it
// is not one of the workload's pods; savings are multiplied by Pods. A Pending
// pod already bound to a node has its requests reserved there and still counts.
func TestUnscheduledPodIsNotAReplica(t *testing.T) {
	cs := []discover.Container{
		{Namespace: "ceph", Pod: "prov-a", Name: "csi", Workload: "Deployment/prov", WorkloadKind: "Deployment", Node: "n1"},
		{Namespace: "ceph", Pod: "prov-b", Name: "csi", Workload: "Deployment/prov", WorkloadKind: "Deployment", Node: "n2", Pending: true},
		{Namespace: "ceph", Pod: "prov-c", Name: "csi", Workload: "Deployment/prov", WorkloadKind: "Deployment", Pending: true},
	}
	fs := Run(cs, map[metrics.Key]*metrics.Observation{}, time.Hour, DefaultThresholds())
	if len(fs) != 1 {
		t.Fatalf("%d findings, want 1", len(fs))
	}
	if f := fs[0]; f.Pods != 2 || !slices.Equal(f.Nodes, []string{"n1", "n2"}) {
		t.Errorf("Pods = %d, Nodes = %v; want 2 on [n1 n2]: only the unscheduled pod is left out", f.Pods, f.Nodes)
	}
}
