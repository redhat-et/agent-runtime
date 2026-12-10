package controller

import (
	"testing"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testAgent() *v1alpha1.Agent {
	return &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "ideabot-planner", Namespace: "ideabot"},
		Spec: v1alpha1.AgentSpec{
			Model:        v1alpha1.ModelSpec{Provider: "openai-compatible", Name: "gpt-4o-mini"},
			DesiredState: v1alpha1.DesiredStateRunning,
			Sandbox:      v1alpha1.SandboxSpec{Egress: "allowlist", Isolation: "namespace", TTL: "4h"},
			Template:     "text-lab",
		},
	}
}

func TestBuildDeploymentRunning(t *testing.T) {
	agent := testAgent()
	dep := buildDeployment(agent, &resolvedWorkload{Image: "localhost/agent-demo:dev", Port: 8080}, nil, false)

	if got := *dep.Spec.Replicas; got != 1 {
		t.Fatalf("replicas = %d, want 1", got)
	}
	if dep.Name != agent.Name || dep.Namespace != agent.Namespace {
		t.Fatalf("unexpected object identity %s/%s", dep.Namespace, dep.Name)
	}
	// The selector must stay a subset of the pod labels or the Deployment is
	// rejected by the API server.
	for k, v := range dep.Spec.Selector.MatchLabels {
		if dep.Spec.Template.Labels[k] != v {
			t.Fatalf("selector label %s=%s missing from pod template", k, v)
		}
	}
	container := dep.Spec.Template.Spec.Containers[0]
	if container.Image != "localhost/agent-demo:dev" {
		t.Fatalf("image = %s", container.Image)
	}
	if container.SecurityContext == nil || container.SecurityContext.AllowPrivilegeEscalation == nil || *container.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("privilege escalation must be disabled")
	}
	if len(container.Env) == 0 || container.ReadinessProbe == nil || container.LivenessProbe == nil {
		t.Fatal("expected env and both probes")
	}
}

func TestBuildDeploymentOffloadedScalesToZero(t *testing.T) {
	agent := testAgent()
	agent.Spec.DesiredState = v1alpha1.DesiredStateOffloaded

	dep := buildDeployment(agent, &resolvedWorkload{Image: "localhost/agent-demo:dev", Port: 8080}, nil, false)
	if got := *dep.Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d, want 0", got)
	}
}

func TestBuildDeploymentCarriesRestartAnnotation(t *testing.T) {
	agent := testAgent()
	agent.Annotations = map[string]string{v1alpha1.RestartedAtAnnotation: "2026-01-01T00:00:00Z"}

	dep := buildDeployment(agent, &resolvedWorkload{Image: "img", Port: 8080}, nil, false)
	if got := dep.Spec.Template.Annotations[v1alpha1.RestartedAtAnnotation]; got != "2026-01-01T00:00:00Z" {
		t.Fatalf("restart annotation = %q", got)
	}
}

func TestBuildServiceSelectsAgentPods(t *testing.T) {
	agent := testAgent()
	svc := buildService(agent)

	if svc.Spec.Type != "ClusterIP" {
		t.Fatalf("type = %s", svc.Spec.Type)
	}
	if svc.Spec.Selector["app.kubernetes.io/name"] != agent.Name {
		t.Fatalf("selector = %v", svc.Spec.Selector)
	}
	if svc.Spec.Ports[0].Port != AgentPort {
		t.Fatalf("port = %d", svc.Spec.Ports[0].Port)
	}
}

func TestNetworkPolicyEgressByMode(t *testing.T) {
	tests := []struct {
		egress string
		rules  int
	}{
		{"deny-all", 1},  // DNS only
		{"allowlist", 2}, // DNS + HTTPS
		{"proxy", 2},
	}
	for _, tc := range tests {
		agent := testAgent()
		agent.Spec.Sandbox.Egress = tc.egress
		np := buildNetworkPolicy(agent, nil)
		if got := len(np.Spec.Egress); got != tc.rules {
			t.Errorf("%s: egress rules = %d, want %d", tc.egress, got, tc.rules)
		}
		if len(np.Spec.Ingress) != 1 {
			t.Errorf("%s: ingress rules = %d, want 1", tc.egress, len(np.Spec.Ingress))
		}
	}
}

func TestBuildDeploymentLeavesUIDToSCC(t *testing.T) {
	agent := testAgent()
	policy := &resolvedPolicy{RunAsUser: int64Ptr(1001), RunAsGroup: int64Ptr(1001)}
	dep := buildDeployment(agent, &resolvedWorkload{Image: "img", Port: 8080}, policy, true)
	container := dep.Spec.Template.Spec.Containers[0]
	if container.SecurityContext.RunAsUser != nil || container.SecurityContext.RunAsGroup != nil {
		t.Fatal("explicit UID/GID should be omitted when the SCC assigns them")
	}
	if container.SecurityContext.RunAsNonRoot == nil || !*container.SecurityContext.RunAsNonRoot {
		t.Fatal("runAsNonRoot should still be enforced")
	}
}

func TestBuildDeploymentAppliesPolicy(t *testing.T) {
	agent := testAgent()
	agent.Spec.Policy = "network-baseline"
	policy := &resolvedPolicy{
		Name:          "network-baseline",
		Revision:      3,
		Document:      "version: 1\n",
		WritablePaths: []string{"/tmp"},
		RunAsUser:     int64Ptr(1001),
	}

	dep := buildDeployment(agent, &resolvedWorkload{Image: "img", Port: 8080}, policy, false)
	container := dep.Spec.Template.Spec.Containers[0]
	if container.SecurityContext.RunAsUser == nil || *container.SecurityContext.RunAsUser != 1001 {
		t.Fatal("policy uid was not applied to the container")
	}
	if len(dep.Spec.Template.Spec.Volumes) != 1 || dep.Spec.Template.Spec.Volumes[0].EmptyDir == nil {
		t.Fatalf("expected a writable /tmp emptyDir, got %#v", dep.Spec.Template.Spec.Volumes)
	}
	if container.VolumeMounts[0].MountPath != "/tmp" {
		t.Fatalf("mount = %s", container.VolumeMounts[0].MountPath)
	}
	env := envMap(container.Env)
	if env["AGENT_POLICY"] != "network-baseline" || env["AGENT_POLICY_REVISION"] != "3" {
		t.Fatalf("policy env = %v", env)
	}
}

func TestQuarantineStopsWorkloadAndTraffic(t *testing.T) {
	agent := testAgent()
	agent.Spec.DesiredState = v1alpha1.DesiredStateQuarantined

	dep := buildDeployment(agent, &resolvedWorkload{Image: "img", Port: 8080}, nil, false)
	if got := *dep.Spec.Replicas; got != 0 {
		t.Fatalf("replicas = %d, want 0", got)
	}
	np := buildNetworkPolicy(agent, nil)
	if len(np.Spec.Ingress) != 0 || len(np.Spec.Egress) != 0 {
		t.Fatalf("quarantine must deny all traffic, got ingress=%d egress=%d", len(np.Spec.Ingress), len(np.Spec.Egress))
	}
}

func int64Ptr(v int64) *int64 { return &v }

func envMap(env []corev1.EnvVar) map[string]string {
	out := make(map[string]string, len(env))
	for _, e := range env {
		out[e.Name] = e.Value
	}
	return out
}
