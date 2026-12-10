package v1alpha1

import (
	"strings"
	"testing"
)

func TestPipelineRunNameDoesNotCollideForLongNames(t *testing.T) {
	prefix := "a-very-long-agent-name-that-exceed"
	first := PipelineRunName("alice-agents", prefix+"-one")
	second := PipelineRunName("alice-agents", prefix+"-two")
	if first == second {
		t.Fatalf("long agent names collided: %s", first)
	}
	if len(first) > 63 {
		t.Fatalf("PipelineRun name is too long: %d", len(first))
	}
}

func TestPipelineRunNameIsNamespaceScoped(t *testing.T) {
	first := PipelineRunName("alice-agents", "demo")
	second := PipelineRunName("bob-agents", "demo")
	if first == second {
		t.Fatalf("same agent name in different namespaces collided: %s", first)
	}
}

func TestPipelineRunMatches(t *testing.T) {
	labels := map[string]string{
		AgentLabel:   "demo",
		ProjectLabel: "alice-agents",
	}
	if !PipelineRunMatches(labels, "alice-agents", "demo") {
		t.Fatal("matching labels were rejected")
	}
	if PipelineRunMatches(labels, "bob-agents", "demo") {
		t.Fatal("a run for another namespace was accepted")
	}
	if PipelineRunMatches(labels, "alice-agents", "other") {
		t.Fatal("a run for another agent was accepted")
	}
	if PipelineRunMatches(nil, "alice-agents", "demo") {
		t.Fatal("unlabelled run was accepted")
	}
}

func TestPipelineRunNameForBuildIsUniqueAndBounded(t *testing.T) {
	namespace := "a-long-namespace-name-for-an-organization-agents"
	agent := "a-very-long-agent-name-that-exceeds-the-kubernetes-limit"
	first := PipelineRunNameForBuild(namespace, agent, "1796844040000000001")
	second := PipelineRunNameForBuild(namespace, agent, "1796844040000000002")
	if first == second {
		t.Fatalf("build IDs collided: %s", first)
	}
	if len(first) > 63 {
		t.Fatalf("PipelineRun name is too long: %d", len(first))
	}
	if !strings.HasPrefix(PipelineRunNameForBuild(namespace, agent, "x"), "agent-build-") {
		// keep the build namespace readable for operators
		t.Fatal("unexpected PipelineRun name prefix")
	}
}
