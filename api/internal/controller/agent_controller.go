// Package controller reconciles Agent resources into Kubernetes workloads.
package controller

import (
	"context"
	"fmt"
	"time"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var pipelineRunGVR = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "pipelineruns"}

// AgentReconciler owns the Deployment, Service and NetworkPolicy of an Agent.
type AgentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Dynamic and BuildNamespace let a finalizer remove the cross-namespace
	// PipelineRun when an Agent is deleted directly with kubectl.
	Dynamic        dynamic.Interface
	BuildNamespace string
	// UseSCCUID leaves the pod UID/GID unset so the OpenShift SCC assigns an
	// ID from the namespace range. kind has no SCC, so the policy's explicit
	// UID/GID is applied there.
	UseSCCUID bool
	Recorder  record.EventRecorder
}

// Reconcile drives the agent workload towards the declared desired state.
func (r *AgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var agent v1alpha1.Agent
	if err := r.Get(ctx, req.NamespacedName, &agent); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !agent.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&agent, v1alpha1.BuildCleanupFinalizer) {
			if err := r.deleteBuild(ctx, &agent); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(&agent, v1alpha1.BuildCleanupFinalizer)
			if err := r.Update(ctx, &agent); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	workload, err := r.resolveWorkload(ctx, &agent)
	if err != nil {
		if statusErr := r.setErrorStatus(ctx, &agent, err); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		// A template create/update re-enqueues this agent through the watch,
		// so there is no need to hot-loop on a permanent configuration error.
		return ctrl.Result{}, nil
	}

	policy, err := r.resolvePolicy(ctx, &agent)
	if err != nil {
		if statusErr := r.setErrorStatus(ctx, &agent, err); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	// A failed pipeline never sets spec.image, so it would otherwise sit in
	// Building forever. Record the terminal failure before checking pending.
	if buildFailed(&agent) {
		message := agent.Annotations[v1alpha1.BuildMessageAnnotation]
		if message == "" {
			message = "Image build failed; check the PipelineRun in agent-builds."
		}
		if err := r.updateBuildStatus(ctx, &agent, v1alpha1.PhaseError, message); err != nil {
			return ctrl.Result{}, err
		}
		// A retry may have an older, healthy Deployment still serving. A
		// failed build means the requested image is unavailable, so stop it.
		if err := r.stopWorkload(ctx, &agent); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// While the build pipeline is producing the image there is nothing to
	// deploy. The pipeline patches Agent.spec.image when it is ready, which
	// enqueues this agent again through the normal watch.
	if buildPending(&agent) {
		if err := r.updateBuildStatus(ctx, &agent, v1alpha1.PhaseBuilding, "Building the agent image with Tekton."); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	if err := r.reconcileNetworkPolicy(ctx, &agent, policy); err != nil {
		return ctrl.Result{}, r.reconcileError(&agent, "networkpolicy", err)
	}
	if err := r.reconcileDeployment(ctx, &agent, workload, policy); err != nil {
		return ctrl.Result{}, r.reconcileError(&agent, "deployment", err)
	}
	if err := r.reconcileService(ctx, &agent); err != nil {
		return ctrl.Result{}, r.reconcileError(&agent, "service", err)
	}

	// Read the workload back so status reflects what actually runs.
	var current appsv1.Deployment
	if err := r.Get(ctx, client.ObjectKey{Namespace: agent.Namespace, Name: agent.Name}, &current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if err := r.updateStatus(ctx, &agent, &current, workload, policy); err != nil {
		return ctrl.Result{}, err
	}

	logger.V(1).Info("reconciled agent", "agent", agent.Name, "phase", agent.Status.Phase, "available", current.Status.AvailableReplicas)
	return ctrl.Result{}, nil
}

// resolveWorkload maps an Agent to the image and description it should run.
// The catalog template is the normal source; spec.image is an explicit override.
func (r *AgentReconciler) resolveWorkload(ctx context.Context, agent *v1alpha1.Agent) (*resolvedWorkload, error) {
	out := &resolvedWorkload{Image: agent.Spec.Image, Port: AgentPort, Template: agent.Spec.Template}
	if agent.Spec.Template != "" {
		var tpl v1alpha1.AgentTemplate
		key := client.ObjectKey{Name: agent.Spec.Template}
		if err := r.Get(ctx, key, &tpl); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("catalog entry %q does not exist", agent.Spec.Template)
			}
			return nil, fmt.Errorf("read catalog entry %q: %w", agent.Spec.Template, err)
		}
		out.Template = tpl.Name
		out.DisplayName = tpl.Spec.DisplayName
		out.Description = tpl.Spec.Description
		if tpl.Spec.Port != 0 {
			out.Port = tpl.Spec.Port
		}
		if out.Image == "" {
			out.Image = tpl.Spec.Image
		}
	}
	if out.Image == "" {
		return nil, fmt.Errorf("agent has no image: set spec.template or spec.image")
	}
	return out, nil
}

// setErrorStatus records a configuration failure without touching workloads.
func (r *AgentReconciler) setErrorStatus(ctx context.Context, agent *v1alpha1.Agent, cause error) error {
	message := cause.Error()
	if agent.Status.Phase == v1alpha1.PhaseError && agent.Status.Message == message {
		return nil
	}
	agent.Status.Phase = v1alpha1.PhaseError
	agent.Status.Message = message
	agent.Status.ObservedGeneration = agent.Generation
	meta.SetStatusCondition(&agent.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             "ConfigurationError",
		Message:            message,
		ObservedGeneration: agent.Generation,
	})
	r.Recorder.Eventf(agent, corev1.EventTypeWarning, "ConfigurationError", "%s", message)
	return r.Status().Update(ctx, agent)
}

// deleteBuild removes the PipelineRuns for an Agent that is being deleted.
// A failed retry can leave more than one run, so the label selector is the
// authoritative list; the annotation is only a hint and is user-writable.
func (r *AgentReconciler) deleteBuild(ctx context.Context, agent *v1alpha1.Agent) error {
	if r.Dynamic == nil || r.BuildNamespace == "" {
		return nil
	}
	selector := fmt.Sprintf("%s=%s,%s=%s", v1alpha1.AgentLabel, agent.Name, v1alpha1.ProjectLabel, agent.Namespace)
	runs, err := r.Dynamic.Resource(pipelineRunGVR).Namespace(r.BuildNamespace).
		List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return err
	}
	for i := range runs.Items {
		run := &runs.Items[i]
		if !v1alpha1.PipelineRunMatches(run.GetLabels(), agent.Namespace, agent.Name) {
			continue
		}
		if err := r.Dynamic.Resource(pipelineRunGVR).Namespace(r.BuildNamespace).
			Delete(ctx, run.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// buildStatus is the pipeline stage recorded on the Agent.
func buildStatus(agent *v1alpha1.Agent) string {
	if agent.Spec.Build == nil || !agent.Spec.Build.Enabled {
		return ""
	}
	return agent.Annotations[v1alpha1.BuildStatusAnnotation]
}

// buildPending is true until the pipeline has promoted an image.
func buildPending(agent *v1alpha1.Agent) bool {
	return agent.Spec.Build != nil && agent.Spec.Build.Enabled && agent.Spec.Image == ""
}

// buildFailed is true when the pipeline or its smoke test failed.
func buildFailed(agent *v1alpha1.Agent) bool {
	return buildStatus(agent) == v1alpha1.BuildStatusFailed
}

// stopWorkload scales an existing Deployment to zero without requiring a
// resolved template image. Used when a build fails after a previous revision
// was already running.
func (r *AgentReconciler) stopWorkload(ctx context.Context, agent *v1alpha1.Agent) error {
	var dep appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name}, &dep)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if dep.Spec.Replicas != nil && *dep.Spec.Replicas == 0 {
		return nil
	}
	zero := int32(0)
	dep.Spec.Replicas = &zero
	return r.Update(ctx, &dep)
}

// updateBuildStatus persists the build phase before a workload exists.
func (r *AgentReconciler) updateBuildStatus(ctx context.Context, agent *v1alpha1.Agent, phase v1alpha1.AgentPhase, message string) error {
	status := agent.Status.DeepCopy()
	status.ObservedGeneration = agent.Generation
	status.Phase = phase
	status.Message = message
	status.BuildPhase = buildStatus(agent)
	status.BuildMessage = agent.Annotations[v1alpha1.BuildMessageAnnotation]
	status.PipelineRun = agent.Annotations[v1alpha1.PipelineRunAnnotation]
	status.ImageDigest = agent.Annotations[v1alpha1.BuildDigestAnnotation]
	status.Image = agent.Spec.Image
	status.Template = agent.Spec.Template
	status.Policy = agent.Spec.Policy
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             string(phase),
		Message:            message,
		ObservedGeneration: agent.Generation,
	})
	if apiequality.Semantic.DeepEqual(status, &agent.Status) {
		return nil
	}
	previous := agent.Status.Phase
	agent.Status = *status
	if err := r.Status().Update(ctx, agent); err != nil {
		return err
	}
	if phase == v1alpha1.PhaseBuilding && previous != v1alpha1.PhaseBuilding {
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Building", "Tekton is building the agent image")
	}
	return nil
}

