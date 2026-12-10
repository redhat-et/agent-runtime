# AGENTS.md

Monorepo working rules for the agent runtime. The global instructions in
`~/.config/opencode/AGENTS.md` still apply, including the `ocr` review gate
before every commit or push and the use of dedicated namespaces on the shared
cluster.

## Layout

- `api/` — Go module (`github.com/rcook/agent-runtime-api`); all `go` commands
  run from this directory.
- `ui/` — classic-script static console. No `package.json`, bundler, linter or
  test framework. Do not add npm tooling for a one-off change.
- `deploy/` — shared Kustomize base and overlays. Paths inside a kustomization
  are relative to that kustomization.
- `hack/` — local development scripts; they assume the repository root as cwd
  after their own `cd` (see `hack/up.sh`).
- `.github/workflows/` — API and UI image builds.

## Commands

Run from the repository root:

```sh
make check          # go vet + go test + node --check
make build          # linux/amd64 binaries into api/bin/linux
make images         # api, demo and ui local images
make ui-check       # only the static console syntax check
make deploy         # apply the kind manifests to the current context
```

Go-only commands can also be run from `api/` (`go test ./...`, `go vet ./...`).
The UI can be previewed from `ui/` with `python3 -m http.server 8099`; it shows
an API-unreachable banner because there is no `/api` proxy.

The UI shell and asset tags carry a `?v=` cache-buster. Bump it when changing
`app.js`, `icons.js` or `styles.css`, and rebuild the console image.

## Image workflows

- `api-image` builds `api/Containerfile.api` after `make build` and pushes
  `quay.io/redhat-et/agent-runtime-api`.
- `ui-image` checks `ui/app.js`, validates vendored assets and cache-busters,
  then builds `ui/Containerfile` and pushes
  `quay.io/redhat-et/agent-runtime-ui`.
- Registry credentials are repository secrets `QUAY_USERNAME` and
  `QUAY_PASSWORD`; pull requests never push.
- Do not put registry credentials, kubeconfigs, GitHub tokens or a filled-in
  `agent-runtime-oauth` Secret in the repository.

## Testing and cluster access

- Fast checks are local. Postgres-backed or repeated integration runs go to
  `ssh amd`, and isolated cluster validation uses a new namespace on the shared
  OpenShift cluster. Never modify existing projects or workloads.
- The OpenShift path is documented in `getting_started.md`; keep it in sync when
  overlays, image names or the auth flow change.
- UI browser checks live outside the repository. Preserve the no-build model and
  the render/event-delegation patterns described in `ui/AGENTS.md`.

## Review gate

Run the `ocr` gate on the exact change set before `git commit` or `git push`,
per `~/.config/opencode/skills/ocr-gate/`. A green test suite is not a
substitute.
