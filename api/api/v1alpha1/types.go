// Package v1alpha1 contains the Agent API for the agent runtime.
//
// An Agent is a declarative description of one agent instance. The controller
// reconciles it into a Deployment and a Service in the agent's namespace. The
// Agent itself never carries pod state; status is derived from the workload.
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// GroupName is the API group for agent resources.
	GroupName = "agents.openshell.io"
	// Version is the API version served by this package.
	Version = "v1alpha1"
	// AgentKind is the kind of the Agent resource.
	AgentKind = "Agent"
	// AgentListKind is the kind of a list of Agent resources.
	AgentListKind = "AgentList"
	// AgentTemplateKind is the kind of a catalog template.
	AgentTemplateKind = "AgentTemplate"
	// AgentTemplateListKind is the kind of a list of catalog templates.
	AgentTemplateListKind = "AgentTemplateList"
	// SandboxPolicyKind is the kind of a selectable sandbox policy.
	SandboxPolicyKind = "SandboxPolicy"
	// SandboxPolicyListKind is the kind of a list of sandbox policies.
	SandboxPolicyListKind = "SandboxPolicyList"

	// RestartedAtAnnotation forces a rollout when its value changes.
	RestartedAtAnnotation = GroupName + "/restarted-at"
	// CreatedByAnnotation records who created the agent when auth is enabled.
	CreatedByAnnotation = GroupName + "/created-by"
	// QuarantineReasonAnnotation carries the reason a policy violation
	// quarantined an agent. The controller projects it into status.
	QuarantineReasonAnnotation = GroupName + "/quarantine-reason"
	// QuarantineDetailAnnotation carries the offending request or tool call.
	QuarantineDetailAnnotation = GroupName + "/quarantine-detail"
	// QuarantinedAtAnnotation records when the quarantine was requested.
	QuarantinedAtAnnotation = GroupName + "/quarantined-at"
	// BuildStatusAnnotation carries the Tekton build stage: building,
	// provisioning, succeeded or failed.
	BuildStatusAnnotation = GroupName + "/build-status"
	// BuildMessageAnnotation explains a failed build.
	BuildMessageAnnotation = GroupName + "/build-message"
	// PipelineRunAnnotation records the PipelineRun that built the image.
	PipelineRunAnnotation = GroupName + "/pipeline-run"
	// BuildDigestAnnotation records the digest the pipeline pushed.
	BuildDigestAnnotation = GroupName + "/build-digest"
	// AgentLabel is set on a PipelineRun to identify the Agent it builds.
	AgentLabel = GroupName + "/agent"
	// ProjectLabel is set on a PipelineRun to identify the Agent namespace.
	ProjectLabel = GroupName + "/project"
	// BuildCleanupFinalizer keeps an Agent around until its cross-namespace
	// PipelineRun has been deleted.
	BuildCleanupFinalizer = GroupName + "/build-cleanup"

	// BuildStatusBuilding means the pipeline is producing the image.
	BuildStatusBuilding = "building"
	// BuildStatusProvisioning means the image is pushed and the workload is
	// being rolled out and smoke-tested.
	BuildStatusProvisioning = "provisioning"
	// BuildStatusSucceeded means the build and the smoke test passed.
	BuildStatusSucceeded = "succeeded"
	// BuildStatusFailed means the pipeline failed.
	BuildStatusFailed = "failed"

	// DesiredStateRunning keeps the agent workload scheduled.
	DesiredStateRunning DesiredState = "Running"
	// DesiredStateOffloaded scales the workload to zero, retaining the Agent.
	DesiredStateOffloaded DesiredState = "Offloaded"
	// DesiredStateQuarantined removes the workload's ability to run and
	// blocks all ingress and egress until an operator releases it.
	DesiredStateQuarantined DesiredState = "Quarantined"

	// PhasePending means the workload has not been created yet.
	PhasePending AgentPhase = "Pending"
	// PhaseBuilding means a Tekton pipeline is building the agent image.
	PhaseBuilding AgentPhase = "Building"
	// PhaseProvisioning means the built image is rolling out and being
	// smoke-tested before the agent is considered ready.
	PhaseProvisioning AgentPhase = "Provisioning"
	// PhaseStarting means the workload exists but is not available yet.
	PhaseStarting AgentPhase = "Starting"
	// PhaseRunning means the workload has an available replica.
	PhaseRunning AgentPhase = "Running"
	// PhaseOffloaded means the workload is scaled to zero.
	PhaseOffloaded AgentPhase = "Offloaded"
	// PhaseQuarantined means a policy violation removed the workload and
	// blocked all network access.
	PhaseQuarantined AgentPhase = "Quarantined"
	// PhaseError means the workload could not be reconciled.
	PhaseError AgentPhase = "Error"
)

