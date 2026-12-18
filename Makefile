.PHONY: up down restart start stop logs db-init db-start db-stop login watch-held solve-captcha status test build

LOCAL_PGDATA := .local/pgdata
LOCAL_PGLOG := .local/postgres.log
RUN_DIR := .run
APP_PID := $(RUN_DIR)/mcp-server.pid
APP_LOG := $(RUN_DIR)/mcp-server.log
PGHOST ?= 127.0.0.1
PGPORT ?= 5432
PGUSER ?= sniper
PGDATABASE ?= catchtable_sniper

up: db-init
	@$(MAKE) --no-print-directory restart

restart: stop
	@$(MAKE) --no-print-directory build
	@$(MAKE) --no-print-directory start

start:
	@mkdir -p $(RUN_DIR)
	@if [ -f $(APP_PID) ] && kill -0 $$(cat $(APP_PID)) 2>/dev/null; then \
		echo "catchtable-mcp already running (pid $$(cat $(APP_PID)))"; \
	else \
		(./bin/mcp-server >> $(APP_LOG) 2>&1 & echo $$! > $(APP_PID)); \
		for i in $$(seq 1 50); do \
			curl -sf http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; \
			sleep 0.2; \
		done; \
		if ! curl -sf http://127.0.0.1:8080/healthz >/dev/null 2>&1; then \
			echo "catchtable-mcp failed to start. Recent log:"; \
			tail -n 40 $(APP_LOG) || true; \
			exit 1; \
		fi; \
		echo "catchtable-mcp started (pid $$(cat $(APP_PID)))"; \
	fi

stop:
	@if [ -f $(APP_PID) ]; then \
		pid=$$(cat $(APP_PID)); \
		if kill -0 $$pid 2>/dev/null; then \
			kill $$pid; \
			for i in $$(seq 1 50); do kill -0 $$pid 2>/dev/null || break; sleep 0.1; done; \
			kill -9 $$pid 2>/dev/null || true; \
		fi; \
		rm -f $(APP_PID); \
	fi

db-init:
	@if [ ! -f $(LOCAL_PGDATA)/PG_VERSION ]; then \
		mkdir -p .local; \
		initdb -D $(LOCAL_PGDATA) -U $(PGUSER) -A trust --encoding=UTF8 --locale=C >/dev/null; \
	fi
	@if ! pg_isready -h $(PGHOST) -p $(PGPORT) >/dev/null 2>&1; then \
		pg_ctl -D $(LOCAL_PGDATA) -l $(LOCAL_PGLOG) -o "-p $(PGPORT) -k /tmp" start >/dev/null; \
	fi
	@for i in $$(seq 1 50); do pg_isready -h $(PGHOST) -p $(PGPORT) >/dev/null 2>&1 && break; sleep 0.2; done; \
	if ! pg_isready -h $(PGHOST) -p $(PGPORT) >/dev/null 2>&1; then \
		echo "postgres failed to start. Log:"; tail -n 40 $(LOCAL_PGLOG) || true; exit 1; \
	fi
	@psql -h $(PGHOST) -p $(PGPORT) -U $(PGUSER) -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname='$(PGDATABASE)'" | grep -q 1 || \
		createdb -h $(PGHOST) -p $(PGPORT) -U $(PGUSER) $(PGDATABASE)

db-start: db-init

db-stop:
	@if [ -f $(LOCAL_PGDATA)/postmaster.pid ]; then \
		pg_ctl -D $(LOCAL_PGDATA) stop -m fast >/dev/null 2>&1 || true; \
	fi

down: stop db-stop

logs:
	@tail -f $(APP_LOG)

login:
	python3 scripts/capture_cookie.py --url https://app.catchtable.co.kr --save-trace

watch-held:
	python3 scripts/open_held_browser.py

solve-captcha:
	python3 scripts/solve_turnstile.py --apply --restart

status:
	@if [ -f $(APP_PID) ] && kill -0 $$(cat $(APP_PID)) 2>/dev/null; then \
		echo "catchtable-mcp: running (pid $$(cat $(APP_PID)))"; \
	else \
		echo "catchtable-mcp: stopped"; \
	fi
	@pg_isready -h $(PGHOST) -p $(PGPORT) >/dev/null 2>&1 && echo "postgres: ready" || echo "postgres: stopped"
	@echo "--- /healthz ---"
	@curl -sS http://127.0.0.1:8080/healthz 2>/dev/null || true; echo ""
	@echo "--- /readyz ---"
	@curl -sS http://127.0.0.1:8080/readyz 2>/dev/null || true; echo ""

test:
	go vet ./...
	go test -race ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mcp-server ./cmd/mcp-server
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mock-server ./cmd/mock-server
