# Agent Runtime API

Kubernetes control plane behind the [agent-runtime console](../ui).
It defines three custom resources: `AgentTemplate`, the cluster-scoped catalog
entry that owns an image and its UI description; `SandboxPolicy`, a
cluster-scoped selectable OpenShell policy document; and `Agent`, which
references both and reconciles into a Deployment, a ClusterIP Service and a
NetworkPolicy.

This is the `api/` directory of the `agent-runtime` monorepo. Run the
commands in this document from the repository root unless a step says
otherwise.

No agents are seeded: an empty project renders an empty console, and every agent
you see was created through this API. The catalog ships one demo template
(`text-lab`) and two policies (`network-baseline`, `airlocked-lab`) so the
wizard has something runnable on a fresh cluster.

**OpenShift/ROSA deployment:** start with
[`getting_started.md`](../getting_started.md). It covers the Quay-published
API/UI images, the in-cluster demo image build, OpenShift Pipelines, the
OpenShell gateway, the auth-off bootstrap, validation, and the GitHub login
overlay. The kind loop is documented
further down in this README.

## Architecture

```
 browser ── oauth2-proxy ── nginx (console pod) ──/api/──► apiserver ──► Agent CR (<user>-agents ns)
                                                              │
                                                              └─ reads Events for the activity feed

 controller ── watches Agent (all namespaces) + cluster-scoped catalog/policies
     └── reconciles Deployment + Service + NetworkPolicy; writes Agent .status

 apiserver ── /agents/{name}/chat ──► http://<agent>.<ns>.svc:8080/v1/chat
           ── /agents/{name}/violations ──► quarantine (desiredState=Quarantined)
           ── build: creates a PipelineRun in agent-builds
```

- **Control plane namespace:** `agent-runtime` (console, apiserver, controller).
- **User namespaces:** `<github-login>-agents`, created on first authenticated
  request. `ideabot` remains the single-user development namespace.
- **Build namespace:** `agent-builds` (Tekton PipelineRun, Kaniko, smoke test).
- **Gateway namespace:** `openshell` (the OpenShell gateway installed by Helm).
- **Catalog and policies are cluster-scoped** and shared by every user.
- **One image, three binaries:** `apiserver`, `controller`, `agentdemo`.
- `agentdemo` is the demo pod workload behind the `text-lab` template. It is
  deliberately model-free: `/v1/chat` reverses the prompt and returns word and
  character counts, a SHA-256 prefix, the pod hostname and its uptime. That is
  enough to prove the prompt went to the pod and not to the browser.

## AgentTemplate resource

A template is the only place an image is declared. The console never accepts an
image from the browser; it only sends the template name.

```yaml
apiVersion: agents.openshell.io/v1alpha1
kind: AgentTemplate
metadata:
  name: text-lab
spec:
  displayName: Text lab
  description: Reverses your prompt and returns deterministic statistics.
  image: localhost/agent-demo:dev
  port: 8080
  defaultModel: gpt-4o-mini
  defaultEgress: deny-all
  defaultIsolation: namespace
  defaultTTL: 4h
  tags: [demo, text, deterministic]
  examples: ["hello open shift"]
```

The deployer owns templates (the API only has get/list/watch). Change the image
in `deploy/base/templates.yaml` and re-apply; the controller watches templates
and re-enqueues every Agent that references the changed entry.

## SandboxPolicy resource

A policy is a deployer-owned OpenShell policy document plus the console
metadata. Storing the upstream `version: 1` format means a policy produced by
the OpenShell advisor can be pasted in without translation.

```yaml
apiVersion: agents.openshell.io/v1alpha1
kind: SandboxPolicy
metadata:
  name: network-baseline
spec:
  displayName: Network baseline
  description: Read-only root filesystem with HTTPS to the inference endpoint.
  revision: 3
  tags: [egress, allowlist]
  document: |
    version: 1
    filesystem_policy:
      include_workdir: true
      read_only: [/bin, /usr, /lib, /etc]
      read_write: [/tmp]
    process:
      run_as_user: 1001
      run_as_group: 1001
    network_policies:
      openai_inference:
        name: openai_inference
        endpoints:
          - host: api.openai.com
            port: 443
```

