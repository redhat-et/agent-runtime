# Getting started on OpenShift

This is the end-to-end setup for the agent-runtime console and API on the
provided ROSA/OpenShift cluster. It covers the Quay API/UI images and the
demo image, OpenShift Pipelines, the OpenShell gateway, the bootstrap (auth-off)
deployment, and the GitHub-authenticated overlay applied afterwards.

All commands assume `cluster-admin` and the context of the target cluster:

```sh
oc login https://api.egik2-qa2mw-qyx.g5ko.p3.openshiftapps.com:443 \
  --username cluster-admin
```

Unless a step changes directory, run the commands from the repository root
(`~/git/agent-runtime`).

The deployment creates only these projects:

| Namespace | Purpose |
| --- | --- |
| `agent-runtime` | console, apiserver, controller, catalog images |
| `ideabot` | single-user/default project for agents (auth-off mode) |
| `agent-builds` | Tekton PipelineRuns, Kaniko, build smoke tests |
| `openshell` | OpenShell gateway (Helm) |
| `agent-sandbox-system` | Kubernetes Agent Sandbox CRDs/controller (OpenShell prerequisite) |

Do not apply the overlays into an existing project; the manifests assume these
names.

## 1. Prerequisites

- OpenShift 4.20+ with the internal image registry enabled
  (`oc get imagestreams -n openshift` works).
- `oc`, `helm` (3.14+), `go` (1.24+), and `podman` or Docker on the build host.
- Cluster-admin. The GitHub identity provider and the `openshift-config`
  Secret require it.
- An OpenShift Pipelines subscription is installed in step 3.

## 2. Images: Quay for the control plane, in-cluster for the demo

The API and console images are **not** built on the cluster. GitHub Actions
publishes them to Quay, and the OpenShift overlays reference:

```
quay.io/redhat-et/agent-runtime-api:latest
quay.io/redhat-et/agent-runtime-ui:latest
```

Merge to `main` (or run the workflow manually) before deploying. The
repository needs `QUAY_USERNAME` and `QUAY_PASSWORD` secrets for a Quay robot
account with write access to both repositories. Pull requests build but do not
push.

The demo workload image is the only image built in-cluster, because the CI
workflows currently publish only the API and console.

Run the commands below from the repository root (`~/git/agent-runtime`).

```sh
cd ~/git/agent-runtime
make build          # writes api/bin/linux/{apiserver,controller,agentdemo}

oc new-project agent-runtime 2>/dev/null || oc project agent-runtime

# Demo agent workload behind the text-lab template. A binary build cannot take
# --dockerfile, so the Dockerfile must be in the uploaded context.
rm -rf /tmp/arsrc-demo
mkdir -p /tmp/arsrc-demo/bin/linux
cp api/Containerfile.demo /tmp/arsrc-demo/Dockerfile
cp api/bin/linux/agentdemo /tmp/arsrc-demo/bin/linux/

oc -n agent-runtime new-build --name agent-demo --binary \
  --strategy=docker 2>/dev/null || true
oc -n agent-runtime start-build agent-demo \
  --from-dir=/tmp/arsrc-demo --follow
```

The only resulting internal image is:

```
image-registry.openshift-image-registry.svc:5000/agent-runtime/agent-demo:latest
```

`deploy/openshift-bootstrap` and `deploy/openshift` rewrite the base API/UI
references to the Quay names, and the `text-lab` template to the internal demo
image. The demo ImageStream is private; the shared overlay grants
`system:image-puller` to the `ideabot` service accounts, and the API creates the
same binding for each per-user namespace it provisions.

If the Quay repositories are private, create a pull secret in `agent-runtime`
and add it to the API and console pod specs (or make the repositories public).
The CI credentials are not automatically available to the cluster.

### Rebuilding after a change

- **API/controller:** push to `main` (or run `api-image` manually), wait for
  the workflow, then `oc -n agent-runtime rollout restart
  deploy/agent-runtime-apiserver deploy/agent-runtime-controller`. The
  overlays use `imagePullPolicy: Always`.
