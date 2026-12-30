GO ?= go
COMPOSE_ALL = docker compose -f docker-compose.yml -f docker-compose.knowledge.yml --profile knowledge
KNOWLEDGE_CLI = services/knowledge-bootstrap/.venv/bin/knowledge-bootstrap

.PHONY: run test test-unit test-integration test-docker fmt-check vet verify build \
	up down logs check-config books-ingest books-ingest-dir books-list books-search \
	docker-up docker-down docker-logs migrate-up migrate-down migrate-version seed-dev-user demo eval

run:
	$(GO) run ./cmd/api

test: test-unit

test-unit:
	@echo "==> unit tests (-short -race; dependency-backed integration tests are excluded)"
	$(GO) test -short -race ./...

test-integration:
	@echo "==> mandatory dependency-backed integration tests (verbose; skips are failures)"
	bash ./scripts/test-integration.sh

test-docker:
	bash ./scripts/test-docker.sh

fmt-check:
	@files="$$(gofmt -l .)"; if [ -n "$$files" ]; then echo "gofmt required for:"; echo "$$files"; exit 1; fi

vet:
	$(GO) vet ./...

verify: fmt-check vet test-unit test-integration

build:
	$(GO) build -o bin/api ./cmd/api

# Everyday stack management (uses the single root .env)
up:
	$(COMPOSE_ALL) up -d --build --wait

down:
	$(COMPOSE_ALL) down --remove-orphans

logs:
	$(COMPOSE_ALL) logs -f api knowledge

check-config:
	python3 ./scripts/check-config.py

# Common knowledge book management shortcuts (auto-loads root .env)
books-ingest:
	@test -n "$(FILE)" || (echo "Usage: make books-ingest FILE=/path/to/book.epub" >&2; exit 2)
	@bash -c 'set -a && source .env && set +a && $(KNOWLEDGE_CLI) ingest "$(FILE)" --wait'

books-ingest-dir:
	@test -n "$(DIR)" || (echo "Usage: make books-ingest-dir DIR=/path/to/books" >&2; exit 2)
	@bash -c 'set -a && source .env && set +a && $(KNOWLEDGE_CLI) ingest-dir "$(DIR)" --wait'

books-list:
	@bash -c 'set -a && source .env && set +a && $(KNOWLEDGE_CLI) list'

books-search:
	@test -n "$(Q)" || (echo "Usage: make books-search Q=\"your question\"" >&2; exit 2)
	@bash -c 'set -a && source .env && set +a && $(KNOWLEDGE_CLI) search "$(Q)"'

# Legacy gateway-only compose targets
docker-up:
	docker compose up --build

docker-down:
	docker compose down --remove-orphans

docker-logs:
	docker compose logs -f api

migrate-up:
	$(GO) run ./cmd/migrate up

migrate-down:
	$(GO) run ./cmd/migrate down 1

migrate-version:
	$(GO) run ./cmd/migrate version

seed-dev-user:
	$(GO) run ./cmd/devseed

demo:
	$(GO) run ./cmd/demo

eval:
	$(GO) run ./cmd/eval
