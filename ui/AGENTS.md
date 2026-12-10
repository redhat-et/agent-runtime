# AGENTS.md

Static, no-build visual POC of an agent-runtime console (PatternFly 6.7.0, dark).
Agents, activity and the agent catalog are fetched from the agent-runtime API at
`/api/v1`. The browser holds no seed data: agents start empty, and catalog cards
come from `AgentTemplate` resources in the cluster.

## Run and check

- `python3 -m http.server 8099` from `ui/`, then http://localhost:8099/.
  Opening `index.html` via `file://` does not work: the console fetches `/api/v1`
  and shows a banner when the API is unreachable.
- No `package.json`, lockfile, build, lint, typecheck, or unit-test framework.
  Don't add npm tooling for a one-off change. The only CI check is
  `node --check ui/app.js` plus the vendored-asset/cache-buster checks in
  `.github/workflows/ui-image.yaml`.
- `Containerfile` packages the static files on UBI 9 nginx (UID 1001, port 8080):
  `cd ui && podman build -t agent-runtime-ui .`
- Quick syntax check only: `node --check app.js`.
- No in-repo test suite. Browser checks are done by loading the page with
  Playwright from a scratch directory outside this repo.
- The page is a self-contained demo; drive flows through the UI to exercise
  state (e.g. OpenShell → quarantine an agent, then release it).

## Architecture

- `index.html` is the entire shell. Script order matters: `icons.js`, then `app.js`.
  The stylesheet and both script tags carry a `?v=` cache-buster; bump it when
  changing those files or the browser may keep an old copy.
- `app.js` is one classic-script IIFE: constants/data, `state`, render functions,
  then delegated `click` / `change` / `input` / `keydown` listeners. No modules,
  framework, or router — keep it that way unless asked.
- Render model: mutate `state` or the data arrays, then re-render. `renderAll()`
  does the full pass via `renderMasthead()`, `renderNav()`, `renderChrome()`
  (project bar, page heading), `renderTabBody()`, and `renderWizard()`.
  Every render replaces `innerHTML` wholesale; there is no diffing.
- `renderTab()` dispatches on `state.tab`: `overview`, `activity`, `agents`,
  `catalog`, `playground`, `openshell`.
- Interactions use `[data-action]` attributes handled in the click switch. Add a
  `case` there instead of inline handlers; form controls use the change/input listeners.
- `#overlay-root` is owned by `renderWizard()` and cleared when no wizard is open.
  Don't put other overlays there; menus go in `#floating-root`.

## Gotchas

- `.pf-v6-c-page__main` is the scroll container, not the window. `window.scrollTo`
  and full-page screenshots won't capture below the fold; scroll the main element
  or screenshot a locator.
- Full-tab re-render loses focus, caret, and scroll. For live filters follow
  `rerenderAgents()` (restores focus/caret) or `rerenderCatalog()` (replaces only
  `#catalog-grid`). The playground re-scrolls its transcript via `scrollPgTranscript()`.
- Icons come only from `icons.js` (`window.PF_ICONS`, `pfIcon(name)`). `ic('name')`
  silently renders nothing for an unknown name; add to that map instead of inlining
  new SVG. The map is generated from `@patternfly/react-icons` RH UI variants;
  `red-hat` is the one local brand addition.
