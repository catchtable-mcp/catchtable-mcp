.PHONY: up down logs login status test build

up:
	docker compose up -d --build --wait

down:
	docker compose down

logs:
	docker compose logs -f --tail=100 catchtable-mcp

login:
	python3 scripts/capture_cookie.py --url https://app.catchtable.co.kr --save-trace

status:
	@docker compose ps
	@echo "--- /healthz ---"
	@curl -sS http://127.0.0.1:8080/healthz && echo ""
	@echo "--- /readyz ---"
	@curl -sS http://127.0.0.1:8080/readyz && echo ""

test:
	go vet ./...
	go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mcp-server ./cmd/mcp-server
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mock-server ./cmd/mock-server
