.PHONY: build test fmt vet render-k8s render-openshift helm-lint containers

COMPONENTS := intake admission-controller orchestrator worker release-manager relay verifier migrator model-mailbox artifact-builder build-controller deployer browser-verifier flow-console

build:
	go build ./...

test:
	go test ./...

fmt:
	gofmt -w $$(find . -name '*.go' -not -path './.git/*')

vet:
	go vet ./...

# Kustomize overlays render cleanly (no live cluster required).
render-k8s:
	kustomize build deploy/kustomize/overlays/development >/dev/null
	kustomize build deploy/kustomize/overlays/production >/dev/null

render-openshift:
	kustomize build deploy/kustomize/overlays/openshift >/dev/null

helm-lint:
	helm lint deploy/helm/ai-sdlc-k8s-runtime
	helm template deploy/helm/ai-sdlc-k8s-runtime >/dev/null

# SCC_ENGINE_PIN overrides the sc-agent-cli ref the worker image bakes
# in (components/worker/Containerfile ARG; default = the pinned ref that
# mirrors the contract `engine.pin` runtime default, issues #117/#356).
# Feed it the resolved contract pin: `make containers SCC_ENGINE_PIN=<sha-or-tag>`.
# The model mailbox's tool-surface check mirrors only the default revision
# (docs/architecture/tekton-task-integration.md), so another pin warns.
SCC_REVIEWED_PIN := $(shell sed -n 's/^ARG SCC_ENGINE_PIN=//p' components/worker/Containerfile)
containers:
	@if [ -n "$(SCC_ENGINE_PIN)" ] && [ "$(SCC_ENGINE_PIN)" != "$(SCC_REVIEWED_PIN)" ]; then \
		echo "warning: SCC_ENGINE_PIN=$(SCC_ENGINE_PIN) is not the reviewed $(SCC_REVIEWED_PIN): the mailbox tool-surface check mirrors only the reviewed revision" >&2; \
	fi
	@for component in $(COMPONENTS); do \
		podman build -f components/$$component/Containerfile \
			$(SCC_ENGINE_PIN:%=--build-arg SCC_ENGINE_PIN=%) \
			-t localhost/ai-sdlc-$$component:dev . || exit 1; \
	done
