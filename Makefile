# Development checks for this toolkit. Requires Docker only.
SCRIPTS := dock configure-app.sh $(wildcard scripts/lib/*.sh)

.PHONY: lint shellcheck syntax compose fleet

lint: syntax shellcheck compose fleet

syntax:
	@for f in $(SCRIPTS); do bash -n "$$f" || exit 1; done
	@echo "bash -n: ok"

shellcheck:
	@docker run --rm -v "$(CURDIR):/mnt" -w /mnt koalaman/shellcheck:stable $(SCRIPTS)
	@echo "shellcheck: ok"

compose:
	@scripts/dev/check-compose.sh

# Go checks of fleet/ (watchdog + panel). The cache volume speeds up reruns.
fleet:
	@docker run --rm -v "$(CURDIR)/fleet:/src:ro" -v dock-fleet-go:/go -e GOCACHE=/go/cache -w /src golang:1.27-alpine \
		sh -c 'apk add -q --no-cache bash && test -z "$$(gofmt -l .)" && go vet ./... && go test ./...'
	@echo "fleet: ok"
