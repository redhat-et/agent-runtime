# GitHub login on kind

The console is served through `oauth2-proxy`, which completes the GitHub OAuth
flow, enforces `GITHUB_ORG`, and forwards the login to nginx as
`X-Forwarded-User`. The API derives the user's namespace and RBAC from that
header.

## 1. GitHub OAuth app

Create an OAuth app with callback:

```
http://localhost:8099/oauth2/callback
```

The tunnel mapping `localhost:8099` to the console NodePort is created by the
kind config (`hack/up.sh`); use the same host in the callback.

## 2. Credentials

```sh
export GITHUB_CLIENT_ID=...
export GITHUB_CLIENT_SECRET=...
export GITHUB_ORG=your-org
# required: PAT with read:org, to check invited users server-side
export GITHUB_TOKEN=...
./hack/oauth-secret.sh
```

The script creates one Secret, `agent-runtime-oauth`, holding the client
ID/secret, cookie secret, organization, redirect URL and the GitHub token. The expected keys are documented in `secret.example.yaml`. Everything
auth-related is read from that Secret with `secretKeyRef`; there is no
ConfigMap. It then rolls the console and API.

## 3. Apply the proxy overlay

```sh
make oauth
kubectl -n agent-runtime rollout status deploy/console
```

The overlay adds the `oauth2-proxy` sidecar, points the console Service at port
4180, and sets `AGENT_AUTH_DISABLED=false` on the API.

## 4. Verify

- Open `http://localhost:8099/` and sign in with a GitHub account in the org.
- The masthead shows the login, the project bar shows `<login>-agents`, and the
  namespace is created on first request.
- On Overview, the namespace owner can invite another GitHub login. The invited
  user sees the namespace in the project menu after their next request (the API
  caches accessible namespaces for 10 seconds).
- `kubectl auth can-i list agents.agents.openshell.io -n <owner>-agents --as=<invitee>`
  returns yes.

## Reverting to the single-user console

```sh
kubectl apply -k deploy/kind
kubectl -n agent-runtime set env deploy/agent-runtime-apiserver AGENT_AUTH_DISABLED=true
kubectl -n agent-runtime rollout restart deploy/console deploy/agent-runtime-apiserver
```

The Secret is harmless when the overlay is not applied.

## Notes

- Only the console Service is exposed through the proxy. The API Service is
  still reachable inside the cluster, so the header trust boundary is
  cluster-internal.
- The `deploy/kind` and `deploy/openshift-bootstrap` overlays set
  `AGENT_AUTH_DISABLED=true` for local/bootstrap use. Never leave it on in a
  shared deployment.
- The token exchange uses `read:org` for the GitHub organization check. No
  repository scopes are requested.
