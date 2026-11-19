# GOFLAGS=-p=1 keeps memory low on a shared machine; drop it if you like.
export GOFLAGS ?= -p=1
TOOLS_DIR ?= $(CURDIR)/.tools
export TOOLS_DIR
PROMTOOL := $(TOOLS_DIR)/bin/promtool

.PHONY: build test race vet lint rules tools certs gameday gameday-quick gameday-bugs runbook-check bench clean

build:            ## edge-lb, backend, loadgen, gameday into bin/
	go build -o bin/ ./cmd/...

test:             ## unit + integration tests (includes the injected-bug checks)
	go test -count=1 -timeout 10m ./...

race:             ## race detector (needs cgo)
	go test -race -count=1 -timeout 15m ./...

vet:
	go vet ./...

lint: vet         ## staticcheck + govulncheck
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
	go run golang.org/x/vuln/cmd/govulncheck@v1.7.0 ./...

tools:            ## download Prometheus + Alertmanager release binaries (checksummed) into $(TOOLS_DIR)
	scripts/fetch-tools.sh

rules: tools      ## promtool check + unit tests of the alert rules
	$(PROMTOOL) check rules deploy/prometheus/rules.yml
	$(PROMTOOL) check config deploy/prometheus/prometheus.yml
	$(PROMTOOL) test rules deploy/prometheus/rules_test.yml
	$(TOOLS_DIR)/bin/amtool check-config deploy/alertmanager/alertmanager.yml

certs:            ## self-signed CA + leaf for app.edge.test in certs/
	scripts/gen-certs.sh certs 90

gameday: build tools   ## every fault scenario (~25 min); rewrites gameday/results and the README table
	bin/gameday -readme README.md

gameday-quick: build tools  ## two scenarios, 30 s warm-up (what CI runs)
	bin/gameday -scenarios backend-kill,bad-config -warmup 30s -out gameday/results-quick

gameday-bugs: build tools   ## re-run scenarios with the matching bug injected: each must FAIL
	bin/gameday -bugs never-readmit -scenarios backend-5xx || true
	bin/gameday -bugs no-health-gate -scenarios bad-config || true
	bin/gameday -bugs no-per-ip-limit -scenarios fd-exhaustion || true

runbook-check: build tools  ## run every sh block in docs/runbooks against a live stack
	bin/gameday -runbook-check

bench: build      ## edge-lb vs HAProxy vs nginx (see bench/README.md)
	bench/run.sh

clean:
	rm -rf bin gameday/results-quick