func (r *AgentReconciler) reconcileDeployment(ctx context.Context, agent *v1alpha1.Agent, workload *resolvedWorkload, policy *resolvedPolicy) error {
	desired := buildDeployment(agent, workload, policy, r.UseSCCUID)
	current := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, current, func() error {
		if current.UID != "" && !metav1.IsControlledBy(current, agent) {
			return fmt.Errorf("refusing to adopt %s %s/%s", current.GetObjectKind().GroupVersionKind().Kind, current.GetNamespace(), current.GetName())
		}
		current.Labels = desired.Labels
		current.Spec.Replicas = desired.Spec.Replicas
		current.Spec.Strategy = desired.Spec.Strategy
		current.Spec.Selector = desired.Spec.Selector
		current.Spec.Template = desired.Spec.Template
		return controllerutil.SetControllerReference(agent, current, r.Scheme)
	})
	if err != nil {
		return err
	}
	if result == controllerutil.OperationResultCreated {
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Created", "Created workload %s", desired.Name)
	}
	return nil
}

func (r *AgentReconciler) reconcileService(ctx context.Context, agent *v1alpha1.Agent) error {
	desired := buildService(agent)
	current := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, current, func() error {
		if current.UID != "" && !metav1.IsControlledBy(current, agent) {
			return fmt.Errorf("refusing to adopt %s %s/%s", current.GetObjectKind().GroupVersionKind().Kind, current.GetNamespace(), current.GetName())
		}
		current.Labels = desired.Labels
		current.Spec.Type = desired.Spec.Type
		current.Spec.Selector = desired.Spec.Selector
		current.Spec.Ports = desired.Spec.Ports
		return controllerutil.SetControllerReference(agent, current, r.Scheme)
	})
	return err
}