The controller compiles the document into what a Kubernetes workload can
enforce:

| Policy field | Enforcement |
| --- | --- |
| `process.run_as_user` / `run_as_group` | pod and container `securityContext` |
| `filesystem_policy.read_write` | `emptyDir` mount at each writable path under `/tmp`, `/var/tmp`, `/workspace` or `/home/agent`; root FS stays read-only |
| `network_policies[*].endpoints[*].port` | allowed egress TCP ports in the NetworkPolicy |
| no `network_policies` | egress is DNS only (airlocked) |

The policy name and revision are passed as `AGENT_POLICY` /
`AGENT_POLICY_REVISION`, so the runtime knows the exact policy it was admitted
under. NetworkPolicy is L3/L4: it can enforce the
egress port but not the hostname. Host allow-listing is the job of the OpenShell
network proxy; the console shows the declared hosts next to each policy so the
gap is explicit.

## Multi-tenancy and GitHub login

The console is fronted by `oauth2-proxy` on kind (and the OpenShift
`oauth-proxy` sidecar on OpenShift). Both forward the GitHub login as
`X-Forwarded-User`; the API trusts that header, rejects requests without it
(`401`), and derives the caller's namespace. No request carries a namespace
from the browser.

On the first request for a login the API creates:

- the `<login>-agents` namespace with the `restricted` Pod Security Standard and
  an `agents.openshell.io/owner` annotation;
- a RoleBinding to `agent-runtime-apiserver-namespace` for the API;
- a RoleBinding to `agent-runtime-builder` for the `agent-builder` service
  account so the Tekton smoke test can patch the Agent;
- a RoleBinding to `agent-runtime-user` for the GitHub user, so real
  `oc`/`kubectl` access works once the cluster maps GitHub identities to users;
- a static ClusterRoleBinding grants `agent-runtime-catalog-reader` to
  `system:authenticated`, so the API never mints cluster-wide bindings.

`GET /api/v1/me` returns the active namespace and every namespace the user can
use. A namespace owner can invite another GitHub login with
`POST /api/v1/access`; the target receives the same per-namespace RoleBinding
and the console's project switcher lists the namespace on their next request.
Only the owner can grant or revoke access. If `GITHUB_TOKEN` (a PAT with
`read:org`) is configured, invitations are checked against `GITHUB_ORG`;
otherwise the OAuth proxy's login-time organization check is the gate.

Endpoints:

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/v1/me` | identity, active namespace, accessible namespaces |
| GET | `/api/v1/access` | owner and granted logins for the active namespace |
| POST | `/api/v1/access` | `{"username":"octocat"}` — owner only |
| DELETE | `/api/v1/access/{username}` | revoke a grant — owner only |

The browser sends `X-Agent-Namespace` to select a namespace it has been granted.
The API validates the choice against the RoleBindings before serving the
request, so a hidden namespace is also a `403`.

Set `AGENT_AUTH_DISABLED=true` for the single-user development path: the API
then serves the configured `AGENT_NAMESPACE` (default `ideabot`) without a
proxy. That is the default in `deploy/base`; `deploy/oauth` flips it to `false`
and adds the GitHub proxy.

## Image build pipeline

The wizard's **Build a per-agent image with Tekton** switch creates the Agent
with `spec.build` and starts a PipelineRun in `agent-builds`:

```
generate ─► build (Kaniko) ─► promote ─► smoke ─► finalize
```

- `generate` writes a Dockerfile that derives from the template image and adds
  `AGENT_BUILD_ID`.
- `build` pushes `AGENT_REGISTRY/agents/<agent>:build-<unix>` with Kaniko.
- `promote` patches `spec.image` on the Agent (in its own namespace).
- `smoke` waits for the rollout and calls `POST /v1/chat` in the new pod.
- `finalize` sets `agents.openshell.io/build-status=succeeded|failed`.

The controller holds the Agent in `Building` until the image is promoted, then
`Provisioning` until the pipeline reports success. A failed build leaves the
Deployment at zero replicas and the Agent in `Error`. `chat` returns `409` until
the smoke test passes. `GET /api/v1/agents/{name}/build` returns the pipeline
status and per-task results; the console drawer renders them.

Kaniko needs root to unpack layers, so `agent-builds` uses the `baseline` Pod
Security Standard while user namespaces stay `restricted`. The smoke-test pod is
admitted by the agent NetworkPolicy (the `agent-builds` namespace is an explicit
ingress peer).

## Agent resource

```yaml
apiVersion: agents.openshell.io/v1alpha1
kind: Agent
metadata:
  name: text-lab-demo
  namespace: alice-agents