- **UI:** bump the `?v=` cache-buster on `styles.css`, `icons.js`, and `app.js`
  in `ui/index.html`, push, wait for `ui-image`, then
  `oc -n agent-runtime rollout restart deploy/console`.
- **Demo agent binary:** refresh `agentdemo` in `/tmp/arsrc-demo/bin/linux/` and
  rerun `oc start-build agent-demo --from-dir=/tmp/arsrc-demo`. A template
  change (including the image) is watched by the controller, which re-enqueues
  Agents that reference it.

## 3. OpenShift Pipelines (Tekton)

Builds are OpenShift Pipelines `Task`/`Pipeline` resources, not upstream Tekton.

```sh
oc apply -f deploy/openshift/pipelines-subscription.yaml
oc -n openshift-operators wait --for=condition=CatalogSourcesUnhealthy=false \
  subscription/openshift-pipelines-operator-rh --timeout=600s
oc get csv -n openshift-operators | grep -i pipelines

oc apply -k deploy/tekton
oc -n agent-builds get pipeline,task,sa
```

`deploy/tekton` creates the `agent-builds` namespace with the `baseline` Pod
Security Standard because Kaniko unpacks layers as root. Agents themselves run
in `restricted` projects.

The build flow is:

```
generate -> build (Kaniko) -> promote -> smoke -> finalize
```

- `generate` writes a two-line Dockerfile (`FROM` the template image plus a label).
- `build` pushes to the internal registry using the `agent-builder` SA token.
- `promote` patches `Agent.spec.image` with the digest-pinned image.
- `smoke` waits for the agent Service and sends one chat request.
- `finalize` records `build-status`, the digest, and the PipelineRun name, and
  removes the build-cleanup finalizer.

The API creates a uniquely named PipelineRun per attempt
(`agent-build-<agent>-<hash>-<build-hash>`), records it on the Agent, and the
controller deletes every labelled run when the Agent is deleted. Reusing a
failed run's name would collide with its TaskRuns and PVCs, so retries always
get a fresh name.

Kaniko authenticates to the internal registry from a workspace config written
by the `registry-auth` step. The username is deliberately `serviceaccount`: the
registry validates the SA token, and a `system:serviceaccount:...` username
contains the colon that Docker basic auth uses as its separator.

## 4. OpenShell gateway

The console probes `openshell.openshell.svc.cluster.local:8080` and shows the
gateway card as reachable only when that TCP connection succeeds. Install the
gateway in its own project; OpenShift needs the privileged SCC for sandbox
pods, and SCC-assigned UID/GID, so the chart's fixed UID/fsGroup are disabled.

```sh
# Agent Sandbox CRDs and controller (OpenShell prerequisite)
curl -sL -o /tmp/agent-sandbox.yaml \
  https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.13/sandbox.yaml
oc apply -f /tmp/agent-sandbox.yaml
oc -n agent-sandbox-system rollout status deploy/agent-sandbox-controller --timeout=180s

oc create namespace openshell
oc adm policy add-scc-to-user privileged -z openshell-sandbox -n openshell

helm upgrade --install openshell oci://ghcr.io/nvidia/openshell/helm-chart \
  --version 0.1.9 -n openshell \
  --set server.disableTls=true \
  --set podSecurityContext.fsGroup=null \
  --set securityContext.runAsUser=null \
  --wait --timeout 10m

oc -n openshell get statefulset,pod,svc
```

The API reports the gateway version from `OPENSHELL_VERSION` (the base manifest
defaults to `v0.1.9`); override it if you deploy a different chart version.

## 5. Bootstrap deployment (auth off)

This is the first usable console. It uses the `ideabot` project and the
bootstrap overlay explicitly sets `AGENT_AUTH_DISABLED=true` (the base defaults
to auth enabled). Do not expose it beyond the cluster while it is auth-off; the
API trusts `X-Forwarded-User`.

```sh
oc apply -k deploy/openshift-bootstrap
oc -n agent-runtime rollout status deploy/agent-runtime-apiserver --timeout=180s
oc -n agent-runtime rollout status deploy/agent-runtime-controller --timeout=180s
oc -n agent-runtime rollout status deploy/console --timeout=180s
```

