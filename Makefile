# incident-copilot developer and demo-environment targets.
# Run `make help` for the list.

include deploy/versions.env

SHELL       := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# Every kubectl and helm call pins the context of the cluster it targets.
TARGET_KUBECTL := kubectl --context kind-$(TARGET_CLUSTER)
TARGET_HELM    := helm --kube-context kind-$(TARGET_CLUSTER)
CP_KUBECTL     := kubectl --context kind-$(CONTROL_PLANE_CLUSTER)

COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DIRTY   := $(shell git diff --quiet HEAD -- 2>/dev/null || echo -dirty)
VERSION ?= $(COMMIT)$(DIRTY)
IMAGE   := demo-svc:$(VERSION)
CP_IMAGE := incident-copilot:$(VERSION)

# Setting up grafana during make observability (0 disables it)
GRAFANA ?= 1
# The bearer token ic-target's Alertmanager sends and the Control plane
# accepts. Local demo only: set your own to override, for both make observability
# and make control-plane.
IC_ALERTMANAGER_TOKEN ?= demo-alertmanager-token
# The static token the Sensor in ic-target presents and the Control plane
# accepts for Location ic-target. Local demo only: set your own to override, for
# both make sensor and make control-plane.
IC_SENSOR_TOKEN ?= demo-sensor-token
OBS_DIR := deploy/observability
# faultctl pins every kubectl call to ic-target's context.
FAULTCTL := go run ./cmd/faultctl --context kind-$(TARGET_CLUSTER)

##@ Development

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"} /^##@/ {printf "\n%s\n", substr($$0, 5)} /^[a-zA-Z0-9_-]+:.*##/ {printf "  %-14s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Compile all Go packages and binaries
	go build ./...

.PHONY: test
test: ## Run unit tests
	go test ./...

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: lint
lint: ## Run golangci-lint (config in .golangci.yml)
	@command -v golangci-lint >/dev/null || { echo "missing: golangci-lint $(GOLANGCI_LINT_VERSION) (go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION))"; exit 1; }
	@lv=v$$(golangci-lint version --short); \
	[ "$$lv" = "$(GOLANGCI_LINT_VERSION)" ] || echo "warning: golangci-lint $$lv, pinned $(GOLANGCI_LINT_VERSION)"
	golangci-lint run ./...

.PHONY: redact-rules
redact-rules: ## Regenerate internal/redact/rules_gen.go from betterleaks $(BETTERLEAKS_VERSION) (pinned in deploy/versions.env)
	go -C internal/redact/gen run . -version $(BETTERLEAKS_VERSION) -commit $(BETTERLEAKS_COMMIT) -out ../rules_gen.go
	go test ./internal/redact

.PHONY: tools
tools: ## Check that required tools are installed
	@ok=1; \
	for t in docker kind kubectl helm go; do \
	  command -v $$t >/dev/null || { echo "missing: $$t (macOS: brew install $$t; Linux: see docs/development.md Prerequisites)"; ok=0; }; \
	done; \
	[ $$ok = 1 ] || exit 1; \
	docker info >/dev/null 2>&1 || { echo "docker daemon is not running"; exit 1; }; \
	kv=$$(kind version | awk '{print $$2}'); \
	[ "$$kv" = "$(KIND_VERSION)" ] || echo "warning: kind $$kv, pinned $(KIND_VERSION)"; \
	hv=$$(helm version --short | sed -E 's/^v([0-9]+).*/\1/'); \
	[ "$$hv" -ge "$(HELM_MIN_MAJOR)" ] || { echo "helm major $$hv < $(HELM_MIN_MAJOR)"; exit 1; }; \
	gv=$$(go env GOVERSION | sed 's/^go//'); \
	printf '%s\n%s\n' "$(GO_MIN_VERSION)" "$$gv" | sort -V -C || { echo "go $$gv < $(GO_MIN_VERSION)"; exit 1; }; \
	if command -v k9s >/dev/null; then \
	  k9v=$$(k9s version -s | awk '/^Version/ {print $$2}'); \
	  printf '%s\n%s\n' "$(K9S_MIN_VERSION)" "$$k9v" | sort -V -C || echo "warning: k9s $$k9v < $(K9S_MIN_VERSION)"; \
	else \
	  echo "optional: k9s not found, needed only for make k9s (macOS: brew install k9s; Linux: see docs/development.md Prerequisites)"; \
	fi; \
	echo "tools ok (go $$gv, kind $$kv, helm $$(helm version --short))"

##@ Migrations