spec:
  template: text-lab           # image + description come from here
  policy: network-baseline     # isolation + egress come from here
  # image: ...                 # optional override, normally empty
  model: {provider: openai-compatible, name: gpt-4o-mini}
  desiredState: Running        # Running | Offloaded | Quarantined
  idleOffloadAfter: never
  sandbox: {runtime: openshell, isolation: namespace, egress: deny-all, ttl: 4h}
status:
  phase: Running               # Pending | Building | Provisioning | Starting | Running | Offloaded | Quarantined | Error
  image: localhost/agent-demo:dev
  template: text-lab
  policy: network-baseline
  policyRevision: 3
  availableReplicas: 1
  serviceName: text-lab-demo
  conditions: [...]
```

A missing template or policy puts the agent in `Error` with a status message
instead of starting a pod. `status` is controller-owned (status subresource).
Hibernate and resume only change `spec.desiredState`; the controller scales the
Deployment to 0 or 1. Restart sets the `agents.openshell.io/restarted-at`
annotation, which is copied onto the pod template to force a rolling
replacement.

`POST /api/v1/agents/{name}/chat` treats a prompt as traffic: if the Agent is
offloaded, the API patches `spec.desiredState` back to `Running`, polls until
`status.availableReplicas > 0`, then proxies the prompt. The wait defaults to
60 seconds and returns `504` if the workload does not become ready. A prompt is
an explicit activation, so a failed or cancelled wait leaves `desiredState:
Running`; the controller can finish the rollout and the next prompt benefits.
Use hibernate to stop it explicitly. Invalid or oversized prompts are rejected
before the Agent is woken. The console proxy and OpenShift Route allow 120s,
covering the 60s wake, the 20s prompt proxy and overhead. The controller emits
the normal `Resumed` Event, so the activity feed shows the transition.

## Quarantine

`spec.desiredState: Quarantined` is the containment state. The controller:

1. scales the Deployment to zero,
2. replaces the NetworkPolicy with deny-all ingress **and** egress (no DNS),
3. sets `status.phase=Quarantined`, `status.quarantineReason`,
   `status.quarantinedAt` and a `Ready=False / PolicyViolation` condition,
4. emits a `Warning Quarantined` Event.

The Service object is retained, but no pod backs it. Releasing sets
`desiredState: Running`, clears the quarantine annotations and restores the
Deployment and the policy NetworkPolicy.

Two API endpoints share the same handler:

- `POST /api/v1/agents/{name}/quarantine` — manual containment.
- `POST /api/v1/agents/{name}/violations` — the runtime/supervisor hook.

Both accept `{"reason": "...", "detail": "..."}`. `reason` lands in
`agents.openshell.io/quarantine-reason`; `detail` records the denied request.
`chat` returns 409 while the agent is quarantined.

## REST API

Served on `:8080`, same-origin behind the console at `/api/v1`.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/v1/healthz` | liveness |
| GET | `/api/v1/me` | signed-in user, active namespace, accessible namespaces |
| GET | `/api/v1/access` | namespace owner and invited logins |
| POST | `/api/v1/access` | invite a GitHub login (owner only) |
| DELETE | `/api/v1/access/{username}` | revoke an invite (owner only) |
| GET | `/api/v1/agents` | list agents (console view) |
| POST | `/api/v1/agents` | create an agent from the wizard payload |
| GET | `/api/v1/agents/{name}` | one agent |
| GET | `/api/v1/agents/{name}/manifest` | Agent YAML |
| DELETE | `/api/v1/agents/{name}` | delete agent and cascade workloads |
| POST | `/api/v1/agents/{name}/hibernate` | scale workload to zero |
| POST | `/api/v1/agents/{name}/resume` | scale workload back to one |
| POST | `/api/v1/agents/{name}/restart` | roll the pod |
| POST | `/api/v1/agents/{name}/quarantine` | quarantine an agent (operator) |
| POST | `/api/v1/agents/{name}/violations` | report a violation (runtime hook) |
| POST | `/api/v1/agents/{name}/release` | clear quarantine and restore the workload |
| POST | `/api/v1/agents/{name}/chat` | wake an offloaded agent, then proxy a prompt |
| GET | `/api/v1/activity` | Kubernetes Events mapped to feed items |
| GET | `/api/v1/catalog` | list AgentTemplates with usage counts |
| GET | `/api/v1/catalog/{name}` | one catalog entry |
| GET | `/api/v1/policies` | list SandboxPolicies with usage counts |
| GET | `/api/v1/policies/{name}` | one policy with its compiled view |
| GET | `/api/v1/openshell/gateway` | probe the in-cluster OpenShell gateway |

