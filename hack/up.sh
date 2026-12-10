#!/usr/bin/env bash
# Create the kind cluster, build and load images, and apply the manifests.
set -euo pipefail
cd "$(dirname "$0")/.."

CLUSTER=agent-runtime
export KIND_EXPERIMENTAL_PROVIDER=podman

if ! kind get clusters | grep -qx "$CLUSTER"; then
  kind create cluster --config deploy/kind/kind-config.yaml --wait 240s
else
  echo "cluster $CLUSTER already exists"
fi

kind export kubeconfig --name "$CLUSTER" >/dev/null
kubectl config use-context "kind-$CLUSTER" >/dev/null
if [ "$(kubectl config current-context)" != "kind-$CLUSTER" ]; then
  echo "kubectl is not on kind-$CLUSTER" >&2
  exit 1
fi

make images
make kind-load
make registry

# Tekton is installed once; the Tasks/Pipeline are applied below.
if ! kubectl get namespace tekton-pipelines >/dev/null 2>&1; then
  kubectl apply -f https://infra.tekton.dev/tekton-releases/pipeline/previous/v1.19.0/release.yaml
  kubectl -n tekton-pipelines rollout status deploy/tekton-pipelines-controller --timeout=240s
  kubectl -n tekton-pipelines rollout status deploy/tekton-pipelines-webhook --timeout=240s
fi

# CRDs first so the cluster-scoped catalog can be created in the same run.
make deploy
kubectl -n agent-runtime rollout status deploy/agent-runtime-apiserver --timeout=180s
kubectl -n agent-runtime rollout status deploy/agent-runtime-controller --timeout=180s
kubectl -n agent-runtime rollout status deploy/console --timeout=180s

echo
echo "Console: http://localhost:8099/ (tunnel 8099 first if remote)"
echo "Tunnel:  ssh -N -L 8099:127.0.0.1:8099 <host>"