# The database make migration and make migrate work on: state (the store) or
# tickets (the demo's local tickets); its local file; and the branch whose
# migrations count as merged.
SCHEMA ?= state
DB     ?= build/dev/$(SCHEMA).db
BASE   ?= origin/master

.PHONY: migration
migration: ## Write the next numbered migration (NAME=add_thing, KIND=go for a Go data migration, SCHEMA=state|tickets)
	@[ -n "$(NAME)" ] || { echo "usage: make migration NAME=<snake_name> [KIND=sql|go] [SCHEMA=state|tickets]"; exit 1; }
	go run ./cmd/migrate -schema $(SCHEMA) create $(NAME) $(KIND)

.PHONY: migrate
migrate: ## Run a migration command on a local file (CMD=status|up|down|redo, SCHEMA=state|tickets, DB=build/dev/<schema>.db)
	go run ./cmd/migrate -schema $(SCHEMA) -db $(DB) $(or $(CMD),status)

.PHONY: check-migrations
check-migrations: ## Fail if a migration merged on BASE (origin/master) was edited, renamed, or deleted
	@changed=$$(git diff --name-status --find-renames --diff-filter=MDR $(BASE)...HEAD -- ':(glob)internal/**/migrations/[0-9]*'); \
	[ -z "$$changed" ] || { echo "merged migrations never change; add a new migration instead:"; echo "$$changed"; exit 1; }; \
	echo "merged migrations unchanged since $(BASE)"

.PHONY: check-libc
check-libc: ## Fail if go.mod's modernc.org/libc is not the version modernc.org/sqlite pins
	@sqlite=$$(go list -m -f '{{.Path}}@{{.Version}}' modernc.org/sqlite); \
	want=$$(go mod graph | awk -v s="$$sqlite" '$$1 == s && $$2 ~ /^modernc\.org\/libc@/ {print $$2}'); \
	have=$$(go list -m -f '{{.Path}}@{{.Version}}' modernc.org/libc); \
	[ -n "$$want" ] && [ "$$want" = "$$have" ] || { echo "go.mod has $$have, but $$sqlite pins $$want"; exit 1; }; \
	echo "$$have matches $$sqlite"

##@ Demo environment

.PHONY: demo
demo: ## Run the whole demo: check prerequisites, set up both clusters, roll out a fault (F=<scenario>, default crash-loop), follow it to an RCA
	@bash cmd/demo/bootstrap.sh $(if $(F),-fault $(F))

.PHONY: cluster
cluster: kind-clusters ## Create the ic-target and ic-control-plane kind clusters and install the observability stack (idempotent)
	$(MAKE) observability

.PHONY: kind-clusters
kind-clusters: tools ## Create the ic-target and ic-control-plane kind clusters, reusing existing ones
	@for c in $(TARGET_CLUSTER):target $(CONTROL_PLANE_CLUSTER):control-plane; do \
	  name=$${c%%:*}; \
	  if kind get clusters 2>/dev/null | grep -qx "$$name"; then \
	    echo "cluster $$name already exists"; \
	  else \
	    kind create cluster --name "$$name" --config deploy/kind/$${c#*:}.yaml \
	      --image $(KIND_NODE_IMAGE) --wait 120s; \
	  fi; \
	done

.PHONY: observability
observability: ## Install or upgrade Prometheus, Alertmanager, Loki, and Alloy in ic-target
	helm repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update >/dev/null
	helm repo add grafana https://grafana.github.io/helm-charts --force-update >/dev/null
	helm repo update prometheus-community grafana >/dev/null
	$(TARGET_KUBECTL) create namespace monitoring --dry-run=client -o yaml | $(TARGET_KUBECTL) apply -f -
	$(TARGET_KUBECTL) -n monitoring create secret generic incident-copilot-webhook \
	  --from-literal=token='$(IC_ALERTMANAGER_TOKEN)' --dry-run=client -o yaml | $(TARGET_KUBECTL) apply -f -
	$(TARGET_HELM) upgrade --install kps prometheus-community/kube-prometheus-stack \
	  --version $(KPS_CHART_VERSION) -n monitoring --create-namespace \
	  -f $(OBS_DIR)/kube-prometheus-stack.yaml \
	  $(if $(filter 1,$(GRAFANA)),--set grafana.enabled=true) \
	  --wait --timeout 10m
	$(TARGET_KUBECTL) apply -f $(OBS_DIR)/alerts.yaml
	$(TARGET_HELM) upgrade --install loki grafana/loki \
	  --version $(LOKI_CHART_VERSION) -n logging --create-namespace \
	  -f $(OBS_DIR)/loki.yaml --wait --timeout 10m
	$(TARGET_HELM) upgrade --install alloy grafana/alloy \
	  --version $(ALLOY_CHART_VERSION) -n logging \
	  -f $(OBS_DIR)/alloy.yaml --wait --timeout 5m

.PHONY: image
image: ## Build the demo-svc image and load it into ic-target
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE) .
	kind load docker-image $(IMAGE) --name $(TARGET_CLUSTER)