func (r *AgentReconciler) reconcileNetworkPolicy(ctx context.Context, agent *v1alpha1.Agent, policy *resolvedPolicy) error {
	desired := buildNetworkPolicy(agent, policy)
	current := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: desired.Name, Namespace: desired.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, current, func() error {
		if current.UID != "" && !metav1.IsControlledBy(current, agent) {
			return fmt.Errorf("refusing to adopt %s %s/%s", current.GetObjectKind().GroupVersionKind().Kind, current.GetNamespace(), current.GetName())
		}
		current.Labels = desired.Labels
		current.Spec = desired.Spec
		return controllerutil.SetControllerReference(agent, current, r.Scheme)
	})
	return err
}

func (r *AgentReconciler) updateStatus(ctx context.Context, agent *v1alpha1.Agent, deployment *appsv1.Deployment, workload *resolvedWorkload, policy *resolvedPolicy) error {
	previous := agent.Status.Phase

	status := agent.Status.DeepCopy()
	status.ObservedGeneration = agent.Generation
	status.WorkloadName = deployment.Name
	status.ServiceName = agent.Name
	status.AvailableReplicas = deployment.Status.AvailableReplicas
	status.Image = workload.Image
	status.Template = workload.Template
	if policy != nil {
		status.Policy = policy.Name
		status.PolicyRevision = policy.Revision
	} else {
		status.Policy = agent.Spec.Policy
		status.PolicyRevision = 0
	}
	// Build metadata is written by the Tekton pipeline as annotations; the
	// controller only projects it into status.
	status.BuildPhase = buildStatus(agent)
	status.BuildMessage = agent.Annotations[v1alpha1.BuildMessageAnnotation]
	status.PipelineRun = agent.Annotations[v1alpha1.PipelineRunAnnotation]
	status.ImageDigest = agent.Annotations[v1alpha1.BuildDigestAnnotation]

	// Quarantine metadata is operator supplied and survives in annotations;
	// status is only a projection of it.
	status.QuarantineReason = agent.Annotations[v1alpha1.QuarantineReasonAnnotation]
	status.QuarantineDetail = agent.Annotations[v1alpha1.QuarantineDetailAnnotation]
	if raw := agent.Annotations[v1alpha1.QuarantinedAtAnnotation]; raw != "" {
		if ts, err := time.Parse(time.RFC3339, raw); err == nil {
			t := metav1.NewTime(ts)
			status.QuarantinedAt = &t
		}
	}

	switch {
	case isQuarantined(agent):
		status.Phase = v1alpha1.PhaseQuarantined
		status.Message = status.QuarantineReason
		if status.Message == "" {
			status.Message = "Quarantined by an operator; ingress and egress are blocked."
		}
		if status.QuarantinedAt == nil {
			now := metav1.Now()
			status.QuarantinedAt = &now
		}
	case agent.Spec.DesiredState == v1alpha1.DesiredStateOffloaded:
		status.Phase = v1alpha1.PhaseOffloaded
		status.Message = "Workload scaled to zero; the Agent and its Service definition are retained."
		status.QuarantinedAt = nil
	case deployment.Status.AvailableReplicas > 0:
		status.Phase = v1alpha1.PhaseRunning
		status.Message = ""
		status.QuarantinedAt = nil
		if previous != v1alpha1.PhaseRunning {
			now := metav1.Now()
			status.LastActiveTime = &now
		}
	case deployment.Status.Replicas > 0:
		status.Phase = v1alpha1.PhaseStarting
		status.Message = "Waiting for the agent pod to become ready."
		status.QuarantinedAt = nil
	default:
		status.Phase = v1alpha1.PhasePending
		status.Message = "Waiting for the workload to be scheduled."
		status.QuarantinedAt = nil
	}

	// A build-enabled agent is not ready until the pipeline smoke test passes.
	// Quarantine and offload still take precedence over build phases.
	if agent.Spec.Build != nil && agent.Spec.Build.Enabled &&
		status.Phase != v1alpha1.PhaseQuarantined && status.Phase != v1alpha1.PhaseOffloaded {
		switch buildStatus(agent) {
		case v1alpha1.BuildStatusFailed:
			status.Phase = v1alpha1.PhaseError
			status.Message = status.BuildMessage
			if status.Message == "" {
				status.Message = "The image build or smoke test failed."
			}
		case v1alpha1.BuildStatusSucceeded:
			// The normal workload phase stands.
		default:
			status.Phase = v1alpha1.PhaseProvisioning
			if deployment.Status.AvailableReplicas > 0 {
				status.Message = "Built image is running; waiting for the pipeline smoke test."
			} else {
				status.Message = "Rolling out the built image."
			}
		}
	}
	if status.Phase != v1alpha1.PhaseQuarantined {
		status.QuarantineReason = ""
		status.QuarantineDetail = ""
	}

	ready := metav1.ConditionFalse
	if status.Phase == v1alpha1.PhaseRunning {
		ready = metav1.ConditionTrue
	}
	reason := string(status.Phase)
	if status.Phase == v1alpha1.PhaseQuarantined {
		reason = "PolicyViolation"
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             ready,
		Reason:             reason,
		Message:            status.Message,
		ObservedGeneration: agent.Generation,
	})

	if apiequality.Semantic.DeepEqual(status, &agent.Status) {
		return nil
	}

	switch {
	case status.Phase == v1alpha1.PhaseQuarantined && previous != v1alpha1.PhaseQuarantined:
		r.Recorder.Eventf(agent, corev1.EventTypeWarning, "Quarantined", "%s", status.Message)
	case status.Phase == v1alpha1.PhaseError && buildFailed(agent) && previous != v1alpha1.PhaseError:
		r.Recorder.Eventf(agent, corev1.EventTypeWarning, "BuildFailed", "%s", status.Message)
	case status.Phase == v1alpha1.PhaseRunning && previous == v1alpha1.PhaseProvisioning:
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Provisioned", "Built image passed the pipeline smoke test")
	case status.Phase == v1alpha1.PhaseRunning && previous == v1alpha1.PhaseQuarantined:
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Released", "Policy violation cleared; agent workload restored")
	case status.Phase == v1alpha1.PhaseRunning && previous == v1alpha1.PhaseOffloaded:
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Resumed", "Resumed agent workload")
	case status.Phase == v1alpha1.PhaseOffloaded && previous != v1alpha1.PhaseOffloaded:
		r.Recorder.Eventf(agent, corev1.EventTypeNormal, "Hibernated", "Scaled agent workload to zero")
	}

	agent.Status = *status
	return r.Status().Update(ctx, agent)
}

