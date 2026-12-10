package controller

import (
	"strconv"
	"strings"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// AgentPortName is the name of the agent HTTP port.
	AgentPortName = "http"
	// AgentPort is the port the agent stub listens on.
	AgentPort int32 = 8080
)

// managedLabels returns the labels shared by every object owned by an Agent.
func managedLabels(agent *v1alpha1.Agent) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       agent.Name,
		"app.kubernetes.io/component":  "agent",
		"app.kubernetes.io/part-of":    "agent-runtime",
		"app.kubernetes.io/managed-by": "agent-runtime",
	}
}

// selectorLabels are the labels used to select the agent's pods. They are a
// strict subset of managedLabels so a later label change cannot orphan pods.
func selectorLabels(agent *v1alpha1.Agent) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":      agent.Name,
		"app.kubernetes.io/component": "agent",
	}
}

func desiredReplicas(agent *v1alpha1.Agent) int32 {
	if agent.Spec.DesiredState == v1alpha1.DesiredStateOffloaded ||
		agent.Spec.DesiredState == v1alpha1.DesiredStateQuarantined ||
		buildFailed(agent) {
		return 0
	}
	return 1
}

// isQuarantined reports whether the operator (or a policy violation) removed
// the workload from service.
func isQuarantined(agent *v1alpha1.Agent) bool {
	return agent.Spec.DesiredState == v1alpha1.DesiredStateQuarantined
}

// isWritablePath reports whether a policy grants write access to a directory.
func isWritablePath(policy *resolvedPolicy, path string) bool {
	if policy == nil {
		return false
	}
	for _, p := range policy.WritablePaths {
		if p == path {
			return true
		}
	}
	return false
}

// writableMounts are the policy paths that can be backed by an emptyDir. Device
// nodes such as /dev/null are granted by the container runtime, not mounted.
func writableMounts(policy *resolvedPolicy) []string {
	if policy == nil {
		return nil
	}
	out := make([]string, 0, len(policy.WritablePaths))
	for _, p := range policy.WritablePaths {
		if strings.HasPrefix(p, "/dev/") || p == "/proc" || p == "/sys" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// resolvedWorkload is the runtime payload resolved from an AgentTemplate.
type resolvedWorkload struct {
	Image       string
	Port        int32
	Template    string
	DisplayName string
	Description string
}

// buildDeployment renders the Deployment for an agent.
func buildDeployment(agent *v1alpha1.Agent, workload *resolvedWorkload, policy *resolvedPolicy, useSCCUID bool) *appsv1.Deployment {
	replicas := desiredReplicas(agent)
	labels := managedLabels(agent)
	selector := selectorLabels(agent)

	port := workload.Port
	if port == 0 {
		port = AgentPort
	}

	policyName := ""
	policyRevision := ""
	if policy != nil {
		policyName = policy.Name
		policyRevision = strconv.FormatInt(int64(policy.Revision), 10)
	}
	env := []corev1.EnvVar{
		{Name: "AGENT_NAME", Value: agent.Name},
		{Name: "AGENT_NAMESPACE", Value: agent.Namespace},
		{Name: "AGENT_MODEL", Value: agent.Spec.Model.Name},
		{Name: "AGENT_MODEL_PROVIDER", Value: agent.Spec.Model.Provider},
		{Name: "AGENT_TEMPLATE", Value: workload.Template},
		{Name: "AGENT_DISPLAY_NAME", Value: workload.DisplayName},
		{Name: "AGENT_DESCRIPTION", Value: workload.Description},
		{Name: "AGENT_EGRESS", Value: agent.Spec.Sandbox.Egress},
		{Name: "AGENT_ISOLATION", Value: agent.Spec.Sandbox.Isolation},
		{Name: "AGENT_TTL", Value: agent.Spec.Sandbox.TTL},
		{Name: "AGENT_POLICY", Value: policyName},
		{Name: "AGENT_POLICY_REVISION", Value: policyRevision},
		{Name: "AGENT_POLICY_HOSTS", Value: strings.Join(policyHosts(policy), ",")},
	}
	if policy != nil {
		// Do not copy the full policy document into the process environment:
		// environment variables are readable by the workload and diagnostic
		// tooling. The policy name/revision and compiled hosts are sufficient.
		if isWritablePath(policy, "/tmp") {
			env = append(env, corev1.EnvVar{Name: "TMPDIR", Value: "/tmp"})
		}
	}

	// The restart annotation is copied onto the pod template so a change
	// forces a rolling replacement, the same contract as kubectl rollout restart.
	podAnnotations := map[string]string{}
	if v, ok := agent.Annotations[v1alpha1.RestartedAtAnnotation]; ok {
		podAnnotations[v1alpha1.RestartedAtAnnotation] = v
	}

	mounts := writableMounts(policy)
	volumes := make([]corev1.Volume, 0, len(mounts))
	volumeMounts := make([]corev1.VolumeMount, 0, len(mounts))
	for i, path := range mounts {
		name := "policy-write-" + strconv.Itoa(i)
		volumes = append(volumes, corev1.Volume{
			Name:         name,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: name, MountPath: path})
	}

	containerSecurity := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptrBool(false),
		ReadOnlyRootFilesystem:   ptrBool(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		RunAsNonRoot:             ptrBool(true),
	}
	podSecurity := &corev1.PodSecurityContext{
		RunAsNonRoot:   ptrBool(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if policy != nil && !useSCCUID {
		if policy.RunAsUser != nil {
			containerSecurity.RunAsUser = policy.RunAsUser
			podSecurity.RunAsUser = policy.RunAsUser
		}
		if policy.RunAsGroup != nil {
			containerSecurity.RunAsGroup = policy.RunAsGroup
			podSecurity.RunAsGroup = policy.RunAsGroup
		}
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agent.Name,
			Namespace: agent.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      labels,
					Annotations: podAnnotations,
				},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: ptrBool(false),
					SecurityContext:              podSecurity,
					Volumes:                      volumes,
					Containers: []corev1.Container{{
						Name:            "agent",
						Image:           workload.Image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Ports: []corev1.ContainerPort{{
							Name:          AgentPortName,
							ContainerPort: port,
							Protocol:      corev1.ProtocolTCP,
						}},
						Env:             env,
						SecurityContext: containerSecurity,
						VolumeMounts:    volumeMounts,
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromString(AgentPortName)},
							},
							PeriodSeconds:    5,
							FailureThreshold: 3,
						},
						LivenessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromString(AgentPortName)},
							},
							InitialDelaySeconds: 5,
							PeriodSeconds:       20,
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    mustQuantity("10m"),
								corev1.ResourceMemory: mustQuantity("32Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceMemory: mustQuantity("128Mi"),
							},
						},
					}},
				},
			},
		},
	}
}

