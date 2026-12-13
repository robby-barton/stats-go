.PHONY: format refresh-module download-modules modules clean migrate updater ranker test test-integration test-smoke test-all

format:
	@go fmt ./...

migrate:
	@go run ./cmd/migrate

updater:
	@go run ./cmd/updater ${OPTS}

ranker:
	@go run ./cmd/ranker ${OPTS}

refresh-modules: download-modules modules
	@go get -u ./...
	@go mod tidy

download-modules:
	@go get -u ./...

modules:
	@go mod tidy

clean:
	@rm -rf migrate updater ranker > /dev/null 2>&1
	@rm -rf ranking team teams.json availRanks.json latest.json gameCount.json > /dev/null 2>&1

test:
	@go test ./...

# Runs the integration-tagged tests against a disposable PostgreSQL 16
# container (Docker required); the same bootstrap runs in CI.
test-integration:
	@scripts/test-integration.sh

# Full Compose smoke test: real image, disposable PostgreSQL, graceful shutdown.
test-smoke:
	@bash scripts/compose-smoke.sh

test-all: test test-integration test-smoke

lint:
	@golangci-lint run --config=.golangci.yml ./cmd/... ./internal/...

local-deploy:
	docker compose up --detach --build --force-recreate updater
