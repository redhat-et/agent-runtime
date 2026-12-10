# OpenShift deployment

The full, tested setup is in [`getting_started.md`](../../getting_started.md).
Run the commands below from the repository root. This directory contains the
GitHub-authenticated overlay; the first deployment is `../openshift-bootstrap`
(auth off), which shares `../openshift-common`.

## Layout

| Path | Purpose |
| --- | --- |
| `../openshift-bootstrap` | auth-off console on Quay API/UI images, for first validation |
| `../openshift-common` | API NetworkPolicy, image admission policy, registry role bindings |
| `../openshift` | GitHub login via the cluster OAuth server (oauth-proxy sidecar) |
| `../tekton` | OpenShift Pipelines Tasks and the agent build Pipeline |
| `oauth-github.yaml.example` | cluster `OAuth` with a GitHub identity provider |
| `pipelines-subscription.yaml` | OpenShift Pipelines operator Subscription |

Both overlays deploy the API and console from Quay:

```
quay.io/redhat-et/agent-runtime-api:latest
quay.io/redhat-et/agent-runtime-ui:latest
```

They rewrite only the demo template to the cluster-internal image:

```
image-registry.openshift-image-registry.svc:5000/agent-runtime/agent-demo:latest
```

Provide a pull secret in `agent-runtime` if the Quay repositories are private.
The demo ImageStream remains private; the shared overlay and the API grant
`system:image-puller` to tenant service accounts.

They also set `AGENT_REGISTRY` to
`image-registry.openshift-image-registry.svc:5000/agent-runtime`,
`AGENT_REGISTRY_INSECURE=true`, and `AGENT_USE_SCC_UID=true`. The controller
omits the policy's explicit UID/GID on OpenShift because `restricted-v2`
rejects them; the SCC assigns them instead.

## Bootstrap first

Follow `../../getting_started.md` sections 2–5. In short:

```sh
# build the three images into the agent-runtime ImageStreams (section 2)
oc apply -f deploy/openshift/pipelines-subscription.yaml
oc apply -k deploy/tekton
oc apply -k deploy/openshift-bootstrap
oc get route console -n agent-runtime
```

The bootstrap has no login. Verify create/chat/quarantine/release and one build
before exposing the console.

## Enable GitHub login

1. Create the GitHub OAuth app with callback
   `https://oauth-openshift.apps.<cluster-domain>/oauth2callback/github`,
   restricted to the organization.
2. Create `openshift-config/github-oauth` and apply the `OAuth` resource from
   `oauth-github.yaml.example`.
3. Create the console Secret (only the org and cookie secret; the GitHub client
   secret stays in `openshift-config`):

   ```sh
   oc -n agent-runtime create secret generic agent-runtime-oauth \
     --from-literal=org=<github-organization> \
     --from-literal=cookie-secret="$(openssl rand -hex 32)"
   ```

   Add `--from-literal=github-token=<pat-with-read:org>` if the API should
   validate invited users against GitHub. Apply
   `secret.example.yaml` only as a reference; do not apply placeholders.
4. Apply the overlay:

   ```sh
   oc apply -k deploy/openshift
   oc -n agent-runtime rollout status deploy/console --timeout=300s
   oc -n agent-runtime rollout status deploy/agent-runtime-apiserver --timeout=300s
   ```

The console Service is patched to port 4180. The Route terminates TLS at the
router (edge) and forwards plain HTTP to the oauth-proxy sidecar, which
authenticates against the cluster OAuth server and forwards
`X-Forwarded-User`. The API sets `AGENT_AUTH_DISABLED=false`, reads `GITHUB_ORG`
from `agent-runtime-oauth`, and uses `/oauth/sign_out` as the sign-out path.

## Per-user namespaces and RBAC

On first login the API creates `<lowercased-github-login>-agents`, binds the
namespaced Roles, adds the internal-registry image-puller binding, and records
the owner annotation. Catalog read access comes from a static
`system:authenticated` ClusterRoleBinding, so the API does not mint cluster-wide
bindings. Kubernetes user subjects
keep the exact GitHub casing; only namespace and binding names are lowercased.
Invitations are plain `User` subjects, so `oc` and the console share permissions.

## Security notes

- The API trusts `X-Forwarded-User`. The API NetworkPolicy allows only the
  console pod; never expose the API Service directly. The Route is the only
  ingress.
- `agent-runtime-image-guard` blocks `Agent.spec.image` changes for tenants.
  Only the API SA, the builder SA, and `system:masters` can set it.
- The build namespace is shared. PipelineRun ownership is label-checked and
  each retry gets a unique name, but production multi-tenant isolation should
  use a per-namespace builder.
- The GitHub identity provider's organization list is the login boundary; the
  API's `GITHUB_ORG` and optional `github-token` are defense in depth.

## Limitations

- `deploy/tekton` requires OpenShift Pipelines; it is not upstream Tekton.
- The base policies still declare UID/GID 1001. They are not applied literally
  on OpenShift (`AGENT_USE_SCC_UID=true`).
- The OpenShell gateway is a separate Helm release (see `../../getting_started.md`
  section 4). Agents in this POC are Deployments, not OpenShell sandboxes.
