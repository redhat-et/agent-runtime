# Deploy overlays

Kustomize overlays for the agent-runtime control plane and demo workload.
The API and UI images come from `quay.io/redhat-et`; only the demo workload
image is built in-cluster.

| Overlay | Purpose |
| --- | --- |
| `base` | CRDs, namespaces, API, controller, console, policies, templates, RBAC. Authentication is enabled and the console Service is `ClusterIP`. |
| `kind` | Kind-only local setup: NodePort console, auth disabled, in-cluster registry. Requires `hack/kind-registry.sh` (run by `hack/up.sh`) before applying. |
| `oauth` | Kind-only OAuth2 proxy in front of the console for local login testing. |
| `openshift-bootstrap` | Auth-disabled single-user OpenShift console on `ideabot`, using the Quay API/UI images and the internal-registry demo build. It does not create a Route; apply `route.yaml` only on an isolated test cluster, or use a port-forward. |
| `openshift` | Production-shaped OpenShift overlay: cluster GitHub OAuth through `oauth-proxy`, edge Route, auth enabled. Requires the GitHub identity provider and `github-oauth` Secret. |
| `openshift-common` | NetworkPolicies, image policy, and image-pull bindings shared by the OpenShift overlays. |
| `tekton` | The `agent-builds` namespace and the per-agent Tekton build Pipeline/Tasks. |

## Order

1. `deploy/base` (or an overlay that includes it).
2. `deploy/openshift-common` for OpenShift auth/network policy.
3. `deploy/tekton` plus the OpenShift Pipelines operator.
4. The demo workload image in the internal registry, then `deploy/base/templates.yaml`
   is patched by the overlay to pull it.

See `getting_started.md` at the repository root for the full sequence and
validation commands.