.PHONY: deploy
deploy: image ## Deploy the demo workload (orders, inventory, loadgen) into ic-target and wait for rollout
	@mkdir -p build/deploy
	@printf '%s\n' \
	  'apiVersion: kustomize.config.k8s.io/v1beta1' \
	  'kind: Kustomization' \
	  'resources: [../../deploy/demo]' \
	  'images: [{name: demo-svc, newName: demo-svc, newTag: "$(VERSION)"}]' \
	  'patches:' \
	  '  - target: {kind: Deployment}' \
	  '    patch: |-' \
	  '      {apiVersion: apps/v1, kind: Deployment, metadata: {name: any, annotations: {' \
	  '        kubernetes.io/change-cause: "deploy demo-svc $(VERSION)",' \
	  '        app.kubernetes.io/version: "$(VERSION)",' \
	  '        incident-copilot.dev/commit: "$(COMMIT)"}}}' \
	  > build/deploy/kustomization.yaml
	$(TARGET_KUBECTL) apply -k build/deploy
	@for d in inventory orders loadgen; do \
	  $(TARGET_KUBECTL) -n demo rollout status deploy/$$d --timeout 180s; \
	done

.PHONY: fault
fault: ## Roll out a fault scenario to the demo in ic-target (F=<scenario>; no F lists them)
	@[ -n "$(F)" ] || { $(FAULTCTL) list; echo "usage: make fault F=<scenario>"; exit 1; }
	$(FAULTCTL) inject $(F)

.PHONY: clear
clear: ## Restore the demo's baseline in ic-target and wait until all pods are Ready and no alerts fire
	$(FAULTCTL) clear

.PHONY: control-plane
control-plane: ## Build incident-copilot, load it into ic-control-plane, and deploy the Control plane with Secrets from .env.demo
	docker build --build-arg BIN=incident-copilot --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(CP_IMAGE) .
	kind load docker-image $(CP_IMAGE) --name $(CONTROL_PLANE_CLUSTER)
	@rm -rf build/control-plane && mkdir -p build/control-plane
	@# IC_ALERTMANAGER_TOKEN and IC_LOCATIONS come from the Makefile, so they match ic-target's.
	@# kustomize keeps quotes in an env file's values, so a quoted value loses them here.
	@# Empty and "..." placeholder values count as unset, as in bootstrap.sh and demorun.ReadEnvFile.
	@if [ -f .env.demo ]; then grep -vE '^(IC_ALERTMANAGER_TOKEN|IC_LOCATIONS)=' .env.demo | sed -E 's/^([A-Za-z_][A-Za-z0-9_]*)="(.*)"$$/\1=\2/' | grep -vE '^[A-Za-z_][A-Za-z0-9_]*=(.*\.\.\.)?$$' > build/control-plane/.env.demo || true; \
	else echo "no .env.demo: the Control plane starts with the local ticketing adapter and investigates nothing"; touch build/control-plane/.env.demo; fi
	@printf '%s\n' \
	  'apiVersion: kustomize.config.k8s.io/v1beta1' \
	  'kind: Kustomization' \
	  'resources: [../../deploy/control-plane]' \
	  'images: [{name: incident-copilot, newName: incident-copilot, newTag: "$(VERSION)"}]' \
	  'secretGenerator:' \
	  '  - name: incident-copilot-env' \
	  '    namespace: incident-copilot' \
	  '    envs: [.env.demo]' \
	  '    literals: ["IC_ALERTMANAGER_TOKEN=$(IC_ALERTMANAGER_TOKEN)", "IC_LOCATIONS=$(TARGET_CLUSTER):demo:$(IC_SENSOR_TOKEN)"]' \
	  > build/control-plane/kustomization.yaml
	$(CP_KUBECTL) apply -k build/control-plane
	$(CP_KUBECTL) -n incident-copilot rollout status deploy/control-plane --timeout 180s