The bootstrap overlay does not create a Route: auth-off access must not be
accidentally exposed. On an isolated test cluster only, create it explicitly:

```sh
oc apply -f deploy/openshift-bootstrap/route.yaml
```

Without the Route, use a local port-forward to the console Service:

```sh
oc -n agent-runtime port-forward svc/console 8099:8080
# then open http://localhost:8099/
```

The bootstrap overlay also applies `deploy/openshift-common`:

- `agent-runtime-api` NetworkPolicy: only the console pod may reach the API on
  port 8080 (kubelet probes are unaffected on this cluster).
- `agent-runtime-image-guard` ValidatingAdmissionPolicy: tenants cannot create
  or change `Agent.spec.image`; only the builder SA, or `system:masters`, can.
  The API never writes `spec.image`; the build pipeline promotes the image. This
  is the guard that stops a console user from bypassing the catalog.
- `agent-runtime-image-puller-ideabot` and `agent-runtime-image-builder` role
  bindings for the internal registry.

Open the console:

```
https://console-agent-runtime.apps.rosa.egik2-qa2mw-qyx.g5ko.p3.openshiftapps.com
```

The agent list is empty by design. Catalog cards and policies come from the
cluster-scoped `AgentTemplate` and `SandboxPolicy` resources; creating an agent
from the wizard is what puts a Deployment, Service, and NetworkPolicy into
`ideabot`.

### Smoke-test the deployment

Run these against the console Route while auth is still off:

```sh
HOST=$(oc get route console -n agent-runtime -o jsonpath='{.spec.host}')

curl -sk "https://$HOST/api/v1/healthz"
curl -sk "https://$HOST/api/v1/agents"
curl -sk "https://$HOST/api/v1/catalog"
curl -sk "https://$HOST/api/v1/openshell/gateway"

# Create an agent from the catalog, chat with it, quarantine and release it.
curl -sk -X POST -H 'Content-Type: application/json' \
  -d '{"name":"smoke-agent","template":"text-lab","policy":"airlocked-lab",
       "model":"gpt-4o-mini","isolation":"namespace","ttl":"1h",
       "idleOffload":false,"build":false}' \
  "https://$HOST/api/v1/agents"

curl -sk -X POST -H 'Content-Type: application/json' \
  -d '{"prompt":"hello from the console"}' \
  "https://$HOST/api/v1/agents/smoke-agent/chat"

curl -sk -X POST -H 'Content-Type: application/json' \
  -d '{"reason":"validation","detail":"manual smoke test"}' \
  "https://$HOST/api/v1/agents/smoke-agent/quarantine"
oc -n ideabot get deploy smoke-agent -o jsonpath='{.spec.replicas}'
# 0, and a deny-all ingress/egress NetworkPolicy exists

curl -sk -X POST "https://$HOST/api/v1/agents/smoke-agent/release"
```

### Smoke-test the build pipeline

Set `build: true` and a template that has an image. The build should finish with
`build-status=succeeded`, a `sha256:` digest, and a running Deployment that uses
the promoted imagestream tag:

```sh
curl -sk -X POST -H 'Content-Type: application/json' \
  -d '{"name":"build-check","template":"text-lab","policy":"airlocked-lab",
       "model":"gpt-4o-mini","isolation":"namespace","ttl":"1h",
       "idleOffload":false,"build":true}' \
  "https://$HOST/api/v1/agents"

oc -n agent-builds get pipelinerun,taskrun
oc -n ideabot get agent build-check -o yaml | grep -E 'build-status|build-digest|image:'
```

Deleting `build-check` must delete its PipelineRun/TaskRuns too (the controller
finalizer lists runs by the `agents.openshell.io/agent` and
`agents.openshell.io/project` labels).

### Verify the image guard

The guard only affects non-admin users. A quick impersonation check:

