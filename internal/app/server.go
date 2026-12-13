package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Open connects with a fixed-size pool. maxConns should be about 2-4x the
// database server's CPU cores; more connections only add queueing.
func Open(dsn string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	db.SetConnMaxIdleTime(5 * time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return db, db.PingContext(ctx)
}

type Server struct {
	DB         *sql.DB
	LogQueries bool
	UI         http.Handler // optional browser console served at "/"
}

func (s *Server) Routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /health", s.health)
	m.HandleFunc("GET /stats", s.stats)
	m.HandleFunc("GET /stations", s.stations)
	m.HandleFunc("GET /search", s.search)
	m.HandleFunc("POST /trips", s.createTrip)
	m.HandleFunc("GET /trips/{id}", s.getTrip)
	m.HandleFunc("PATCH /trips/{id}", s.updateTrip)
	m.HandleFunc("POST /trips/{id}/join-requests", s.joinTrip)
	m.HandleFunc("PATCH /join-requests/{id}", s.respond)
	if s.UI != nil {
		m.Handle("GET /{$}", s.UI)
	}
	if s.LogQueries {
		return logRequests(m)
	}
	return m
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if err := s.DB.PingContext(r.Context()); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	st, err := GetStats(r.Context(), s.DB)
	respond(w, http.StatusOK, st, err)
}

func (s *Server) stations(w http.ResponseWriter, r *http.Request) {
	out, err := FindStations(r.Context(), s.DB, r.URL.Query().Get("q"))
	respond(w, http.StatusOK, out, err)
}

// GET /search?origin=Delhi&destination=Mumbai&date=2026-12-20&limit=20&offset=0
// origin / destination: a place name, a station ID, or comma-separated IDs.
// Give both for an origin + destination search, or just one.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	date := q.Get("date")
	if !validDate(date) {
		writeErr(w, badInput("date is required, as YYYY-MM-DD"))
		return
	}
	limit, offset := intParam(q.Get("limit"), 20), intParam(q.Get("offset"), 0)
	if limit < 1 || limit > 100 || offset < 0 {
		writeErr(w, badInput("limit must be 1-100 and offset 0 or more"))
		return
	}
	origins, err := ResolveStations(r.Context(), s.DB, q.Get("origin"))
	if err != nil {
		writeErr(w, err)
		return
	}
	dests, err := ResolveStations(r.Context(), s.DB, q.Get("destination"))
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(origins) == 0 && len(dests) == 0 {
		writeErr(w, badInput("give an origin, a destination, or both"))
		return
	}
	res, err := Search(r.Context(), s.DB, origins, dests, date, limit, offset)
	respond(w, http.StatusOK, res, err)
}

func (s *Server) createTrip(w http.ResponseWriter, r *http.Request) {
	var in TripInput
	if !readJSON(w, r, &in) {
		return
	}
	id, err := CreateTrip(r.Context(), s.DB, in)
	if err != nil {
		writeErr(w, err)
		return
	}
	t, err := GetTrip(r.Context(), s.DB, id)
	respond(w, http.StatusCreated, t, err)
}

func (s *Server) getTrip(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, err := GetTrip(r.Context(), s.DB, id)
	respond(w, http.StatusOK, t, err)
}

// PATCH /trips/{id}  {"status": "cancelled"}
func (s *Server) updateTrip(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Status string `json:"status"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if err := SetTripStatus(r.Context(), s.DB, id, in.Status); err != nil {
		writeErr(w, err)
		return
	}
	t, err := GetTrip(r.Context(), s.DB, id)
	respond(w, http.StatusOK, t, err)
}

func (s *Server) joinTrip(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in JoinInput
	if !readJSON(w, r, &in) {
		return
	}
	reqID, err := RequestToJoin(r.Context(), s.DB, id, in)
	respond(w, http.StatusCreated, map[string]any{"id": reqID, "trip_id": id, "status": "pending"}, err)
}

// PATCH /join-requests/{id}  {"status": "accepted" | "declined" | "withdrawn"}
func (s *Server) respond(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Status string `json:"status"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	err := RespondToRequest(r.Context(), s.DB, id, in.Status)
	respond(w, http.StatusOK, map[string]any{"id": id, "status": in.Status}, err)
}

// ---------------------------------------------------------------- errors

// apiError carries an HTTP status and a message that is safe to show users.
type apiError struct {
	status int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func badInput(msg string) error { return &apiError{http.StatusBadRequest, msg} }
func conflict(msg string) error { return &apiError{http.StatusConflict, msg} }

// sqlState is implemented by both pgx's and lib/pq's error types.
type sqlState interface{ SQLState() string }

// classify maps database errors to HTTP statuses with readable messages.
func classify(err error) (int, string) {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status, ae.msg
	}
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound, "not found"
	}
	var se sqlState
	if errors.As(err, &se) {
		switch code := se.SQLState(); {
		case code == "23514" && strings.Contains(err.Error(), "trip_not_over_capacity"):
			return http.StatusConflict, "trip is full: accepting would exceed max_companions"
		case code == "23505":
			return http.StatusConflict, "this traveller already has a pending or accepted request for this trip"
		case code == "P0001": // raised by the route validation trigger
			return http.StatusUnprocessableEntity, cleanMsg(err)
		case code == "23514", code == "23503", code == "23502":
			return http.StatusUnprocessableEntity, "invalid data: " + cleanMsg(err)
		case code == "22P02", code == "22007", code == "22008":
			return http.StatusBadRequest, "invalid value: " + cleanMsg(err)
		}
	}
	log.Printf("internal error: %v", err)
	return http.StatusInternalServerError, "internal error"
}

func cleanMsg(err error) string {
	m := err.Error()
	for _, p := range []string{"ERROR: ", "pq: "} {
		if i := strings.LastIndex(m, p); i >= 0 {
			m = m[i+len(p):]
		}
	}
	if i := strings.Index(m, " (SQLSTATE"); i >= 0 {
		m = m[:i]
	}
	return m
}

// ---------------------------------------------------------------- JSON helpers

func respond(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, status, v)
}

func writeErr(w http.ResponseWriter, err error) {
	status, msg := classify(err)
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, badInput("invalid JSON body: "+err.Error()))
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, badInput("id must be a positive number"))
		return 0, false
	}
	return id, true
}

func intParam(v string, def int) int {
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1
	}
	return n
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.RequestURI(), time.Since(start))
	})
}
