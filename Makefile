# Everything runs in Docker; only Docker (with Compose) is needed.
#   make up            start PostgreSQL and the API on http://localhost:8080
#   make seed-sample   load the small hand-checked sample (8 trips)
#   make test          run the automated correctness tests
#   make seed-large    load a large dataset (TRIPS=300000 by default; about 1-3 minutes)
#   make explain       show how PostgreSQL runs the searches on the busiest route
#   make load          run the load test (USERS=50 DURATION=30s by default)
#   make down          stop everything (data is kept)
#   make reset         stop everything and delete all data

TRIPS    ?= 300000
USERS    ?= 50
DURATION ?= 30s
PSQL      = docker compose exec -T db psql -U postgres -d trips -v ON_ERROR_STOP=1

.PHONY: up down reset logs seed-sample seed-large explain test load psql

up:
	docker compose up -d --build --wait db api
	@echo "API ready on http://localhost:8080"

down:
	docker compose down

reset:
	docker compose down -v

logs:
	docker compose logs -f api

seed-sample:
	$(PSQL) -f /sql/02_seed_sample.sql
	@echo "Try: curl 'http://localhost:8080/search?origin=Delhi&destination=Mumbai&date=2026-12-20'"

seed-large:
	$(PSQL) -v trips=$(TRIPS) -f /sql/03_seed_large.sql

explain:
	$(PSQL) -f /sql/04_explain.sql

test:
	docker compose run --rm tests

load:
	docker compose run --rm loadtest -c $(USERS) -d $(DURATION)

psql:
	docker compose exec db psql -U postgres -d trips