// reconcileError records only persistent failures. Conflicts are normal
// read-modify-write races with the Deployment controller and are retried
// silently instead of filling the activity feed.
func (r *AgentReconciler) reconcileError(agent *v1alpha1.Agent, resource string, err error) error {
	if apierrors.IsConflict(err) {
		return err
	}
	r.Recorder.Eventf(agent, corev1.EventTypeWarning, "ReconcileFailed", "%s: %v", resource, err)
	return err
}

// mapTemplateToAgents enqueues every agent that uses a changed catalog entry.
func (r *AgentReconciler) mapTemplateToAgents(ctx context.Context, obj client.Object) []reconcile.Request {
	var agents v1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(agents.Items))
	for i := range agents.Items {
		if agents.Items[i].Spec.Template == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
		}
	}
	return requests
}

// mapPolicyToAgents enqueues every agent that uses a changed sandbox policy.
func (r *AgentReconciler) mapPolicyToAgents(ctx context.Context, obj client.Object) []reconcile.Request {
	var agents v1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(agents.Items))
	for i := range agents.Items {
		if agents.Items[i].Spec.Policy == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
		}
	}
	return requests
}

// SetupWithManager registers the reconciler and the objects it owns.
func (r *AgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Agent{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Watches(&v1alpha1.AgentTemplate{}, handler.EnqueueRequestsFromMapFunc(r.mapTemplateToAgents)).
		Watches(&v1alpha1.SandboxPolicy{}, handler.EnqueueRequestsFromMapFunc(r.mapPolicyToAgents)).
		Complete(r)
}
