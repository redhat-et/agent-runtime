package v1alpha1

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// PipelineRunName is the deterministic name of the build for an Agent. Builds
// share the build namespace, so the namespace is part of the hash and the full
// agent name is hashed too: truncating a long name without it would collide
// with another agent that shares the first 30 characters.
func PipelineRunName(namespace, agent string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(namespace + "/" + agent))
	suffix := fmt.Sprintf("%08x", h.Sum32())
	if len(agent) > 30 {
		agent = agent[:30]
	}
	return fmt.Sprintf("agent-build-%s-%s", agent, suffix)
}

// PipelineRunNameForBuild adds a short, unique suffix so a retry does not
// collide with the failed run's TaskRuns and PVCs. The PipelineRun name is
// recorded on the Agent for lookup; label selectors are the fallback.
func PipelineRunNameForBuild(namespace, agent, buildID string) string {
	base := PipelineRunName(namespace, agent)
	h := fnv.New32a()
	_, _ = h.Write([]byte(buildID))
	suffix := fmt.Sprintf("%08x", h.Sum32())
	if len(base)+len(suffix)+1 > 63 {
		base = strings.TrimRight(base[:62-len(suffix)], "-")
	}
	return base + "-" + suffix
}

// PipelineRunMatches reports whether a PipelineRun's labels identify the Agent
// that is allowed to own it. The PipelineRun lives in a shared build namespace,
// so labels are the only cross-namespace ownership check.
func PipelineRunMatches(labels map[string]string, namespace, agent string) bool {
	return labels[AgentLabel] == agent && labels[ProjectLabel] == namespace
}
