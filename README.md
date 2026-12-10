# Agent Runtime

The agent-runtime control plane and console, in one repository:

| Path | Contents |
| --- | --- |
| `api/` | Go API server, controller, demo workload, CRDs and unit tests |
| `ui/` | Static PatternFly console (no build step, no npm dependencies) |
| `deploy/` | Kustomize base, kind and OpenShift overlays, Tekton pipeline |
| `hack/` | Local kind, registry and OAuth helpers |
| `getting_started.md` | End-to-end ROSA/OpenShift deployment |
| `.github/workflows/` | API and console image publishing |

The API and console are deployed together and share the `/api/v1` contract, so
they live in one repository with separate build contexts.

## Quick start

```sh
make check          # go vet, go test, node --check ui/app.js
make build          # linux/amd64 binaries into api/bin/linux
make images         # podman images for api, demo and console
```

On a workstation with kind, podman and kubectl:

```sh
make up             # cluster, images, registry, Tekton, manifests
```

For the OpenShift/ROSA path, follow [`getting_started.md`](getting_started.md).

## Image publishing

Two GitHub Actions workflows publish to Quay:

| Workflow | Image |
| --- | --- |
| `api-image` | `quay.io/redhat-et/agent-runtime-api` |
| `ui-image` | `quay.io/redhat-et/agent-runtime-ui` |

- Pull requests and `workflow_dispatch` build without pushing.
- Pushes to `main` publish `latest`, the branch name, and `sha-<short>`.
- Tag pushes publish the tag as well.
- Both workflows build `linux/amd64` (the cluster architecture).

Configure these repository secrets with a Quay robot account that has write
access to the two repositories:

```
QUAY_USERNAME
QUAY_PASSWORD
```

The workflows use `api/Containerfile.api` and `ui/Containerfile`. The demo
workload image (`agent-demo`) is still built by the in-cluster BuildConfig in
`getting_started.md`; it can be added as a third workflow later.

Both OpenShift overlays deploy the API and console from the Quay names above
(`latest`) and build only the demo workload image in-cluster. If the Quay
repositories are private, add a pull secret to the `agent-runtime` namespace;
the GitHub Actions credentials are not available to the cluster.

## Documentation

- [`getting_started.md`](getting_started.md) — prerequisites, images,
  OpenShift Pipelines, OpenShell, bootstrap, validation, GitHub login
- [`api/README.md`](api/README.md) — CRDs, API, RBAC and kind workflow
- [`ui/README.md`](ui/README.md) — console views and behavior
- [`deploy/openshift/README.md`](deploy/openshift/README.md) — OpenShift overlays
- [`AGENTS.md`](AGENTS.md) — repository working rules
- [`ui/AGENTS.md`](ui/AGENTS.md) — console-specific implementation notes