Create payload:

```json
{
  "name": "text-lab-demo",
  "template": "text-lab",
  "policy": "network-baseline",
  "model": "gpt-4o-mini",
  "sandbox": "OpenShell",
  "isolation": "namespace",
  "egress": "deny-all",
  "ttl": "4h",
  "idleOffload": true,
  "build": true
}
```

`build: true` requires `AGENT_REGISTRY` and starts the Tekton pipeline. Without
it the Agent runs the template image directly.

`template` and `policy` are required. Model, isolation and TTL fall back to the
template defaults when omitted. Egress is derived from the selected policy, so
the request cannot widen it. `chat` returns the agent's JSON verbatim. A
quarantined or not-yet-ready agent returns 409; an offloaded agent is woken by
the prompt, and the request waits up to 60 seconds for a ready replica before
proxying. A second prompt or lifecycle action for the same Agent returns 409
while the prompt is in flight.

## RBAC

The catalog is cluster-scoped, so the control plane has two kinds of grants:

**Cluster-wide, read-only or namespace provisioning**

| ClusterRole | Bound to | Purpose |
| --- | --- | --- |
| `agent-runtime-catalog-reader` | apiserver, controller SAs | read templates and policies |
| `agent-runtime-controller` | controller SA | watch Agents everywhere; own Deployments, Services, NetworkPolicies, Events |
| `agent-runtime-namespace-manager` | apiserver SA | create namespaces, manage RoleBindings, bind only the four named ClusterRoles |

**Per user namespace, bound by the API at provisioning time**

| ClusterRole | Bound to | Purpose |
| --- | --- | --- |
| `agent-runtime-apiserver-namespace` | apiserver SA | Agent CRUD, `agents/status` read, Events read |
| `agent-runtime-builder` | `agent-builder` SA (`agent-builds`) | patch the Agent, read the rollout, emit Events |
| `agent-runtime-user` | namespace owner and invitees | Agent CRUD, workload read, pod logs, Events read |

`bind` is restricted with `resourceNames` to exactly those ClusterRoles, so the
API cannot grant arbitrary permissions. The console pod runs with
`automountServiceAccountToken: false` in the bootstrap; the auth overlay sets it
to true because the oauth-proxy uses the `console` service account for token
review. Agent pods run with no API token. All workload pods are `restricted`
Pod Security Standard compliant; only the Kaniko build namespace is `baseline`.

