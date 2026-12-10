#!/usr/bin/env bash
# Local registry for kind, used by the Tekton image-build pipeline.
#
# The kind node pulls built images from the registry Service over the pod
# network, while Kaniko (running in a pod) pushes to the same Service. The
# node's containerd is configured with a mirror so it can pull the plain-HTTP
# registry by its in-cluster name.
set -euo pipefail

CLUSTER="${CLUSTER:-agent-runtime}"
NETWORK="${NETWORK:-kind}"
REGISTRY_NAME="${REGISTRY_NAME:-kind-registry}"
REGISTRY_HOST="${REGISTRY_HOST:-kind-registry.kube-system.svc.cluster.local:5000}"
HOST_PORT="${HOST_PORT:-5001}"
BASE_IMAGE="${BASE_IMAGE:-localhost/agent-demo:dev}"
BASE_TARGET="${BASE_TARGET:-${REGISTRY_HOST}/agent-demo:base}"

# These values are interpolated into podman templates, YAML and containerd
# config. Validate them here rather than trusting the caller's environment.
for value in "$CLUSTER" "$NETWORK" "$REGISTRY_NAME"; do
  if ! printf '%s' "$value" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9_.-]*$'; then
    echo "invalid cluster/network/container name: $value" >&2
    exit 1
  fi
done
if ! printf '%s' "$REGISTRY_HOST" | grep -Eq '^[a-z0-9]([-a-z0-9.]*[a-z0-9])?:[0-9]{1,5}$'; then
  echo "invalid REGISTRY_HOST: $REGISTRY_HOST" >&2
  exit 1
fi
if ! printf '%s' "$HOST_PORT" | grep -Eq '^[0-9]{1,5}$' || [ "$HOST_PORT" -lt 1 ] || [ "$HOST_PORT" -gt 65535 ]; then
  echo "invalid HOST_PORT: $HOST_PORT" >&2
  exit 1
fi
if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "kind cluster $CLUSTER does not exist" >&2
  exit 1
fi
if [ "$(kubectl config current-context)" != "kind-$CLUSTER" ]; then
  echo "kubectl is not on kind-$CLUSTER" >&2
  exit 1
fi
if ! podman network exists "$NETWORK"; then
  echo "podman network $NETWORK does not exist" >&2
  exit 1
fi

if ! podman container exists "$REGISTRY_NAME"; then
  podman run -d --name "$REGISTRY_NAME" --network "$NETWORK" \
    --restart=always -p "127.0.0.1:${HOST_PORT}:5000" registry:2 >/dev/null
fi
registry_image="$(podman inspect -f '{{.Config.Image}}' "$REGISTRY_NAME")"
case "$registry_image" in
  registry:2|docker.io/library/registry:2) ;;
  *)
    echo "container $REGISTRY_NAME is not the expected registry:2 image ($registry_image)" >&2
    exit 1
    ;;
esac
if [ "$(podman inspect -f '{{.State.Running}}' "$REGISTRY_NAME")" != "true" ]; then
  podman start "$REGISTRY_NAME" >/dev/null
fi
if [ "$(podman inspect -f '{{.State.Running}}' "$REGISTRY_NAME")" != "true" ]; then
  echo "registry container ${REGISTRY_NAME} is not running" >&2
  exit 1
fi
if ! podman inspect -f '{{json .NetworkSettings.Networks}}' "$REGISTRY_NAME" | grep -q "\"${NETWORK}\":"; then
  podman network connect "$NETWORK" "$REGISTRY_NAME"
fi
if ! podman port "$REGISTRY_NAME" 5000/tcp 2>/dev/null | grep -q ":${HOST_PORT}$"; then
  echo "container $REGISTRY_NAME is not published on host port $HOST_PORT" >&2
  exit 1
fi
ip="$(podman inspect -f "{{.NetworkSettings.Networks.${NETWORK}.IPAddress}}" "$REGISTRY_NAME")"
if ! printf '%s' "$ip" | grep -Eq '^([0-9]{1,3}\.){3}[0-9]{1,3}$'; then
  echo "registry has no valid IPv4 address on network ${NETWORK}: $ip" >&2
  exit 1
fi

for kind in service endpoints endpointslice; do
  if kubectl -n kube-system get "$kind" kind-registry >/dev/null 2>&1; then
    owner="$(kubectl -n kube-system get "$kind" kind-registry -o jsonpath='{.metadata.labels.app\.kubernetes\.io/managed-by}' 2>/dev/null || true)"
    if [ -n "$owner" ] && [ "$owner" != "kind-registry" ]; then
      echo "kind-registry $kind is managed by $owner" >&2
      exit 1
    fi
  fi
done

kubectl apply -f - <<EOF
apiVersion: v1
kind: Service
metadata:
  name: kind-registry
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: kind-registry
spec:
  ports:
    - name: registry
      port: 5000
      targetPort: 5000
---
apiVersion: v1
kind: Endpoints
metadata:
  name: kind-registry
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: kind-registry
subsets:
  - addresses:
      - ip: ${ip}
    ports:
      - name: registry
        port: 5000
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata:
  name: kind-registry
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: kind-registry
    kubernetes.io/service-name: kind-registry
addressType: IPv4
ports:
  - name: registry
    port: 5000
    protocol: TCP
endpoints:
  - addresses:
      - ${ip}
    conditions:
      ready: true
EOF

# Configure the mirror on every kind node, not just the control plane: Tekton
# may schedule build pods on a worker. Rewrite the host block each run so a
# changed registry IP is not left stale in containerd's config.
nodes="$(kind get nodes --name "$CLUSTER")"
if [ -z "$nodes" ]; then
  echo "kind cluster $CLUSTER has no nodes" >&2
  exit 1
fi
for node in $nodes; do
  if ! podman inspect -f '{{json .NetworkSettings.Networks}}' "$node" | grep -q "\"${NETWORK}\":"; then
    echo "kind node $node is not attached to podman network $NETWORK" >&2
    exit 1
  fi
  podman exec "$node" sh -c '
    set -eu
    host="$1"
    ip="$2"
    host_re=$(printf '%s' "$host" | sed 's/[.]/\\./g')
    sed -i "/registry.mirrors.\"${host_re}\"/,/^$/d" /etc/containerd/config.toml
    cat >> /etc/containerd/config.toml <<EOF
[plugins."io.containerd.grpc.v1.cri".registry.mirrors."${host}"]
  endpoint = ["http://${ip}:5000"]
EOF
    printf '\n' >> /etc/containerd/config.toml
  ' sh "$REGISTRY_HOST" "$ip"
  podman exec "$node" systemctl restart containerd
  sleep 5
done

# Make the demo base image available to the build pods.
if podman image exists "$BASE_IMAGE"; then
  podman tag "$BASE_IMAGE" "127.0.0.1:${HOST_PORT}/agent-demo:base"
  podman push --tls-verify=false "127.0.0.1:${HOST_PORT}/agent-demo:base" >/dev/null
else
  echo "warning: ${BASE_IMAGE} not found; push a base image before building agents" >&2
fi

echo "registry ready: ${REGISTRY_HOST} -> ${ip}:5000 (host 127.0.0.1:${HOST_PORT})"
