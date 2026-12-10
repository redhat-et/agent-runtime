package controller

import (
	"context"
	"fmt"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"
	"github.com/rcook/agent-runtime-api/internal/policy"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// resolvedPolicy is the enforced form of a SandboxPolicy.
type resolvedPolicy = policy.Resolved

// resolvePolicy reads the policy referenced by an agent. An empty reference
// returns nil so older agents keep the egress-only behaviour.
func (r *AgentReconciler) resolvePolicy(ctx context.Context, agent *v1alpha1.Agent) (*resolvedPolicy, error) {
	if agent.Spec.Policy == "" {
		return nil, nil
	}
	var custom v1alpha1.SandboxPolicy
	key := client.ObjectKey{Name: agent.Spec.Policy}
	if err := r.Get(ctx, key, &custom); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("sandbox policy %q does not exist", agent.Spec.Policy)
		}
		return nil, fmt.Errorf("read sandbox policy %q: %w", agent.Spec.Policy, err)
	}
	resolved, err := policy.Compile(custom.Name, custom.Spec.Document, custom.Spec.Revision)
	if err != nil {
		return nil, err
	}
	return resolved, nil
}