```sh
oc create sa guard-test -n ideabot
oc create rolebinding guard-test-user -n ideabot \
  --clusterrole=agent-runtime-user --serviceaccount=ideabot:guard-test

cat >/tmp/guard-agent.yaml <<'EOF'
apiVersion: agents.openshell.io/v1alpha1
kind: Agent
metadata:
  name: guard-test
  namespace: ideabot
spec:
  template: text-lab
  policy: airlocked-lab
  image: docker.io/library/busybox:1.36
  model:
    provider: openai-compatible
    name: gpt-4o-mini
EOF

# Expected: ValidatingAdmissionPolicy 'agent-runtime-image-guard' denied request
oc apply --as=system:serviceaccount:ideabot:guard-test -f /tmp/guard-agent.yaml

oc delete rolebinding -n ideabot guard-test-user --ignore-not-found
oc delete sa -n ideabot guard-test --ignore-not-found
```

Also confirm the API NetworkPolicy blocks a pod outside the console:

```sh
oc run netpol-test -n ideabot --rm -i --restart=Never \
  --image=curlimages/curl:8.10.1 --command -- \
  curl -s -m 6 http://agent-runtime-api.agent-runtime.svc.cluster.local:8080/api/v1/healthz
# Expected: timeout / non-zero exit; only the console pod is allowed
```

## 6. GitHub login (applied after the bootstrap is verified)

Authentication has two independent pieces:

1. The cluster OpenShift OAuth server delegates login to GitHub and restricts it
   to an organization.
2. The console runs the OpenShift oauth-proxy sidecar, which forwards
   `X-Forwarded-User` to nginx. The API uses that header to pick the user's
   namespace and RBAC.

### 6.1 GitHub OAuth application

Create a GitHub OAuth app (organization-owned) with:

```
Homepage URL:  https://console-agent-runtime.apps.rosa.egik2-qa2mw-qyx.g5ko.p3.openshiftapps.com
Callback URL:  https://oauth-openshift.apps.rosa.egik2-qa2mw-qyx.g5ko.p3.openshiftapps.com/oauth2callback/github
```

Use the client ID/secret in the cluster identity provider:

```sh
oc -n openshift-config create secret generic github-oauth \
  --from-literal=clientSecret=<client-secret>

cp deploy/openshift/oauth-github.yaml.example /tmp/oauth-github.yaml
# edit clientID and organizations
oc apply -f /tmp/oauth-github.yaml
oc get oauth cluster -o yaml      # verify the GitHub provider
```

`organizations` is the organization allow-list. The API also enforces the same
organization when `GITHUB_ORG` is set, and validates invited users with a
`github-token` that has `read:org`. The token is required for access grants.

### 6.2 Console secret

The auth overlay expects one Secret in `agent-runtime`. It contains the
organization name, the proxy cookie secret, and the API's `read:org` token; the
GitHub client secret stays in `openshift-config` and never enters this namespace:

```sh
oc -n agent-runtime create secret generic agent-runtime-oauth \
  --from-literal=org=<github-organization> \
  --from-literal=cookie-secret="$(openssl rand -hex 32)" \
  --from-literal=github-token=<pat-with-read:org>
```

Do not apply `deploy/openshift/secret.example.yaml` as-is; it is a reference.

### 6.3 Apply the auth overlay

```sh
oc apply -k deploy/openshift
oc -n agent-runtime rollout status deploy/console --timeout=300s
oc -n agent-runtime rollout status deploy/agent-runtime-apiserver --timeout=300s
```

The overlay:

- replaces the console Service port with `4180`;
- adds the `oauth-proxy` sidecar and the `console` service account; the Route
  terminates TLS at the router (edge) and forwards HTTP to the proxy;
- sets `AGENT_AUTH_DISABLED=false`, `OAUTH_SIGN_OUT_PATH=/oauth/sign_out`, and
  `GITHUB_ORG` from `agent-runtime-oauth`;
- keeps the internal-registry and SCC settings from the bootstrap.

Visit the console and sign in with GitHub. On first login the API creates
`<lowercased-github-login>-agents`, binds the namespaced Roles, and records the
owner annotation. Catalog read access comes from a static
`system:authenticated` binding. Exact GitHub casing is kept
for Kubernetes user subjects; only namespace and binding names are lowercased.