- The dark theme is PF gray tokens remapped in `html.pf-v6-theme-dark` to the
  `--console-*` vars in `styles.css`. Use those vars; the primary action is
  `--console-primary` (#4b8fd6), not PF's default blue.
- The sidebar intentionally contains only the "Agent platform" section. Do not add
  core OpenShift nav (Workloads, Networking, etc.).
- Sidebar current state lives on the active **leaf** link (`navSubCurrent`), never on
  an expandable parent. PF's accent custom property inherits into subnav items, so a
  current parent paints every child. `revealNavSection()` expands the owning section
  when the tab changes. Home's subitems use `view` instead of `tab`; both are
  normalized to `data-tab` on the leaf link. OpenShell's subitems carry `os`
  (`sandboxes`, `policy`, `quarantine`); `openOsView()` renders the matching
  full page (`osSandboxesPage`, `osPoliciesPage`, `osQuarantinePage`). There is
  no OpenShell drawer any more: a sandbox row opens the agent drawer.
- Product name is "OpenShell" (one word). The README's view table and concept
  mapping act as the feature spec — keep them in sync when views change.
- Navigation is the left sidebar only; there is no top tab bar. The page heading
  is derived from `state.tab` (Agents, Catalog, Playground, OpenShell, Overview,
  Activity feed), and the sidebar leaf owns the current state.

## Data

- `AGENTS` starts empty and is replaced on every poll from `GET /api/v1/agents`
  **in the active namespace**. The wizard POSTs to the API; hibernate/resume/
  restart/delete call the API and then refresh. `refreshLive({quiet:true})` runs
  every 5s and skips the table while an input is focused or the wizard is open.
- `PROJECT` starts as `ideabot` but is replaced with `session.namespace` from
  `GET /api/v1/me` in `bootstrap()`. `state.activeNamespace` is sent as
  `X-Agent-Namespace` on every API call; the project menu switches it and the API
  validates it against the user's grants. Do not hard-code a namespace in a
  request or the manifest.
- `state.session` holds the login, own namespace, accessible namespaces and the
  `authDisabled` flag. `state.access` holds the active namespace owner and the
  invited logins. The access panel's owner check is
  `state.access.owner === state.session.user`; `session.owner` is only the
  bootstrap namespace's ownership and is stale after switching.
- The access panel (Overview) grants/revokes with `POST /api/v1/access` and
  `DELETE /api/v1/access/{username}`. Only the owner sees the form; the API also
  enforces it.
- Build-enabled agents carry `build` in the create payload. Phases are
  `Building` → `Provisioning` → `Running`; the drawer build section reads
  `GET /api/v1/agents/{name}/build` and shows the Tekton tasks, image and digest.
- `ACTIVITY` is mapped from `GET /api/v1/activity` (Kubernetes Events). Local
  `logActivity` calls only cover UI-only interactions; server events win on the
  next poll.
- `state.apiError` renders a banner above the tab body when the API is
  unreachable; there is deliberately no offline fixture fallback. The OAuth
  proxy normally redirects to sign-in before the console loads, so a 401 banner
  means the API is exposed without identity headers.
- `OPEN_SHELL` no longer exists. The gateway object is `GATEWAY`, refreshed from
  `GET /api/v1/openshell/gateway`; the sandbox table is derived from `AGENTS`.
  Agent sandbox fields (isolation, egress, ttl) are stored on the `Agent` CR and
  shown in the drawer manifest.
- Created agents carry `isolation`, `egress` and `ttl` from the wizard, so the
  drawer manifest reflects the request instead of inferring from `sandbox`.
- `CATALOG` is replaced on every poll from `GET /api/v1/catalog`, which maps
  `AgentTemplate` resources (displayName, description, image, defaults, tags).
  The image lives only in the template; the create payload sends `template`.
- `POLICIES` is replaced on every poll from `GET /api/v1/policies`, which maps
  `SandboxPolicy` resources plus a compiled view (egress, ports, hosts,
  writable paths, runAsUser, usage count). The wizard requires one; the API
  derives egress from it, so a request cannot widen the policy.
- Agents reference a template (`agent.template` / `agent.templateName`) and a
  policy (`agent.policy` / `agent.policyName`), and show both in the drawer. The
  manifest carries `spec.template` and `spec.policy`, not `skills`. The old cart
  / signed-OCI-digest concept stays removed.
- Agents, activity and lifecycle state persist in the cluster; filters, toasts,
  wizard state and playground history are still per-reload.
- Agent drawer runtime metrics and session logs are derived deterministically from
  the agent name and `runtime` state (`agentRuntimeInfo`, `agentSessionLogs`). They
  update on hibernate/resume/restart but are not streamed.
- Selecting an existing agent in the playground copies its model; prompts then
  POST to `/api/v1/agents/{name}/chat`, which proxies to the agent Service.
  Freestyle has no workload and replies with a hint. The reply renders the
  agent's `details.hostname`/`sha256`/`policy`/`uptime` under the bubble.
- The wizard requires a catalog entry (`state.wizard.template`) and a policy
  (`state.wizard.policy`). Picking a template reseeds model, isolation and TTL
  from its defaults; egress is derived from the policy and the image is never
  editable. `open-wizard` refuses when either `CATALOG` or `POLICIES` is empty.

## Browser-check quirks

- There is no top tab bar; `[data-tab]` appears on sidebar leaf links. OpenShell's
  parent section starts collapsed after a reload: click the `OpenShell` nav
  button before clicking `[data-os="policy"]` or `[data-os="quarantine"]`.
- The sidebar Policies and Quarantine items render full pages; they do not open a
  drawer. Policies use `.os-policy-facts`; a sandbox row uses `os-open`, which
  opens the agent drawer.
- Sidebar labels include badge text when counts exist (e.g. `Quarantine1`). Remove
  `.pf-v6-c-badge` before comparing label text.
- The drawer's quarantine demo action is `agent-violation`; `agent-release`
  clears it. The Quarantine page lists held agents and releases them.
- Auth is on in the kind cluster when the OAuth overlay is applied, but there is
  no real GitHub login in the test environment. Drive the authenticated UI with
  Playwright `page.setExtraHTTPHeaders({'X-Forwarded-User': 'alice'})`; nginx
  forwards the header and the API provisions `alice-agents`. Without the header
  every `/api/v1` call except `/healthz` returns 401.
- The project menu is `[data-action="project-menu"]`; its items are
  `[data-action="switch-namespace"][data-value="<ns>"]`. Selecting a namespace
  re-fetches the active tab; the sidebar stays on the same view.
- The sidebar Catalog section starts collapsed; click the `Catalog` nav button
  before `[data-tab="playground"]`.

## Repo state

- The console is the `ui/` directory of the `agent-runtime` monorepo. The API is
  in `../api`; shared deployment manifests are in `../deploy`; CI workflows are
  in `../.github/workflows`. Do not commit `.playwright-mcp/` logs or
  `.DS_Store`.
