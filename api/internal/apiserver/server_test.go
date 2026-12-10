package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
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

func TestEnsureAgentAwakeWaitsForReady(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "sleepy", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Name: "m"},
			DesiredState: v1alpha1.DesiredStateOffloaded,
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseOffloaded},
	}
	kube := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Agent{}).
		WithObjects(agent).
		Build()
	s := New(Options{Client: kube, WakeTimeout: 2 * time.Second, WakePollInterval: 5 * time.Millisecond})
	key := types.NamespacedName{Namespace: "ideabot", Name: "sleepy"}

	// Stand in for the controller: once the API records desiredState=Running,
	// mark the workload ready.
	controller := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			var current v1alpha1.Agent
			if err := kube.Get(context.Background(), key, &current); err != nil {
				controller <- err
				return
			}
			if current.Spec.DesiredState == v1alpha1.DesiredStateRunning {
				current.Status.Phase = v1alpha1.PhaseRunning
				current.Status.AvailableReplicas = 1
				current.Status.ObservedGeneration = current.Generation
				controller <- kube.Status().Update(context.Background(), &current)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		controller <- errors.New("controller did not see desiredState=Running")
	}()

	got, err := s.ensureAgentAwake(context.Background(), key, agent)
	if err != nil {
		t.Fatalf("ensureAgentAwake: %v", err)
	}
	if got.Status.Phase != v1alpha1.PhaseRunning || got.Status.AvailableReplicas != 1 {
		t.Fatalf("status = %#v", got.Status)
	}
	if err := <-controller; err != nil {
		t.Fatal(err)
	}
}

func TestEnsureAgentAwakeTimesOutAndKeepsRunningIntent(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "sleepy", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Name: "m"},
			DesiredState: v1alpha1.DesiredStateOffloaded,
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseOffloaded},
	}
	kube := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Agent{}).
		WithObjects(agent).
		Build()
	s := New(Options{Client: kube, WakeTimeout: 30 * time.Millisecond, WakePollInterval: 5 * time.Millisecond})
	key := types.NamespacedName{Namespace: "ideabot", Name: "sleepy"}

	if _, err := s.ensureAgentAwake(context.Background(), key, agent); !errors.Is(err, errAgentWakeTimeout) {
		t.Fatalf("error = %v, want wake timeout", err)
	}
	var current v1alpha1.Agent
	if err := kube.Get(context.Background(), key, &current); err != nil {
		t.Fatal(err)
	}
	if current.Spec.DesiredState != v1alpha1.DesiredStateRunning {
		t.Fatalf("desiredState = %q, want Running", current.Spec.DesiredState)
	}
}

func TestChatWakesOffloadedAgentAndReturnsTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "sleepy", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Name: "m"},
			DesiredState: v1alpha1.DesiredStateOffloaded,
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseOffloaded},
	}
	kube := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Agent{}).
		WithObjects(agent).
		Build()
	s := New(Options{Client: kube, WakeTimeout: 30 * time.Millisecond, WakePollInterval: 5 * time.Millisecond})

	ctx := context.WithValue(context.Background(), sessionKey{}, session{Namespace: "ideabot"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/sleepy/chat", strings.NewReader(`{"prompt":"hello"}`))
	req = req.WithContext(ctx)
	req.SetPathValue("name", "sleepy")
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)

	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var current v1alpha1.Agent
	if err := kube.Get(context.Background(), types.NamespacedName{Namespace: "ideabot", Name: "sleepy"}, &current); err != nil {
		t.Fatal(err)
	}
	if current.Spec.DesiredState != v1alpha1.DesiredStateRunning {
		t.Fatalf("desiredState = %q, want Running", current.Spec.DesiredState)
	}
}

func TestChatRejectsInvalidBodyWithoutWaking(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "sleepy", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Name: "m"},
			DesiredState: v1alpha1.DesiredStateOffloaded,
		},
		Status: v1alpha1.AgentStatus{Phase: v1alpha1.PhaseOffloaded},
	}
	kube := clientfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.Agent{}).
		WithObjects(agent).
		Build()
	s := New(Options{Client: kube})

	ctx := context.WithValue(context.Background(), sessionKey{}, session{Namespace: "ideabot"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/sleepy/chat", strings.NewReader(`{`))
	req = req.WithContext(ctx)
	req.SetPathValue("name", "sleepy")
	rec := httptest.NewRecorder()
	s.handleChat(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var current v1alpha1.Agent
	if err := kube.Get(context.Background(), types.NamespacedName{Namespace: "ideabot", Name: "sleepy"}, &current); err != nil {
		t.Fatal(err)
	}
	if current.Spec.DesiredState != v1alpha1.DesiredStateOffloaded {
		t.Fatalf("desiredState = %q, want Offloaded", current.Spec.DesiredState)
	}
}