## 7. Per-user access model

- A user owns the namespace created for their login. Only the owner sees the
  access panel and can invite another GitHub login.
- Invitations are plain Kubernetes `User` subjects, so `oc` and the console use
  the same RBAC.
- The API sends `X-Agent-Namespace` on every request and verifies the active
  namespace is one the user can access; it never hard-codes a namespace.
- The owner can revoke an invitation with `DELETE /api/v1/access/{username}`,
  which removes the bindings and leaves the workloads untouched.
- Namespaces provisioned by the API get the internal-registry image-puller
  binding, so built images remain pullable without exposing the ImageStream.

## 8. Validation and troubleshooting

Useful checks:

```sh
oc -n agent-runtime get pods,deploy,route,networkpolicy
oc -n agent-runtime logs deploy/agent-runtime-apiserver --tail=50
oc -n agent-runtime logs deploy/agent-runtime-controller --tail=50
oc -n ideabot get agents,deploy,svc,networkpolicy
oc -n agent-builds get pipelinerun,taskrun,pods
oc -n agent-builds logs -l tekton.dev/task=agent-image-build -c step-build --tail=50
```

Common failures:

- **Build: `unknown flag: --docker-config`.** The Kaniko version in the Task does
  not support it; credentials come from `DOCKER_CONFIG` pointing at the shared
  workspace `.docker` directory.
- **Build: `401` from `/openshift/token`.** The docker config username has a
  colon (`system:serviceaccount:...`). Use `serviceaccount` as the username; the
  internal registry validates the token, not the username.
- **Build: `repository name "agent-runtime/agents/x" invalid`.** The image path
  must be `<project>/<name>` on the internal registry; the API now generates
  `<registry>/<agent>:build-<unix>`.
- **Agent pod `CreateContainerConfigError` on OpenShift.** The policy's explicit
  `run_as_user: 1001` is rejected by `restricted-v2`. The OpenShift overlays set
  `AGENT_USE_SCC_UID=true`; the controller then omits UID/GID and lets the SCC
  assign them.
- **`/api/v1` calls 401 after enabling auth.** The request did not pass through
  oauth-proxy (no `X-Forwarded-User`). Hit the Route, not the API Service.
- **Console gateway card reachable, agents not.** They are independent: agents
  are ordinary Deployments in the project namespace, not OpenShell sandboxes.

## 9. Cleanup

Delete validation agents through the console or API so the finalizer removes
workloads, Services, NetworkPolicies, and PipelineRuns:

```sh
curl -sk -X DELETE "https://$HOST/api/v1/agents/smoke-agent"
curl -sk -X DELETE "https://$HOST/api/v1/agents/build-check"
```

To remove the whole installation (this deletes the projects and all agents):

```sh
helm uninstall openshell -n openshell
oc delete -f /tmp/agent-sandbox.yaml --ignore-not-found
oc delete project agent-builds openshell agent-runtime ideabot
```

Remove the GitHub identity provider from `oauth/cluster` and the
`openshift-config/github-oauth` Secret if they were created only for this demo.

## 10. Known limitations

- The base `SandboxPolicy` documents declare `run_as_user`/`run_as_group: 1001`.
  On OpenShift the controller skips them (`AGENT_USE_SCC_UID=true`) because
  `restricted-v2` rejects an explicit UID; the SCC assigns the IDs instead.
- The build namespace is shared by all tenants. PipelineRun ownership is checked
  by labels and unique names, but a production multi-tenant deployment should
  use a per-namespace builder or stronger admission isolation.
- OpenShell 0.1.9 is an experimental Helm chart. The gateway is installed and
  reachable; this POC's agents are Kubernetes Deployments, not OpenShell
  sandboxes.
- The auth overlay is validated only after the GitHub client ID, client secret,
  organization, and OAuth application are supplied.
- The cluster is shared. Changes are limited to the five namespaces in the table
  above; do not apply the overlays into an existing project.
