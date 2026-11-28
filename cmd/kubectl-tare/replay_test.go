package main

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/2listic/tare/internal/discover"
)

func replayNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"kubernetes.io/hostname": name}},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func replayPod(ns, name, node, mem string, sel map[string]string, owner *metav1.OwnerReference) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.PodSpec{NodeName: node, NodeSelector: sel, Containers: []corev1.Container{{
			Name: "app", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse(mem),
			}},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if owner != nil {
		p.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return p
}

// The lab of KNOWN-FAILURES 71: a report scoped to "app" (-n app), whose one
// movable pod sits alone on n2. n1 looks almost empty from inside "app", but
// "infra" holds 3Gi of it. A replay that packs only the scoped pods moves the
// app's 2Gi onto n1 and calls n2 emptiable; the scheduler would refuse.
func replayLab() *fake.Clientset {
	yes := true
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app"}}
	return fake.NewSimpleClientset(
		replayNode("n1"), replayNode("n2"), rs,
		replayPod("infra", "agent", "n1", "3Gi", map[string]string{"kubernetes.io/hostname": "n1"}, nil),
		replayPod("app", "web-1", "n2", "2Gi", nil,
			&metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web", Controller: &yes}),
	)
}

func TestNodeReplayCountsPodsOutsideTheScope(t *testing.T) {
	kc := discover.NewWithClientset(replayLab())
	ctx := context.Background()
	delta, commitment, _ := replayNodes(ctx, kc, kc.Nodes(ctx), nil)
	if !delta.Trustworthy {
		t.Fatalf("replay refused: %s", delta.SelfCheck)
	}
	if len(delta.EmptyToday) != 0 {
		t.Errorf("EmptyToday = %v: n1's free 1Gi cannot take web-1's 2Gi once infra's 3Gi is counted", delta.EmptyToday)
	}
	var n1 int64
	for _, c := range commitment {
		if c.Node == "n1" {
			n1 = c.ReqMem
		}
	}
	if n1 != 3<<30 {
		t.Errorf("n1 commits %d bytes, want infra's 3Gi", n1)
	}
}

func TestNodeReplayRefusesWithoutEveryPod(t *testing.T) {
	cs := replayLab()
	cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == "" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("cluster-wide list denied"))
		}
		return false, nil, nil
	})
	kc := discover.NewWithClientset(cs)
	ctx := context.Background()
	delta, commitment, _ := replayNodes(ctx, kc, kc.Nodes(ctx), nil)
	if delta.Trustworthy || commitment != nil {
		t.Errorf("a replay without every namespace's pods must be refused, got Trustworthy=%v, %d commitments",
			delta.Trustworthy, len(commitment))
	}
}