## OpenShell gateway

The gateway runs in its own namespace and is deployed separately from this
repo. Install the Agent Sandbox CRDs first, then the chart. On OpenShift the
SCC assigns the UID and fsGroup, so the chart's fixed values are disabled:

```sh
curl -sL -o /tmp/agent-sandbox.yaml \
  https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.13/sandbox.yaml
oc apply -f /tmp/agent-sandbox.yaml

oc create namespace openshell
oc adm policy add-scc-to-user privileged -z openshell-sandbox -n openshell

helm upgrade --install openshell oci://ghcr.io/nvidia/openshell/helm-chart \
  --version 0.1.9 -n openshell \
  --set server.disableTls=true \
  --set podSecurityContext.fsGroup=null \
  --set securityContext.runAsUser=null
```

`server.disableTls` is for this in-cluster POC only; the gateway is reachable
only from the cluster network. Use the chart's TLS and OIDC settings on a shared
cluster. The console's `/api/v1/openshell/gateway` endpoint performs a TCP probe
of `openshell.openshell.svc.cluster.local:8080` (no RBAC needed) and shows the
result on the OpenShell page.

The gateway does not expose a reusable named policy catalog: upstream OpenShell
stores per-sandbox policy revisions plus one global policy. `SandboxPolicy` is
therefore the carrier for the selectable policies, using the upstream document
format. The controller enforces the subset Kubernetes can express; the gateway
is deployed and reachable as the eventual L7 proxy. NetworkPolicy is L3/L4
only: endpoint `protocol` must be `tcp` or `rest`, `enforcement` must be
`enforce`, and executable (`binaries`) or HTTP-method (`access`) scoping is
informational unless the OpenShell proxy enforces it.

## Deploy to OpenShift

The ROSA/OpenShift path deploys the API and UI from `quay.io/redhat-et`
(GitHub Actions), builds agent images in the cluster-internal registry, and
uses OpenShift Pipelines plus the `oauth-proxy` sidecar. See
[`getting_started.md`](../getting_started.md) for the full procedure; the overlays
are `deploy/openshift-bootstrap` (auth off) and `deploy/openshift` (GitHub
login).

## Deploy to kind

Requires rootless podman, `kind` ≥ 0.27 and `kubectl`.

```sh
./hack/up.sh          # cluster, registry, images, Tekton, manifests
```

`up.sh` also starts the local registry, installs Tekton Pipelines, and pushes
the `agent-demo:base` image that build-enabled agents derive from.

> **Upgrading from a namespaced catalog:** `AgentTemplate` and `SandboxPolicy`
> are now cluster-scoped. A CRD's scope is immutable, so an existing cluster
> must delete and recreate both CRDs (which deletes the old namespaced
> templates and policies) before applying the new manifests:
>
> ```sh
> kubectl delete crd agenttemplates.agents.openshell.io sandboxpolicies.agents.openshell.io
> kubectl apply -f deploy/base/agenttemplates-crd.yaml -f deploy/base/policies-crd.yaml
> kubectl wait --for=condition=Established crd/agenttemplates.agents.openshell.io crd/sandboxpolicies.agents.openshell.io
> make deploy
> ```
>
> Existing `Agent` resources keep their name references and re-resolve against
> the recreated catalog; no agent data is lost.

The kind config maps:

- host `127.0.0.1:8099` → nodePort `30080` (console)
- host `127.0.0.1:8090` → nodePort `30090` (reserved for direct API access)

From another machine, tunnel the console:

```sh
ssh -N -L 8099:127.0.0.1:8099 <host>
# http://localhost:8099/
```

Tear down with `./hack/down.sh`.

### Manual loop

