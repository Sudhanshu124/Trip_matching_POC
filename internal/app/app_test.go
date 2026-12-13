package app

// Integration tests: they run the real HTTP handlers against a real PostgreSQL
// database loaded with db/02_seed_sample.sql, and check every rule we agreed.
//
//	TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5432/trips_test?sslmode=disable go test ./...
//
// WARNING: the test database is wiped (DROP SCHEMA public CASCADE). Never point
// TEST_DATABASE_URL at a database you care about.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"testing"
)

var testDB *sql.DB

func TestMain(m *testing.M) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		fmt.Println("TEST_DATABASE_URL not set: skipping integration tests")
		os.Exit(0)
	}
	var err error
	if testDB, err = Open(dsn, 5); err != nil {
		fmt.Println("cannot connect:", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// reset gives each test a fresh copy of the schema and the sample data.
func reset(t *testing.T) http.Handler {
	t.Helper()
	exec := func(sqlText string) {
		if _, err := testDB.Exec(sqlText); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	exec("DROP SCHEMA public CASCADE; CREATE SCHEMA public;")
	for _, f := range []string{"../../db/01_schema.sql", "../../db/02_seed_sample.sql"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(b))
	}
	return (&Server{DB: testDB}).Routes()
}

func call(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, &buf))
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// grouped returns trip IDs per match type, e.g. {"exact": [2 4 7], "overlap": [1]}.
func grouped(t *testing.T, res map[string]any) map[string][]int {
	t.Helper()
	g := map[string][]int{}
	for _, r := range res["results"].([]any) {
		m := r.(map[string]any)
		g[m["match_type"].(string)] = append(g[m["match_type"].(string)], int(m["trip_id"].(float64)))
	}
	for k := range g {
		sort.Ints(g[k])
	}
	return g
}

func TestSearchRules(t *testing.T) {
	h := reset(t)
	cases := []struct {
		name, query string
		want        map[string][]int
	}{
		{"origin+destination, sub-route and dedup", "origin=Delhi&destination=Mumbai&date=2026-12-20",
			map[string][]int{"exact": {2, 4, 7}, "overlap": {1}, "convergence": {3}}},
		{"origin+destination, next day", "origin=Delhi&destination=Mumbai&date=2026-12-21",
			map[string][]int{"exact": {8}, "convergence": {1, 2}}},
		{"direction matters", "origin=Mumbai&destination=Delhi&date=2026-12-20",
			map[string][]int{"exact": {5}}},
		{"origin only", "origin=Delhi&date=2026-12-20",
			map[string][]int{"exact": {2, 4, 7}, "overlap": {1}}},
		{"destination only, loop trip passes and ends", "destination=Mumbai&date=2026-12-20",
			map[string][]int{"overlap": {7}, "convergence": {3, 4}}},
		{"destination only, next day", "destination=Mumbai&date=2026-12-21",
			map[string][]int{"overlap": {1}, "convergence": {2}}},
		{"station IDs instead of names", "origin=2&destination=4&date=2026-12-20",
			map[string][]int{"exact": {2, 4, 7}, "overlap": {1}, "convergence": {3}}},
		{"no matches", "origin=Bangalore&date=2026-12-20", map[string][]int{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, res := call(t, h, "GET", "/search?"+c.query, nil)
			if code != 200 {
				t.Fatalf("status %d: %v", code, res)
			}
			if got := grouped(t, res); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestOverlapShowsWhereTravellerJoinsAndLeaves(t *testing.T) {
	h := reset(t)
	_, res := call(t, h, "GET", "/search?origin=Delhi&destination=Mumbai&date=2026-12-20", nil)
	for _, r := range res["results"].([]any) {
		m := r.(map[string]any)
		if m["trip_id"].(float64) != 1 {
			continue
		}
		join, leave := m["join_at"].(map[string]any), m["leave_at"].(map[string]any)
		if join["name"] != "Delhi" || join["date"] != "2026-12-20" || leave["name"] != "Mumbai" || leave["date"] != "2026-12-21" {
			t.Errorf("trip 1: join %v, leave %v", join, leave)
		}
		if m["trip_origin"].(map[string]any)["name"] != "Chandigarh" || m["companions_joined"].(float64) != 1 {
			t.Errorf("trip 1 details wrong: %v", m)
		}
		return
	}
	t.Fatal("trip 1 not found")
}

func TestPaging(t *testing.T) {
	h := reset(t)
	_, res := call(t, h, "GET", "/search?origin=Delhi&destination=Mumbai&date=2026-12-20&limit=2&offset=2", nil)
	if res["total_matches"].(float64) != 5 {
		t.Errorf("total_matches = %v, want 5", res["total_matches"])
	}
	want := map[string][]int{"exact": {7}, "overlap": {1}}
	if got := grouped(t, res); !reflect.DeepEqual(got, want) {
		t.Errorf("page 2 = %v, want %v", got, want)
	}
}

func TestCancelledTripDisappearsAndComesBack(t *testing.T) {
	h := reset(t)
	if code, res := call(t, h, "PATCH", "/trips/2", map[string]string{"status": "cancelled"}); code != 200 {
		t.Fatalf("cancel: %d %v", code, res)
	}
	_, res := call(t, h, "GET", "/search?origin=Delhi&date=2026-12-20", nil)
	if got, want := grouped(t, res), map[string][]int{"exact": {4, 7}, "overlap": {1}}; !reflect.DeepEqual(got, want) {
		t.Errorf("after cancel: %v, want %v", got, want)
	}
	call(t, h, "PATCH", "/trips/2", map[string]string{"status": "published"})
	_, res = call(t, h, "GET", "/search?origin=Delhi&date=2026-12-20", nil)
	if got := grouped(t, res)["exact"]; !reflect.DeepEqual(got, []int{2, 4, 7}) {
		t.Errorf("after re-publish: exact %v", got)
	}
}

func TestCreateTripIsSearchableImmediately(t *testing.T) {
	h := reset(t)
	code, res := call(t, h, "POST", "/trips", map[string]any{
		"host_id": 500, "title": "Chandigarh to Pune via Jaipur", "max_companions": 2,
		"stops": []map[string]string{
			{"station_id": "1", "departure_date": "2026-12-25"},
		},
	})
	if code != 400 { // station_id must be a number: JSON type error
		t.Fatalf("expected 400 for bad JSON types, got %d %v", code, res)
	}
	code, res = call(t, h, "POST", "/trips", map[string]any{
		"host_id": 500, "title": "Chandigarh to Pune via Jaipur", "max_companions": 2,
		"stops": []map[string]any{
			{"station_id": 1, "departure_date": "2026-12-25"},
			{"station_id": 3, "arrival_date": "2026-12-25", "departure_date": "2026-12-26"},
			{"station_id": 6, "arrival_date": "2026-12-27"},
		},
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, res)
	}
	id := int(res["id"].(float64))
	_, res = call(t, h, "GET", "/search?origin=Jaipur&destination=Pune&date=2026-12-26", nil)
	if got := grouped(t, res); !reflect.DeepEqual(got, map[string][]int{"overlap": {id}}) {
		t.Errorf("new trip search: %v", got)
	}
}

func TestInvalidRoutesAreRejected(t *testing.T) {
	h := reset(t)
	bad := map[string][]map[string]any{
		"dates go backwards": {
			{"station_id": 1, "departure_date": "2026-12-20"},
			{"station_id": 2, "arrival_date": "2026-12-19"},
		},
		"last stop has a departure date": {
			{"station_id": 1, "departure_date": "2026-12-20"},
			{"station_id": 2, "arrival_date": "2026-12-20", "departure_date": "2026-12-21"},
		},
		"only one stop": {{"station_id": 1, "departure_date": "2026-12-20"}},
		"unknown station": {
			{"station_id": 1, "departure_date": "2026-12-20"},
			{"station_id": 999, "arrival_date": "2026-12-21"},
		},
	}
	for name, stops := range bad {
		code, res := call(t, h, "POST", "/trips", map[string]any{"host_id": 1, "title": "x", "stops": stops})
		if code != 422 && code != 400 {
			t.Errorf("%s: got %d %v, want 4xx", name, code, res)
		}
	}
}

func TestJoinAcceptAndCapacity(t *testing.T) {
	h := reset(t) // trip 2 allows 3 companions and has none yet
	var ids []int
	for traveller := 301; traveller <= 304; traveller++ {
		code, res := call(t, h, "POST", "/trips/2/join-requests", map[string]any{"traveller_id": traveller, "join_seq": 1, "leave_seq": 2})
		if code != 201 {
			t.Fatalf("join %d: %d %v", traveller, code, res)
		}
		ids = append(ids, int(res["id"].(float64)))
	}
	if code, _ := call(t, h, "POST", "/trips/2/join-requests", map[string]any{"traveller_id": 301}); code != 409 {
		t.Errorf("duplicate request: got %d, want 409", code)
	}
	if code, _ := call(t, h, "POST", "/trips/6/join-requests", map[string]any{"traveller_id": 301}); code != 409 {
		t.Errorf("request on cancelled trip: got %d, want 409", code)
	}
	for i, id := range ids[:3] {
		if code, res := call(t, h, "PATCH", fmt.Sprintf("/join-requests/%d", id), map[string]string{"status": "accepted"}); code != 200 {
			t.Fatalf("accept %d: %d %v", i, code, res)
		}
	}
	code, res := call(t, h, "PATCH", fmt.Sprintf("/join-requests/%d", ids[3]), map[string]string{"status": "accepted"})
	if code != 409 {
		t.Errorf("4th accept: got %d %v, want 409 (trip full)", code, res)
	}
	call(t, h, "PATCH", fmt.Sprintf("/join-requests/%d", ids[0]), map[string]string{"status": "withdrawn"})
	if code, res := call(t, h, "PATCH", fmt.Sprintf("/join-requests/%d", ids[3]), map[string]string{"status": "accepted"}); code != 200 {
		t.Errorf("accept after a withdrawal: %d %v", code, res)
	}
	_, trip := call(t, h, "GET", "/trips/2", nil)
	if trip["companions_joined"].(float64) != 3 {
		t.Errorf("companions_joined = %v, want 3", trip["companions_joined"])
	}
}

func TestBadSearchInput(t *testing.T) {
	h := reset(t)
	for _, q := range []string{"origin=Delhi", "origin=Delhi&date=20-12-2026", "date=2026-12-20",
		"origin=Atlantis&date=2026-12-20", "origin=Delhi&date=2026-12-20&limit=500"} {
		if code, _ := call(t, h, "GET", "/search?"+q, nil); code != 400 {
			t.Errorf("%s: got %d, want 400", q, code)
		}
	}
}
