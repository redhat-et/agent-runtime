#!/usr/bin/env bash
# Create the GitHub OAuth credentials for the kind deployment.
#
# Required:
#   GITHUB_CLIENT_ID       OAuth app client ID
#   GITHUB_CLIENT_SECRET   OAuth app client secret
#   GITHUB_ORG             organization whose members may sign in
# Required:
#   GITHUB_TOKEN           PAT with read:org, used to validate invited users
# Optional:
#   OAUTH_REDIRECT_URL     defaults to http://localhost:8099/oauth2/callback
#   COOKIE_SECRET          defaults to a random 32-byte hex string
set -euo pipefail

: "${GITHUB_CLIENT_ID:?set GITHUB_CLIENT_ID}"
: "${GITHUB_CLIENT_SECRET:?set GITHUB_CLIENT_SECRET}"
: "${GITHUB_ORG:?set GITHUB_ORG}"

redirect="${OAUTH_REDIRECT_URL:-http://localhost:8099/oauth2/callback}"
case "$redirect" in
  http://localhost:8099/oauth2/callback|http://127.0.0.1:8099/oauth2/callback) ;;
  *)
    echo "OAUTH_REDIRECT_URL must be the local console callback on port 8099" >&2
    exit 1
    ;;
esac
# Keep the existing cookie and GitHub token when re-running so sessions
# survive and a token is not silently dropped.
existing_cookie="$(kubectl -n agent-runtime get secret agent-runtime-oauth \
  -o jsonpath='{.data.cookie-secret}' 2>/dev/null | base64 -d 2>/dev/null || true)"
cookie="${COOKIE_SECRET:-${existing_cookie:-$(openssl rand -hex 16)}}"
existing_token="$(kubectl -n agent-runtime get secret agent-runtime-oauth \
  -o jsonpath='{.data.github-token}' 2>/dev/null | base64 -d 2>/dev/null || true)"
token="${GITHUB_TOKEN:-${existing_token:-}}"
: "${token:?set GITHUB_TOKEN (PAT with read:org)}"

# Keep credentials out of argv/process listings. kubectl reads each value from
# a private temporary file; the files are removed on exit.
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT
chmod 700 "$workdir"
printf '%s' "$GITHUB_CLIENT_ID" >"$workdir/client-id"
printf '%s' "$GITHUB_CLIENT_SECRET" >"$workdir/client-secret"
printf '%s' "$cookie" >"$workdir/cookie-secret"
printf '%s' "$GITHUB_ORG" >"$workdir/org"
printf '%s' "$redirect" >"$workdir/redirect-url"

secret_args=(
  --from-file=client-id="$workdir/client-id"
  --from-file=client-secret="$workdir/client-secret"
  --from-file=cookie-secret="$workdir/cookie-secret"
  --from-file=org="$workdir/org"
  --from-file=redirect-url="$workdir/redirect-url"
)
printf '%s' "$token" >"$workdir/github-token"
secret_args+=(--from-file=github-token="$workdir/github-token")

kubectl -n agent-runtime create secret generic agent-runtime-oauth \
  "${secret_args[@]}" \
  --dry-run=client -o yaml | kubectl apply -f -

kubectl -n agent-runtime rollout restart deploy/console
kubectl -n agent-runtime rollout restart deploy/agent-runtime-apiserver

echo "OAuth configured for org ${GITHUB_ORG}; callback ${redirect}"
echo "GitHub OAuth app callback must match: ${redirect}"
