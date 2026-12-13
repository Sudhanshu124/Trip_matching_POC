# Trip matching proof of concept

A small, runnable version of the multi-stop trip matching design: PostgreSQL
with the agreed schema, a Go HTTP API for search and join requests, automated
correctness tests, and a load tester that reports speed under many
simultaneous users.

It proves three things on your own machine:

1. **The matching rules are right.** Exact, overlap and convergence in all three
   search modes, one result per trip, direction checks, capacity limits.
2. **Search stays fast on a large dataset.** 300,000 trips and 2.85 million stops,
   including an extremely busy route.
3. **Searching and joining work together under load.** Many users at once, with no errors.

**Contents:** [Architecture](#architecture) · [Why this design](#why-this-design) ·
[Requirements](#requirements) · [Quick start](#quick-start) · [Browser console](#browser-console) ·
[API](#api) · [Results](#results-we-measured) · [Project layout](#project-layout)

## Architecture

All matching rules live in PostgreSQL, as indexed lookups on each trip's ordered
stops. A thin, stateless Go API sits in front. The same database enforces route
validity and seat limits, so search and joining can never disagree.

```mermaid
flowchart LR
    subgraph clients["Clients"]
        UI["Browser console<br/>web/index.html at /"]
        CURL["curl / future apps"]
        LT["Load tester<br/>cmd/loadtest"]
        TST["Correctness tests<br/>go test"]
    end

    subgraph api["Go API :8080 (stateless)"]
        R["server.go<br/>routes + input checks"]
        S["search.go<br/>3 search queries"]
        T["trips.go<br/>trips + join requests"]
        P["database/sql pool (pgx)<br/>DB_MAX_CONNS = 20"]
        R --> S & T
        S & T --> P
    end

    subgraph pg["PostgreSQL 16 :5432"]
        DB[("trips database<br/>stations · trips · trip_stops · trip_join_requests<br/>partial indexes on open stops<br/>triggers + CHECK constraints")]
        TDB[("trips_test database")]
    end

    UI -- "HTTP / JSON" --> R
    CURL -- "HTTP / JSON" --> R
    LT -- "HTTP / JSON" --> R
    P -- SQL --> DB
    TST -- "app code against a real DB" --> TDB
```

Everything except the browser runs from one `docker-compose.yml`: `db`, `api`,
and the `tests` and `loadtest` tool containers.

### The matching rule: stop A comes before stop B

A trip is stored as its stops, numbered 1 to N, each with its own dates. Search
never walks a graph or expands every pair of stops. "Trip passes A then B" just
means "the trip has a stop at A whose number is lower than a stop at B".

```
Traveller searches Delhi → Mumbai on 20 Dec. Sample trip 1:

 stop 1            stop 2              stop 3              stop 4
Chandigarh ──────▶ Delhi ════════════▶ Mumbai ───────────▶ Bangalore
dep 19 Dec        dep 20 Dec           arr 21 Dec          arr 23 Dec
                  ▲ join here          ▲ leave here

 ① Index lookup: open stops at Delhi departing 20 Dec   → trip 1, stop 2
 ② Same trip, stop at Mumbai with stop number > 2       → trip 1, stop 3  ✓ overlap
```

A trip going Mumbai → Delhi has Mumbai at a lower stop number than Delhi, so step ② rejects it.

| Match type (best first) | Meaning | Sample data |
|---|---|---|
| **Exact** | The trip starts at your origin and ends at your destination | Trip 2: Delhi → Mumbai |
| **Overlap** | Your journey is part of a longer trip; the result says where you join and leave | Trip 1: join Delhi, leave Mumbai |
| **Convergence** | The trip arrives at your destination on your date, coming from elsewhere | Trip 3: Jaipur → Mumbai |

Each trip appears once, under its best match type. Origin-only and
destination-only searches use the same indexes with one side of the rule.

### Search flow

```mermaid
flowchart TD
    A["GET /search?origin=Delhi#amp;destination=Mumbai#amp;date=2026-12-20"] --> B{"Valid input?<br/>date required, limit 1-100"}
    B -- no --> E1["400 with a readable message"]
    B -- yes --> C["Resolve places to station IDs<br/>'Delhi' = every station in that city"]
    C --> D{"Pick mode"}
    D --> M1["origin + destination"]
    D --> M2["origin only"]
    D --> M3["destination only"]
    M1 & M2 & M3 --> Q
    subgraph Q["One SQL statement"]
        direction TB
        Q1["candidates<br/>index-only scans on (station, date), open trips only<br/>priority: 1 exact · 2 overlap · 3 convergence"]
        Q2["best<br/>DISTINCT ON (trip_id): each trip once"]
        Q3["page<br/>sort by match type, count total, LIMIT / OFFSET"]
        Q4["final<br/>titles, endpoints, join/leave stops, seats for this page only"]
        Q1 --> Q2 --> Q3 --> Q4
    end
    Q --> J["JSON: mode, total_matches, took_ms, results"]
```

### Join and accept flow

```mermaid
sequenceDiagram
    actor Traveller
    actor Host
    participant API as Go API
    participant PG as PostgreSQL

    Traveller->>API: POST /trips/1/join-requests (stops 2 → 3)
    API->>PG: INSERT, only if trip is published
    Note over PG: Unique index: one live request<br/>per traveller per trip, else 409
    API-->>Traveller: 201 pending

    Host->>API: PATCH /join-requests/7 {"status": "accepted"}
    API->>PG: UPDATE status = accepted
    Note over PG: Trigger: companions_count + 1<br/>(locks the trip row until commit)
    Note over PG: CHECK companions_count ≤ max_companions<br/>fails → 409 "trip is full"
    API-->>Host: 200 accepted, or 409 full
```

If two hosts accept the last seat at the same moment, the second waits for the
first one's row lock and then fails the check. A trip can never be overfilled.

**Hosting a trip** is one transaction. A deferred trigger checks the whole route
at commit: stops numbered 1..N, the first is the origin and the last the
destination, and dates never go backwards. A bad route gets a readable 422 and
nothing is saved. **Cancelling** a trip fires a trigger that marks its stops
closed, so they leave the search indexes immediately.

## Why this design

The problem is ordered lists of stops with dates, plus a seat count that must
never go over. A relational database with the right indexes covers both. Every
other option adds a second system, a sync process, or more storage.

1. **Correct by construction.** Route rules, one live request per traveller and
   the seat limit are database constraints. Every client gets them, including
   future apps and admin scripts, and races cannot get around them.
2. **Fast because it reads less.** Partial covering indexes on
   `(station, date)` hold only open trips' stops, so searches are index-only
   scans. Drafts and finished trips never slow search down, however many pile up.
3. **Always consistent.** Search reads the same tables that bookings write to.
   There is no search copy that can fall behind, so a cancelled or full trip is
   never shown as bookable.
4. **Few moving parts.** One database and one stateless API: easy to run, back
   up and debug. To scale, run more API copies, then use a bigger database
   server or read replicas.
5. **Proven, not assumed.** Integration tests against a real database cover
   every match type in every mode, direction, de-duplication, capacity races
   and bad routes. `make explain` confirms that searches read only indexes.

**Measured** on 300,000 trips and 2.85 million stops, with 2 CPU cores shared by
everything: 22 ms median for the busiest route, 7 ms for a typical route, and
1.2 ms for a join or accept. 50 non-stop users reached 191 operations per second
with 0 errors. Details are in [Results we measured](#results-we-measured).

### Alternatives considered

| Option | What it would give | Why not, for now |
|---|---|---|
| **PostgreSQL + stop order (chosen)** | Indexed matching, transactions and constraints in one place | Meets the speed target with no extra systems |
| Graph database | Path queries across a network | A trip is a straight list, not a network, so comparing stop numbers is enough. It would mean a second database to keep in sync with bookings. |
| Search engine (Elasticsearch / OpenSearch) | Full-text and fuzzy place search, horizontal scale | Updates arrive with a delay, so cancelled or full trips stay visible. There are no transactions for the seat limit, and it needs a pipeline to feed it. |
| Precomputed A→B route pairs | One lookup per search | A trip with N stops needs N×(N−1)/2 rows instead of N; a 10-stop trip needs 45. Every edit and cancellation rewrites them. |
| Matching in app memory | Very fast reads | Every API copy must hold all trips and stay in sync. The seat limit still needs the database, and a restart means reloading everything. |

### Known limits

- **Dates match exactly.** A search for 20 Dec does not show trips leaving on the
  21st. A ±N day search is a range scan on the same indexes.
- **Paging uses OFFSET and counts every match.** Fine at about 2,900 matches on
  the busiest route. Switch to keyset paging if people page deep into results.
- **No endpoint lists join requests** for a trip or a traveller. The indexes for
  it already exist (`join_requests_trip_idx`, `join_requests_traveller_idx`).
- **Not built yet:** see [Not in this proof of concept](#not-in-this-proof-of-concept).

## Requirements

- Docker with Compose (Docker Desktop on Mac or Windows is fine)
- `make` (optional; every target's command is listed below)
- About 3 GB free disk and 4 GB RAM for Docker

The first run downloads the PostgreSQL and Go images and the Go modules, so it
needs internet access. `go.sum` is created on that first run.

## Quick start

```sh
make up            # start PostgreSQL and the API on http://localhost:8080
make seed-sample   # load the small, hand-checked sample (8 trips)
make test          # run the correctness tests (uses a separate trips_test database)

curl 'http://localhost:8080/search?origin=Delhi&destination=Mumbai&date=2026-12-20'
```

### Browser console

Open **http://localhost:8080/** for a browser test console. In it you can:

- search, with each result's match type, route and seats shown
- host a trip with any number of stops
- view a trip, change its status and request to join
- accept, decline or withdraw join requests
- see a log of every API call, with its status and timing

It is a single file, `web/index.html`, embedded in the API binary, so it has the
same origin as the API and needs no extra server. After changing it, run
`make up` to rebuild. The API logs every request (`LOG_REQUESTS=1` in
`docker-compose.yml`); follow them with `make logs`.

Then measure speed:

```sh
make seed-large    # 300,000 trips, ~2.85M stops, 1.5M join requests (1-3 minutes)
make explain       # how PostgreSQL runs each search on the busiest route
make load          # 50 simultaneous users for 30 seconds; writes reports/loadtest-*.md
```

Change the size of a run with variables, e.g. `make seed-large TRIPS=1000000`
or `make load USERS=100 DURATION=60s`.

`make down` stops everything and keeps the data; `make reset` deletes the data too.

<details>
<summary>Without make</summary>

| Target | Command |
|---|---|
| up | `docker compose up -d --build --wait db api` |
| seed-sample | `docker compose exec -T db psql -U postgres -d trips -f /sql/02_seed_sample.sql` |
| test | `docker compose run --rm tests` |
| seed-large | `docker compose exec -T db psql -U postgres -d trips -v trips=300000 -f /sql/03_seed_large.sql` |
| explain | `docker compose exec -T db psql -U postgres -d trips -f /sql/04_explain.sql` |
| load | `docker compose run --rm loadtest -c 50 -d 30s` |
| down / reset | `docker compose down` / `docker compose down -v` |

</details>

<details>
<summary>Running with a local Go install instead of containers</summary>

Start only the database with `docker compose up -d --wait db`, then:

```sh
go mod tidy
DATABASE_URL='postgres://postgres:postgres@localhost:5432/trips?sslmode=disable' go run ./cmd/api
TEST_DATABASE_URL='postgres://postgres:postgres@localhost:5432/trips_test?sslmode=disable' go test ./...
go run ./cmd/loadtest -url http://localhost:8080 -c 50 -d 30s
```

</details>

## API

| Method and path | What it does |
|---|---|
| `GET /search?origin=&destination=&date=&limit=&offset=` | Search. Give origin and destination, or only one of them. Each can be a place name (`Delhi`, which matches every station in that city), a station ID, or comma-separated IDs. `limit` 1-100 (default 20). |
| `GET /stations?q=del` | Find stations by name or city. |
| `POST /trips` | Host a trip (see below). Published trips are searchable immediately. |
| `GET /trips/{id}` | A trip with its stops and companion count. |
| `PATCH /trips/{id}` | Change status, e.g. `{"status": "cancelled"}`. Non-published trips drop out of search at once. |
| `POST /trips/{id}/join-requests` | Ask to join: `{"traveller_id": 42, "join_seq": 2, "leave_seq": 3, "message": "Hi!"}` |
| `PATCH /join-requests/{id}` | `{"status": "accepted"}`, `"declined"` or `"withdrawn"` |
| `GET /stats`, `GET /health` | Data sizes (used by the load tester) and a health check. |

Host a trip:

```sh
curl -X POST localhost:8080/trips -H 'Content-Type: application/json' -d '{
  "host_id": 101, "title": "Chandigarh to Pune", "max_companions": 3,
  "stops": [
    {"station_id": 1, "departure_date": "2026-12-25"},
    {"station_id": 2, "arrival_date": "2026-12-25", "departure_date": "2026-12-26"},
    {"station_id": 6, "arrival_date": "2026-12-28"}
  ]}'
```

The first stop has only a departure date and the last only an arrival date.
The database rejects invalid routes with a readable message (HTTP 422), a
second live request from the same traveller (409), and an accept that would
exceed `max_companions` (409, even when two hosts click at the same moment).

A search result looks like this (one trip shown):

```json
{
  "mode": "origin_destination", "date": "2026-12-20", "total_matches": 5,
  "limit": 20, "offset": 0, "took_ms": 3.1,
  "results": [{
    "trip_id": 1, "match_type": "overlap", "title": "Trip by host 101", "host_id": 101,
    "trip_origin": {"name": "Chandigarh", "date": "2026-12-19"},
    "trip_destination": {"name": "Bangalore", "date": "2026-12-23"},
    "join_at": {"name": "Delhi", "date": "2026-12-20"},
    "leave_at": {"name": "Mumbai", "date": "2026-12-21"},
    "max_companions": 3, "companions_joined": 1
  }]
}
```

## Results we measured

Run in a cloud workspace with **2 CPU cores shared by PostgreSQL, the API and
the load tester**, on the `make seed-large` dataset (300,000 trips, 2.85 million
stops, 1.5 million join requests; about 2,900 open trips leave the busiest
station on a single date). Expect better numbers on a laptop with more cores,
and much better on a dedicated database server.

**Cost of a single request with no queueing** (2 users):

| Operation | Typical (p50) | p99 |
|---|--:|--:|
| Search, busiest route | 22 ms | 31 ms |
| Search, random route | 7 ms | 11 ms |
| Search, one place only | 11 ms | 15 ms |
| Send a join request / accept | 1.2 ms | 5 ms |

**50 simultaneous users, nonstop, 30 seconds:** 191 operations per second,
0 errors. That is the limit of 2 shared cores; per-request time rises to about
190 ms (p50) because requests wait in line for a CPU. Full report:
`reports/example-50-users-2-core-workspace.md`.

These simulated users send their next request the moment the last one returns.
Real people pause to read results, so one simulated user stands in for many
real ones. As a rough guide, someone browsing searches every 10-30 seconds, so
190 operations per second is on the order of a few thousand people actively
searching at the same moment.

`make explain` confirmed every search reads only indexes (no full table scans):
about 17-24 ms for origin + destination on the busiest route and about 2 ms for
one-place searches inside the database.

## Reading your results

- **Errors should be 0.** Rejected answers (trip full, trip closed, duplicate
  request) are normal business outcomes, not failures.
- **Compare a light run with a heavy one.** `make load USERS=2` shows the cost
  of one request; `make load USERS=50` shows the most your machine can handle. If
  operations per second stop rising as you add users, you've hit the limit;
  extra users only add waiting time.
- **Everything shares your machine here.** For production-like numbers, run
  PostgreSQL on its own server and the load tester on another machine.
- `DB_MAX_CONNS` (default 20, set in `docker-compose.yml`) should be about 2-4x
  the database server's CPU cores; more only adds queueing inside PostgreSQL.

## Project layout

```
db/00_create_test_db.sql   creates the trips_test database (first start only)
db/01_schema.sql           tables, constraints, triggers, indexes (the design)
db/02_seed_sample.sql      8 hand-checked trips; the tests depend on it
db/03_seed_large.sql       synthetic data generator for load testing
db/04_explain.sql          query plans for the busiest route
internal/app/search.go     the three search queries and result mapping
internal/app/trips.go      hosting trips, status changes, join requests
internal/app/server.go     HTTP routes, input checks, error handling
internal/app/app_test.go   integration tests against a real database
web/index.html             browser test console, served by the API at /
cmd/api                    the API server
cmd/loadtest               the load tester and report writer
```

The code uses Go's standard `database/sql` interface. The PostgreSQL driver
(pgx) is named in one file, `internal/app/driver_pgx.go`, so it is easy to
swap.

## Not in this proof of concept

Authentication, saved searches with reverse matching, nearby-place search
(PostGIS), departure times, chat and notifications. The schema leaves room for
each, as described in the design document.
