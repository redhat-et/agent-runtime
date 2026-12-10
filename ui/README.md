# Agent Runtime — console POC

A no-build **agent runtime console**: PatternFly 6 (6.7.0) markup styled to
match the dark Red Hat OpenShift console chrome. Agents and the agent catalog
are real Kubernetes resources served by
[`api/`](../api) at `/api`; the console holds no seed
data of its own.

The console talks to the agent-runtime API at `/api/v1`, so it is served behind
the cluster's nginx proxy (see the repository `api/` directory). For a UI-only
preview the static server works, but the console shows an API error banner:

```sh
cd ui
python3 -m http.server 8099
# http://localhost:8099/
```

## Container image

The `Containerfile` builds a static image on Red Hat UBI 9 nginx. The image runs
as UID 1001 on port 8080, so it is compatible with rootless podman and OpenShift
`restricted-v2`.

```sh
podman build -t agent-runtime-ui .
podman run --rm -p 8080:8080 agent-runtime-ui
# http://localhost:8080/
```

## Demo

Earlier recordings are in `demo/` (`platform-demo.mp4`,
`agent-creation-demo.mp4`, plus still frames). They predate the real
`SandboxPolicy` catalog and the quarantine views: the OpenShell screens in those
clips show the old proposal/prover mock, while the current console lists the
policies installed in the cluster.

## What it shows

All views are reached from the left sidebar (`index.html` has no top tab bar).
Agents, activity and the catalog are fetched from the API:

| View | Demonstrates |
| --- | --- |
| **Overview** | Platform summary cards (agents, sandboxes, policies, quarantined), runtime breakdown, a needs-attention list with release actions, quick actions, recent activity, and the **Namespace access** panel: the owner and invited GitHub logins for the active namespace, with grant/revoke controls for the owner. |
| **Activity feed** | Chronological agent, policy, playground and catalog events. Actions taken in the UI append to the feed immediately. |
| **Agents** | Live agents, sortable/filterable/paginated table with the catalog entry and sandbox policy behind each agent, phase + egress, kebab actions (hibernate / resume / quarantine / release / restart / manifest / delete), side drawer with runtime metrics, session logs, lifecycle stepper, policy detail, the Tekton **build** section (PipelineRun, image, digest, per-task status) and the generated `Agent` manifest. |
| **Catalog** | Searchable list of `AgentTemplate` entries: display name, description, image, port, tags and default model/egress/isolation/TTL. Each card opens the wizard with that entry preselected. |
| **Playground** | Select an agent, send a prompt, and the API forwards it to the agent's Service. The reply is produced by the pod (pod name, uptime and policy revision are shown under it). Freestyle has no workload and says so. |
| **OpenShell** | Real gateway probe (`openshell` in the `openshell` namespace), sandboxes derived from Agent resources, the deployable `SandboxPolicy` catalog with each policy's YAML, and a quarantine page that releases held agents. |

`Create agent` opens a 4-step wizard (details → catalog entry → sandbox & policy
→ manifest review). The catalog step chooses exactly one `AgentTemplate`; the
policy step chooses exactly one `SandboxPolicy`. The image is never editable in
the browser, and the policy is the source of truth for egress. The details step
has a **Build a per-agent image with Tekton** switch; when on, the create request
sends `build: true` and the API starts a PipelineRun instead of running the
template image directly. The wizard offers
OpenShell only, with `microvm` or `namespace` isolation; Tidepool and gVisor are
not exposed for now. Creating an agent refreshes the table from the API, opens
its drawer, and appends a creation event to the activity feed and overview.

## Meeting-notes mapping

- **Agent lifecycle** — inactive agents can be offloaded to zero replicas. The
  first playground prompt wakes an offloaded agent automatically; the agent
  drawer exposes hibernate/resume and the wizard stores an idle-offload
  preference.
- **Sandbox execution** — the OpenShell gateway is deployed in the cluster and
  the console probes it. A selected `SandboxPolicy` is a real OpenShell v1
  policy document; the controller enforces the Kubernetes-expressible subset
  (process identity, read-only root filesystem, writable paths, egress ports).
  The wizard uses namespace isolation by default and can opt into microVM
  isolation.