// DesiredState is the requested lifecycle state of an agent.
type DesiredState string

// AgentPhase is the observed lifecycle phase of an agent.
type AgentPhase string

// ModelSpec selects the inference model for an agent.
type ModelSpec struct {
	// Provider is the API dialect, for example "openai-compatible".
	Provider string `json:"provider,omitempty"`
	// Name is the model identifier, for example "gpt-4o-mini".
	Name string `json:"name"`
}

// SandboxSpec describes how the agent workload is isolated.
type SandboxSpec struct {
	// Runtime is the sandbox implementation, for example "openshell".
	Runtime string `json:"runtime,omitempty"`
	// Isolation is "namespace" or "microvm".
	Isolation string `json:"isolation,omitempty"`
	// Egress is "deny-all", "allowlist" or "proxy".
	Egress string `json:"egress,omitempty"`
	// TTL bounds the lifetime of the workload, for example "4h".
	TTL string `json:"ttl,omitempty"`
}

// AgentBuildSpec requests a per-agent image built by a Tekton pipeline.
//
// The API fills BaseImage from the template and OutputImage from the
// configured registry. The promote task writes OutputImage back into
// AgentSpec.Image; the controller does not deploy anything while Image is
// empty and the build has not failed.
type AgentBuildSpec struct {
	// Enabled turns the build-and-provision pipeline on for this agent.
	Enabled bool `json:"enabled,omitempty"`
	// BaseImage is the template image the pipeline builds FROM.
	BaseImage string `json:"baseImage,omitempty"`
	// OutputImage is the image reference the pipeline pushes and deploys.
	OutputImage string `json:"outputImage,omitempty"`
}

// AgentSpec is the desired state of an Agent.
type AgentSpec struct {
	// Model selects the inference model.
	Model ModelSpec `json:"model"`
	// DesiredState is "Running" or "Offloaded". Defaults to Running.
	DesiredState DesiredState `json:"desiredState,omitempty"`
	// IdleOffloadAfter is the idle window before the workload is offloaded.
	IdleOffloadAfter string `json:"idleOffloadAfter,omitempty"`
	// Sandbox describes isolation and egress.
	Sandbox SandboxSpec `json:"sandbox,omitempty"`
	// Template is the name of the AgentTemplate that provides this agent's
	// image and the UI description.
	Template string `json:"template,omitempty"`
	// Policy is the name of the SandboxPolicy that governs isolation and
	// egress for this agent.
	Policy string `json:"policy,omitempty"`
	// Image overrides the image from the template. The build pipeline writes
	// the built image here; it stays empty until the build succeeds.
	Image string `json:"image,omitempty"`
	// Build optionally requests a Tekton build of a per-agent image.
	Build *AgentBuildSpec `json:"build,omitempty"`
}