```sh
make build                      # linux/amd64 binaries into api/bin/linux
make images                     # api, demo and console localhost images
make kind-load                  # load all three into the kind cluster
make registry                   # local registry + base image (idempotent)
make tekton                     # Tekton Tasks/Pipeline + agent-builds RBAC
make deploy                     # CRDs first, then the rest of the manifests
kubectl -n agent-runtime rollout restart deploy/agent-runtime-apiserver deploy/agent-runtime-controller
kubectl -n agent-runtime rollout restart deploy/console
```

### GitHub login on kind

Create a GitHub OAuth app. The callback is
`http://localhost:8099/oauth2/callback` when using the SSH tunnel.

```sh
export GITHUB_CLIENT_ID=...
export GITHUB_CLIENT_SECRET=...
export GITHUB_ORG=your-org
./hack/oauth-secret.sh      # single OAuth Secret (client, cookie, org, callback)
make oauth                  # oauth2-proxy sidecar in front of nginx
```

The OAuth app needs no extra scopes beyond the proxy's `user:email read:org`.
Only active members of `GITHUB_ORG` can complete login. The API verifies
`X-Forwarded-User`; requests without it are rejected. To go back to the
single-user development console, remove the overlay and set
`AGENT_AUTH_DISABLED=true`.

## Development

```sh
cd api
go build ./...
go vet ./...
go test ./...
```

`make build` cross-compiles what the container images ship; there is no Go
toolchain inside the images. Run the commands in this document from the
repository root unless a step says otherwise.

## Known limitations

- **The gateway is not the enforcement point yet.** `SandboxPolicy` documents
  are real OpenShell v1 policy files and the controller enforces the
  Kubernetes-expressible subset. Per-host allow-listing and the sandbox
  supervisor stay with the OpenShell proxy; there is no per-agent supervisor
  wired into the Deployments.
- **Header trust is cluster-internal.** The API trusts `X-Forwarded-User` set by
  the OAuth proxy. The API NetworkPolicy allows only the console pod, so a
  workload cannot forge the header by calling the API Service directly. The
  console Route remains the only ingress; do not expose the API Service.
- **GitHub login is an overlay, not part of the bootstrap.** The kind path is
  `oauth2-proxy`; the OpenShift path uses the OpenShift `oauth-proxy` sidecar
  and requires the cluster-admin to create the GitHub identity provider and the
  `agent-runtime-oauth` Secret first (see `../getting_started.md`).
- **Coarse egress.** NetworkPolicy enforces the egress port, not the hostname.
  An `allowlist` policy allows the declared ports to any destination; `deny-all`
  permits DNS only.
- **Violation reports are trusted.** `POST /agents/{name}/violations` has no
  authentication, matching the rest of the POC API. Anything that can reach the
  API can quarantine an agent or release one. Put it behind the OAuth proxy and
  a per-agent credential before production use.
- **Idle offload has no background timer.** `idleOffloadAfter` is stored and
  shown, but offload is still explicit (`hibernate` or `desiredState`). The
  first prompt wakes an offloaded Agent; there is no inactivity watcher yet.
- **The demo agent is not an LLM.** `text-lab` transforms text deterministically
  so the round trip is reproducible without provider credentials. The Agent
  spec still carries the model fields a real runtime would use.
- **The registry differs by environment.** Kind uses the local
  `hack/kind-registry.sh` registry with `AGENT_REGISTRY_INSECURE=true`. OpenShift
  uses the cluster-internal registry
  (`image-registry.openshift-image-registry.svc:5000/agent-runtime`) with the
  builder SA's token; `deploy/openshift-common` grants the puller and builder
  role bindings. `AGENT_REGISTRY_INSECURE` is `true` there because the internal
  registry serves plain HTTP inside the cluster.
- **Builds share one namespace.** PipelineRun names include the agent namespace
  hash plus a per-attempt suffix so retries do not collide, but the pipeline and
  builder service account are shared. A production deployment would template a
  per-namespace pipeline.
