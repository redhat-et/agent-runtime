GO ?= go
ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
API := $(ROOT)/api
UI := $(ROOT)/ui
BIN := $(API)/bin/linux

.PHONY: all build test vet check ui-check images api-image ui-image demo-image \
	kind-load registry tekton oauth oauth-secret deploy up down clean

all: build

## build: cross-compile the three binaries for linux/amd64
build:
	mkdir -p $(BIN)
	cd $(API) && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags='-s -w' -o bin/linux/apiserver ./cmd/apiserver
	cd $(API) && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags='-s -w' -o bin/linux/controller ./cmd/controller
	cd $(API) && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags='-s -w' -o bin/linux/agentdemo ./cmd/agentdemo

## test: run unit tests
test:
	cd $(API) && $(GO) test ./...

## vet: static checks
vet:
	cd $(API) && $(GO) vet ./...

## ui-check: syntax-check the static console
ui-check:
	node --check $(UI)/app.js

## check: everything CI runs for a pull request
check: vet test ui-check

## images: build the API, demo and console images from prebuilt binaries
images: build
	podman build -f $(API)/Containerfile.api -t localhost/agent-runtime-api:dev $(API)
	podman build -f $(API)/Containerfile.demo -t localhost/agent-demo:dev $(API)
	podman build -f $(UI)/Containerfile -t localhost/agent-runtime-ui:dev $(UI)

## api-image: build only the API/controller image
api-image: build
	podman build -f $(API)/Containerfile.api -t localhost/agent-runtime-api:dev $(API)

## demo-image: build only the demo agent image
demo-image: build
	podman build -f $(API)/Containerfile.demo -t localhost/agent-demo:dev $(API)

## ui-image: build only the static console image
ui-image:
	podman build -f $(UI)/Containerfile -t localhost/agent-runtime-ui:dev $(UI)

## kind-load: load all three images into the kind cluster
kind-load:
	KIND_EXPERIMENTAL_PROVIDER=podman kind load docker-image localhost/agent-runtime-api:dev --name agent-runtime
	KIND_EXPERIMENTAL_PROVIDER=podman kind load docker-image localhost/agent-demo:dev --name agent-runtime
	KIND_EXPERIMENTAL_PROVIDER=podman kind load docker-image localhost/agent-runtime-ui:dev --name agent-runtime

## registry: start the local registry and publish the demo base image
registry:
	$(ROOT)/hack/kind-registry.sh

## tekton: install the build Tasks and Pipeline into the project namespace
tekton:
	kubectl apply -k $(ROOT)/deploy/tekton

## oauth: enable GitHub login for kind (run hack/oauth-secret.sh first)
oauth:
	kubectl apply -k $(ROOT)/deploy/oauth

## oauth-secret: create/update the GitHub OAuth secret and org config
oauth-secret:
	$(ROOT)/hack/oauth-secret.sh

## deploy: apply the manifests to the current kubectl context
deploy:
	# CRDs first: kustomize resolves instance kinds during the same apply.
	kubectl apply -f $(ROOT)/deploy/base/crd.yaml -f $(ROOT)/deploy/base/agenttemplates-crd.yaml -f $(ROOT)/deploy/base/policies-crd.yaml
	kubectl wait --for=condition=Established --timeout=60s \
		crd/agents.agents.openshell.io \
		crd/agenttemplates.agents.openshell.io \
		crd/sandboxpolicies.agents.openshell.io
	kubectl apply -k $(ROOT)/deploy/kind
	kubectl apply -k $(ROOT)/deploy/tekton

## up: create a kind cluster, build images, and deploy
up:
	$(ROOT)/hack/up.sh

## down: delete the kind cluster
down:
	$(ROOT)/hack/down.sh

clean:
	rm -rf $(API)/bin