// AgentStatus is the observed state of an Agent.
type AgentStatus struct {
	// ObservedGeneration is the last generation the controller reconciled.
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Phase is the lifecycle phase derived from the workload.
	Phase AgentPhase `json:"phase,omitempty"`
	// Message explains a non-running phase in human terms.
	Message string `json:"message,omitempty"`
	// WorkloadName is the Deployment that backs the agent.
	WorkloadName string `json:"workloadName,omitempty"`
	// ServiceName is the Service that fronts the agent.
	ServiceName string `json:"serviceName,omitempty"`
	// Image is the container image the workload is actually running.
	Image string `json:"image,omitempty"`
	// Template is the catalog entry the agent was created from.
	Template string `json:"template,omitempty"`
	// Policy is the policy the agent is running under.
	Policy string `json:"policy,omitempty"`
	// PolicyRevision is the revision of that policy.
	PolicyRevision int32 `json:"policyRevision,omitempty"`
	// BuildPhase mirrors the Tekton build stage.
	BuildPhase string `json:"buildPhase,omitempty"`
	// BuildMessage explains a failed build or smoke test.
	BuildMessage string `json:"buildMessage,omitempty"`
	// PipelineRun is the PipelineRun that built the image.
	PipelineRun string `json:"pipelineRun,omitempty"`
	// ImageDigest is the digest the pipeline pushed, when known.
	ImageDigest string `json:"imageDigest,omitempty"`
	// QuarantineReason explains why the agent was quarantined.
	QuarantineReason string `json:"quarantineReason,omitempty"`
	// QuarantineDetail is the offending request or tool call, when known.
	QuarantineDetail string `json:"quarantineDetail,omitempty"`
	// QuarantinedAt is when the agent was quarantined.
	QuarantinedAt *metav1.Time `json:"quarantinedAt,omitempty"`
	// AvailableReplicas mirrors the Deployment's available replicas.
	AvailableReplicas int32 `json:"availableReplicas,omitempty"`
	// LastActiveTime is the last time the agent was scheduled or resumed.
	LastActiveTime *metav1.Time `json:"lastActiveTime,omitempty"`
	// Conditions follow the standard Kubernetes condition contract.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// Agent is a single agent instance.
type Agent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSpec   `json:"spec,omitempty"`
	Status AgentStatus `json:"status,omitempty"`
}

// AgentList is a list of Agent resources.
type AgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Agent `json:"items"`
}

// AgentTemplateSpec describes one runnable entry in the agent catalog.
//
// A template is the only place an image is declared. Agents reference a
// template by name, which keeps installable payloads separate from instances.
type AgentTemplateSpec struct {
	// DisplayName is the human name shown in the console.
	DisplayName string `json:"displayName"`
	// Description is one or two sentences shown on the catalog card and in the
	// agent drawer.
	Description string `json:"description"`
	// Image is the container image the agent pod runs.
	Image string `json:"image"`
	// Port is the HTTP port the image listens on. Defaults to 8080.
	Port int32 `json:"port,omitempty"`
	// DefaultModel seeds the model selector when creating an agent.
	DefaultModel string `json:"defaultModel,omitempty"`
	// DefaultEgress seeds the egress selector: deny-all, allowlist or proxy.
	DefaultEgress string `json:"defaultEgress,omitempty"`
	// DefaultIsolation seeds the isolation selector: namespace or microvm.
	DefaultIsolation string `json:"defaultIsolation,omitempty"`
	// DefaultTTL seeds the session TTL.
	DefaultTTL string `json:"defaultTTL,omitempty"`
	// Tags are short labels for the catalog card.
	Tags []string `json:"tags,omitempty"`
	// Examples are starter prompts shown in the playground for this template.
	Examples []string `json:"examples,omitempty"`
}

// AgentTemplate is a catalog entry.
type AgentTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec AgentTemplateSpec `json:"spec"`
}

// AgentTemplateList is a list of AgentTemplate resources.
type AgentTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []AgentTemplate `json:"items"`
}

// SandboxPolicySpec is a selectable OpenShell sandbox policy.
//
// The document is an OpenShell policy file (version 1). Keeping it as the
// upstream format lets operators paste a policy produced by the OpenShell
// policy advisor without translation. The controller enforces the subset a
// Kubernetes workload can express (process identity, read-only root
// filesystem, egress ports) and reports the rest in status.
type SandboxPolicySpec struct {
	// DisplayName is the human name shown in the console.
	DisplayName string `json:"displayName"`
	// Description is one or two sentences shown on the policy card.
	Description string `json:"description"`
	// Revision is the operator-managed policy revision shown in the console.
	Revision int32 `json:"revision,omitempty"`
	// Tags are short labels for the policy card.
	Tags []string `json:"tags,omitempty"`
	// Document is the OpenShell policy YAML (version 1).
	Document string `json:"document"`
}

// SandboxPolicy is a selectable sandbox policy.
type SandboxPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec SandboxPolicySpec `json:"spec"`
}

// SandboxPolicyList is a list of SandboxPolicy resources.
type SandboxPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []SandboxPolicy `json:"items"`
}