- **Agent catalog → playground** — an `AgentTemplate` owns the image, the
  display name/description and the wizard defaults. An `Agent` references one
  template and one policy by name, so the manifest carries `spec.template` and
  `spec.policy` instead of an image. The playground calls the agent's Service
  through the API, so a reply proves the Deployment, Service and NetworkPolicy
  are working.
- **Least-privilege agents** — policy is explicit and deployer-owned, and the
  agent carries the exact policy revision into its pod. Quarantine is the
  enforcement action: scale to zero plus deny-all ingress and egress. This is
  the enterprise alternative where OpenClaw Enterprise overlaps; agents are
  configuration, not vendored runtime code.

## OpenShell tab model

Grounded in [ai-openshell/openshell](https://github.com/ai-openshell/openshell)
(CNCF; docs at [docs.nvidia.com/openshell](https://docs.nvidia.com/openshell/latest/)):

- **Gateway** — the real `openshell` Deployment in the `openshell` namespace,
  reached at `openshell.openshell.svc.cluster.local:8080`. The console shows
  reachability and version from `/api/v1/openshell/gateway`; the local install
  runs plaintext without auth, so the page says so.
- **Sandboxes** — one row per Agent: policy and revision, phase, image, egress,
  and the quarantine reason. Opening a row opens the agent drawer.
- **Policies** — the `SandboxPolicy` catalog (`GET /api/v1/policies`) with
  display name, revision, description, tags, usage count, compiled egress
  ports/hosts and the upstream policy YAML. Policies are deployer-owned;
  the console only reads them.
- **Quarantine** — agents whose `desiredState` is `Quarantined`, with the
  reported reason and denied request. Release restores the workload under the
  same policy revision. Runtime supervisors report violations through
  `POST /api/v1/agents/{name}/violations`; the drawer has a demo button.

Upstream OpenShell stores policy as per-sandbox revisions plus one global
policy, not as a reusable named catalog. `SandboxPolicy` is therefore the
console's carrier for selectable policies, and it keeps the upstream document
format so the gateway can consume it later.

## Files

- `index.html` — page shell (masthead, sidebar, project bar, tab host, overlays).
- `app.js` — data, render functions, event delegation (no framework).
- `styles.css` — console-dark token remap plus a few layout helpers.
- `icons.js` — generated icon map from `@patternfly/react-icons` RH UI variants.
- `vendor/` — PatternFly 6.7.0 CSS, Red Hat fonts, PF icon font.
- `Containerfile` — UBI 9 nginx image for serving the static prototype.
- `demo/` — recorded agent-creation walkthrough (MP4) and still frames.

PatternFly assets and fonts are vendored; the only runtime network calls are to
the same-origin `/api/v1`.

## Identity, namespaces and access

The console is fronted by the GitHub OAuth proxy described in
`../deploy/oauth`. The proxy forwards the login as
`X-Forwarded-User`; the browser never authenticates to the API directly and never
supplies a namespace of its own.

- `bootstrap()` calls `GET /api/v1/me`, stores the login and the namespaces it can
  use, and replaces the placeholder `ideabot` project name with the active
  namespace (`<login>-agents` on first sign-in).
- The masthead shows the signed-in login and signs out through
  `/oauth2/sign_out`.
- `API.request` adds `X-Agent-Namespace` for every call. The project menu lists
  `session.namespaces`; choosing another namespace re-fetches agents, activity,
  policies and the access list for that namespace. The API rejects a namespace
  the user has not been granted (`403`), so the menu is a convenience, not the
  security boundary.
- The Overview access panel reads `GET /api/v1/access`. Only the namespace owner
  (the login in the `agents.openshell.io/owner` annotation) sees the grant form.
  Granting calls `POST /api/v1/access`; the target must be a GitHub login, and
  when the API has a server token it must be an active member of the configured
  organization. Revoking calls `DELETE /api/v1/access/{username}`.
- With `AGENT_AUTH_DISABLED=true` (the local static-preview path) no proxy is
  present; the API serves the configured development namespace as user `local`,
  the project menu has one entry, and the access panel is read-only.

## Build phases in the UI

`agent.phase` moves through `Building` → `Provisioning` → `Running` while the
pipeline runs; `Provisioning` is the smoke-test window after the image is
promoted. The drawer shows the five Tekton tasks (`generate`, `build`,
`promote`, `smoke`, `finalize`) with their statuses and the promoted image digest.
`chat` returns `409` until the build succeeds, and the playground renders that
message instead of a reply.
