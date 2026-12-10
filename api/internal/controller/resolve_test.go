package controller

import (
	"context"
	"testing"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testReconciler(t *testing.T, objs ...runtime.Object) *AgentReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("scheme: %v", err)
	}
	return &AgentReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()}
}

func TestResolveWorkloadUsesTemplate(t *testing.T) {
	tpl := &v1alpha1.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "text-lab"},
		Spec: v1alpha1.AgentTemplateSpec{
			DisplayName: "Text lab",
			Description: "Reverses text.",
			Image:       "localhost/agent-demo:dev",
			Port:        9090,
		},
	}
	r := testReconciler(t, tpl)
	agent := testAgent()
	agent.Spec.Template = "text-lab"

	workload, err := r.resolveWorkload(context.Background(), agent)
	if err != nil {
		t.Fatalf("resolveWorkload: %v", err)
	}
	if workload.Image != "localhost/agent-demo:dev" || workload.Port != 9090 {
		t.Fatalf("image=%s port=%d", workload.Image, workload.Port)
	}
	if workload.Template != "text-lab" || workload.DisplayName != "Text lab" || workload.Description != "Reverses text." {
		t.Fatalf("template=%#v", workload)
	}
}

func TestResolveWorkloadMissingTemplate(t *testing.T) {
	r := testReconciler(t)
	agent := testAgent()
	agent.Spec.Template = "does-not-exist"

	if _, err := r.resolveWorkload(context.Background(), agent); err == nil {
		t.Fatal("expected an error for a missing catalog entry")
	}
}

func TestResolveWorkloadImageOverrideWins(t *testing.T) {
	tpl := &v1alpha1.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "text-lab"},
		Spec:       v1alpha1.AgentTemplateSpec{DisplayName: "Text lab", Description: "d", Image: "tpl:1"},
	}
	r := testReconciler(t, tpl)
	agent := testAgent()
	agent.Spec.Template = "text-lab"
	agent.Spec.Image = "override:2"

	workload, err := r.resolveWorkload(context.Background(), agent)
	if err != nil {
		t.Fatalf("resolveWorkload: %v", err)
	}
	if workload.Image != "override:2" {
		t.Fatalf("image = %s, want the explicit override", workload.Image)
	}
}