func policyHosts(policy *resolvedPolicy) []string {
	if policy == nil {
		return nil
	}
	return policy.Hosts
}

// buildService renders the ClusterIP Service that fronts an agent.
func buildService(agent *v1alpha1.Agent) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agent.Name,
			Namespace: agent.Namespace,
			Labels:    managedLabels(agent),
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: selectorLabels(agent),
			Ports: []corev1.ServicePort{{
				Name:       AgentPortName,
				Port:       AgentPort,
				TargetPort: intstr.FromString(AgentPortName),
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
}

// buildNetworkPolicy renders the policy for an agent. A selected
// SandboxPolicy decides the egress ports; an agent without one keeps the
// legacy egress mode. Quarantine denies everything in both directions.
func buildNetworkPolicy(agent *v1alpha1.Agent, policy *resolvedPolicy) *networkingv1.NetworkPolicy {
	dnsPort := intstr.FromInt32(53)
	httpPort := intstr.FromString(AgentPortName)
	tcp := corev1.ProtocolTCP
	udp := corev1.ProtocolUDP

	spec := networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: selectorLabels(agent)},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
	}

	if isQuarantined(agent) {
		// No ingress and no egress, not even DNS. The workload is scaled to
		// zero as well; this keeps the Service from ever routing to a new pod
		// if something recreates one.
		spec.Ingress = []networkingv1.NetworkPolicyIngressRule{}
		spec.Egress = []networkingv1.NetworkPolicyEgressRule{}
		return &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      agent.Name,
				Namespace: agent.Namespace,
				Labels:    managedLabels(agent),
			},
			Spec: spec,
		}
	}

	ingress := []networkingv1.NetworkPolicyIngressRule{{
		// Only the API chat proxy and the Tekton smoke test may call the
		// workload. Same-namespace pods are not implicitly trusted: another
		// agent or an unrelated workload must not reach this Service.
		From: []networkingv1.NetworkPolicyPeer{
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/metadata.name": "agent-runtime"},
				},
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app.kubernetes.io/name": "agent-runtime-apiserver"},
				},
			},
			// Only the agent-build pipeline pods (generate/build/promote/
			// smoke) run in agent-builds. Tekton stamps its own pipeline
			// label, which v1 pod templates cannot add custom labels to.
			{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/metadata.name": "agent-builds"},
				},
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"tekton.dev/pipeline": "agent-build"},
				},
			},
		},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &httpPort}},
	}}

	egress := []networkingv1.NetworkPolicyEgressRule{{
		// Cluster DNS is required for Service discovery.
		Ports: []networkingv1.NetworkPolicyPort{
			{Protocol: &udp, Port: &dnsPort},
			{Protocol: &tcp, Port: &dnsPort},
		},
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"},
			},
		}},
	}}

	switch {
	case policy != nil && len(policy.EgressPorts) == 0:
		// Airlocked: DNS only.
	case policy != nil:
		// NetworkPolicy cannot match a hostname, so the L4 port is enforced
		// here and the OpenShell proxy is responsible for the host allow-list.
		ports := make([]networkingv1.NetworkPolicyPort, 0, len(policy.EgressPorts))
		for _, p := range policy.EgressPorts {
			port := intstr.FromInt32(p)
			ports = append(ports, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: &port})
		}
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{Ports: ports})
	case agent.Spec.Sandbox.Egress != "deny-all":
		// Legacy agents without a policy keep the coarse HTTPS rule.
		https := intstr.FromInt32(443)
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &https}},
		})
	}

	spec.Ingress = ingress
	spec.Egress = egress

	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agent.Name,
			Namespace: agent.Namespace,
			Labels:    managedLabels(agent),
		},
		Spec: spec,
	}
}
