#!/usr/bin/env bash
# Delete the kind cluster created by up.sh.
set -euo pipefail
export KIND_EXPERIMENTAL_PROVIDER=podman
kind delete cluster --name agent-runtime