.PHONY: sensor
sensor: ## Build incident-copilot, load it into ic-target, and deploy the Sensor, which dials out to the Control plane
	docker build --build-arg BIN=incident-copilot --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(CP_IMAGE) .
	kind load docker-image $(CP_IMAGE) --name $(TARGET_CLUSTER)
	@rm -rf build/sensor && mkdir -p build/sensor
	@printf '%s\n' \
	  'apiVersion: kustomize.config.k8s.io/v1beta1' \
	  'kind: Kustomization' \
	  'resources: [../../deploy/sensor]' \
	  'images: [{name: incident-copilot, newName: incident-copilot, newTag: "$(VERSION)"}]' \
	  'secretGenerator:' \
	  '  - name: incident-copilot-sensor' \
	  '    namespace: incident-copilot' \
	  '    literals: ["IC_SENSOR_TOKEN=$(IC_SENSOR_TOKEN)"]' \
	  > build/sensor/kustomization.yaml
	$(TARGET_KUBECTL) apply -k build/sensor
	$(TARGET_KUBECTL) -n incident-copilot rollout status deploy/sensor --timeout 180s

.PHONY: executor
executor: ## Build incident-copilot, load it into ic-target, and deploy the Executor, which dials out to the Control plane and advertises its Actions
	docker build --build-arg BIN=incident-copilot --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(CP_IMAGE) .
	kind load docker-image $(CP_IMAGE) --name $(TARGET_CLUSTER)
	@rm -rf build/executor && mkdir -p build/executor
	@# The link stand-in authenticates a Location, not a role: the Executor presents the Sensor's token.
	@printf '%s\n' \
	  'apiVersion: kustomize.config.k8s.io/v1beta1' \
	  'kind: Kustomization' \
	  'resources: [../../deploy/executor]' \
	  'images: [{name: incident-copilot, newName: incident-copilot, newTag: "$(VERSION)"}]' \
	  'secretGenerator:' \
	  '  - name: incident-copilot-executor' \
	  '    namespace: incident-copilot' \
	  '    literals: ["IC_EXECUTOR_TOKEN=$(IC_SENSOR_TOKEN)"]' \
	  > build/executor/kustomization.yaml
	$(TARGET_KUBECTL) apply -k build/executor
	$(TARGET_KUBECTL) -n incident-copilot rollout status deploy/executor --timeout 180s

.PHONY: status
status: ## Show pods in ic-target (demo, monitoring, logging, incident-copilot) and ic-control-plane (incident-copilot)
	@echo "== $(TARGET_CLUSTER)"
	$(TARGET_KUBECTL) get pods -n demo -o wide
	$(TARGET_KUBECTL) get pods -n monitoring
	$(TARGET_KUBECTL) get pods -n logging
	$(TARGET_KUBECTL) get pods -n incident-copilot
	@echo "== $(CONTROL_PLANE_CLUSTER)"
	$(CP_KUBECTL) get pods -n incident-copilot

.PHONY: port-forward
port-forward: ## Forward ic-target's Prometheus :9090, Alertmanager :9093, Loki API :3100, Grafana :3000 if enabled (Ctrl-C to stop)
	@trap 'kill 0' INT TERM EXIT; \
	$(TARGET_KUBECTL) -n monitoring port-forward svc/kps-prometheus 9090:9090 & \
	$(TARGET_KUBECTL) -n monitoring port-forward svc/kps-alertmanager 9093:9093 & \
	$(TARGET_KUBECTL) -n logging port-forward svc/loki 3100:3100 & \
	if $(TARGET_KUBECTL) -n monitoring get svc kps-grafana >/dev/null 2>&1; then \
	  $(TARGET_KUBECTL) -n monitoring port-forward svc/kps-grafana 3000:80 & \
	  echo "Grafana: http://localhost:3000/explore (Loki and Prometheus datasources)"; \
	else \
	  echo "Grafana is off. Enable it with: make observability GRAFANA=1"; \
	fi; \
	wait

# Which cluster make k9s opens: target (ic-target) or cp (ic-control-plane).
CLUSTER ?= target

.PHONY: k9s
k9s: ## Open k9s on a cluster (CLUSTER=target, the default, or CLUSTER=cp)
	@command -v k9s >/dev/null || { echo "missing: k9s (macOS: brew install k9s; Linux: see docs/development.md Prerequisites)"; exit 1; }
	@case "$(CLUSTER)" in \
	  target) exec k9s --context kind-$(TARGET_CLUSTER) ;; \
	  cp)     exec k9s --context kind-$(CONTROL_PLANE_CLUSTER) ;; \
	  *)      echo "unknown CLUSTER=$(CLUSTER): use target or cp"; exit 1 ;; \
	esac

.PHONY: down
down: ## Delete both kind clusters
	kind delete cluster --name $(TARGET_CLUSTER)
	kind delete cluster --name $(CONTROL_PLANE_CLUSTER)
	rm -rf build
