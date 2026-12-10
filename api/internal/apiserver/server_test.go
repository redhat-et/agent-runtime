package apiserver

import (
	"context"
	"testing"
	"time"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestToViewRunningAgent(t *testing.T) {
	s := &Server{}
	now := metav1.NewTime(time.Now().Add(-5 * time.Minute))

	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "ideabot-planner", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:            v1alpha1.ModelSpec{Name: "gpt-4o-mini"},
			DesiredState:     v1alpha1.DesiredStateRunning,
			IdleOffloadAfter: "15m",
			Sandbox:          v1alpha1.SandboxSpec{Runtime: "openshell", Isolation: "namespace", Egress: "allowlist", TTL: "4h"},
			Template:         "text-lab",
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseRunning, AvailableReplicas: 1, LastActiveTime: &now, Image: "localhost/agent-demo:dev"},
	}
	tpl := &v1alpha1.AgentTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "text-lab"},
		Spec:       v1alpha1.AgentTemplateSpec{DisplayName: "Text lab", Description: "Reverses text.", Image: "localhost/agent-demo:dev"},
	}

	view := s.toView(context.Background(), agent, tpl, nil)
	if view.Phase != "Running" || view.Runtime != "running" {
		t.Fatalf("phase=%s runtime=%s", view.Phase, view.Runtime)
	}
	if view.Sandbox != "OpenShell" || view.IdlePolicy != "Offload after 15m idle" {
		t.Fatalf("sandbox=%s idle=%s", view.Sandbox, view.IdlePolicy)
	}
	if view.Template != "text-lab" || view.TemplateName != "Text lab" || view.Description != "Reverses text." {
		t.Fatalf("template = %#v", view)
	}
	if view.LastActive != "5m ago" {
		t.Fatalf("lastActive = %s", view.LastActive)
	}
	if view.Image != "localhost/agent-demo:dev" {
		t.Fatalf("image = %s", view.Image)
	}
}

func TestToViewOffloadedAgent(t *testing.T) {
	s := &Server{}
	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "a"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Name: "m"},
			DesiredState: v1alpha1.DesiredStateOffloaded,
			Sandbox:      v1alpha1.SandboxSpec{Runtime: "tidepool", Egress: "deny-all"},
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseOffloaded},
	}

	view := s.toView(context.Background(), agent, nil, nil)
	if view.Phase != "Offloaded" || view.Runtime != "hibernated" {
		t.Fatalf("phase=%s runtime=%s", view.Phase, view.Runtime)
	}
	if view.Sandbox != "Tidepool" {
		t.Fatalf("sandbox = %s", view.Sandbox)
	}
	if view.IdlePolicy != "Never offload" {
		t.Fatalf("idle = %s", view.IdlePolicy)
	}
}

func TestRelativeTime(t *testing.T) {
	cases := []struct {
		offset time.Duration
		want   string
	}{
		{0, "just now"},
		{-90 * time.Second, "1m ago"},
		{-3 * time.Hour, "3h ago"},
		{-49 * time.Hour, "2d ago"},
	}
	for _, tc := range cases {
		if got := relativeTime(time.Now().Add(tc.offset)); got != tc.want {
			t.Errorf("offset %s: got %q, want %q", tc.offset, got, tc.want)
		}
	}
}
