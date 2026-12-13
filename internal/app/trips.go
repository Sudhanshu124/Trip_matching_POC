package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------- creating trips

type StopInput struct {
	StationID     int64  `json:"station_id"`
	ArrivalDate   string `json:"arrival_date,omitempty"`   // empty for the first stop
	DepartureDate string `json:"departure_date,omitempty"` // empty for the last stop
}

type TripInput struct {
	HostID        int64       `json:"host_id"`
	Title         string      `json:"title"`
	Description   string      `json:"description,omitempty"`
	Status        string      `json:"status,omitempty"` // default "published"
	MaxCompanions *int        `json:"max_companions,omitempty"`
	Stops         []StopInput `json:"stops"`
}

// CreateTrip writes the trip and its stops in one transaction. Stop types are
// derived from position. The database checks the whole route when the
// transaction commits and rejects it with a readable message if it is invalid.
func CreateTrip(ctx context.Context, db *sql.DB, in TripInput) (int64, error) {
	if in.HostID == 0 || strings.TrimSpace(in.Title) == "" {
		return 0, badInput("host_id and title are required")
	}
	if len(in.Stops) < 2 {
		return 0, badInput("a trip needs at least 2 stops")
	}
	if in.Status == "" {
		in.Status = "published"
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var id int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO trips (host_id, title, description, status, max_companions)
		VALUES ($1, $2, NULLIF($3, ''), $4::text::trip_status, $5)
		RETURNING id`, in.HostID, in.Title, in.Description, in.Status, in.MaxCompanions).Scan(&id)
	if err != nil {
		return 0, err
	}
	last := len(in.Stops) - 1
	for i, s := range in.Stops {
		typ := "waypoint"
		if i == 0 {
			typ = "origin"
		} else if i == last {
			typ = "destination"
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO trip_stops (trip_id, stop_seq, station_id, stop_type, arrival_date, departure_date)
			VALUES ($1, $2, $3, $4::text::stop_type, NULLIF($5, '')::date, NULLIF($6, '')::date)`,
			id, i+1, s.StationID, typ, s.ArrivalDate, s.DepartureDate)
		if err != nil {
			return 0, fmt.Errorf("stop %d: %w", i+1, err)
		}
	}
	return id, tx.Commit()
}

func SetTripStatus(ctx context.Context, db *sql.DB, tripID int64, status string) error {
	r, err := db.ExecContext(ctx,
		`UPDATE trips SET status = $1::text::trip_status, updated_at = now() WHERE id = $2`, status, tripID)
	return oneRow(r, err)
}

// ---------------------------------------------------------------- reading a trip

type TripStop struct {
	Seq           int     `json:"seq"`
	StationID     int64   `json:"station_id"`
	Station       string  `json:"station"`
	Type          string  `json:"type"`
	ArrivalDate   *string `json:"arrival_date"`
	DepartureDate *string `json:"departure_date"`
}

type Trip struct {
	ID               int64      `json:"id"`
	HostID           int64      `json:"host_id"`
	Title            string     `json:"title"`
	Status           string     `json:"status"`
	MaxCompanions    *int64     `json:"max_companions"`
	CompanionsJoined int64      `json:"companions_joined"`
	Stops            []TripStop `json:"stops"`
}

func GetTrip(ctx context.Context, db *sql.DB, id int64) (*Trip, error) {
	t := &Trip{ID: id, Stops: []TripStop{}}
	var maxComp sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT host_id, title, status::text, max_companions, companions_count FROM trips WHERE id = $1`, id).
		Scan(&t.HostID, &t.Title, &t.Status, &maxComp, &t.CompanionsJoined)
	if err != nil {
		return nil, err
	}
	if maxComp.Valid {
		t.MaxCompanions = &maxComp.Int64
	}
	rows, err := db.QueryContext(ctx, `
		SELECT s.stop_seq, s.station_id, st.name, s.stop_type::text, s.arrival_date, s.departure_date
		FROM trip_stops s JOIN stations st ON st.id = s.station_id
		WHERE s.trip_id = $1 ORDER BY s.stop_seq`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var s TripStop
		var a, d sql.NullTime
		if err := rows.Scan(&s.Seq, &s.StationID, &s.Station, &s.Type, &a, &d); err != nil {
			return nil, err
		}
		s.ArrivalDate, s.DepartureDate = optDay(a), optDay(d)
		t.Stops = append(t.Stops, s)
	}
	return t, rows.Err()
}

// ---------------------------------------------------------------- join requests

type JoinInput struct {
	TravellerID int64  `json:"traveller_id"`
	JoinSeq     *int   `json:"join_seq,omitempty"`
	LeaveSeq    *int   `json:"leave_seq,omitempty"`
	Message     string `json:"message,omitempty"`
}

// RequestToJoin creates a pending request. Only published trips accept requests,
// and a traveller can have only one pending or accepted request per trip
// (enforced by a unique index).
func RequestToJoin(ctx context.Context, db *sql.DB, tripID int64, in JoinInput) (int64, error) {
	if in.TravellerID == 0 {
		return 0, badInput("traveller_id is required")
	}
	var id int64
	err := db.QueryRowContext(ctx, `
		INSERT INTO trip_join_requests (trip_id, traveller_id, join_seq, leave_seq, message)
		SELECT t.id, $2, $3, $4, NULLIF($5, '')
		FROM trips t WHERE t.id = $1 AND t.status = 'published'
		RETURNING id`, tripID, in.TravellerID, in.JoinSeq, in.LeaveSeq, in.Message).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, conflict("trip does not exist or is not open for companions")
	}
	return id, err
}

// RespondToRequest sets accepted / declined / withdrawn. The database keeps the
// trip's companion count in step and refuses an accept that would exceed
// max_companions, even when two accepts race.
func RespondToRequest(ctx context.Context, db *sql.DB, requestID int64, status string) error {
	switch status {
	case "accepted", "declined", "withdrawn":
	default:
		return badInput("status must be accepted, declined or withdrawn")
	}
	r, err := db.ExecContext(ctx, `
		UPDATE trip_join_requests SET status = $1::text::join_status, responded_at = now()
		WHERE id = $2`, status, requestID)
	return oneRow(r, err)
}

// ---------------------------------------------------------------- stations and stats

// ResolveStations turns "2", "2,7" or a place name ("Delhi") into station IDs.
// A name matches every station whose name or city equals it, so searching a
// city covers all its stations.
func ResolveStations(ctx context.Context, db *sql.DB, v string) ([]int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	var ids []int64
	allNumeric := true
	for _, p := range strings.Split(v, ",") {
		n, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			allNumeric = false
			break
		}
		ids = append(ids, n)
	}
	if allNumeric {
		return ids, nil
	}
	ids = nil
	rows, err := db.QueryContext(ctx,
		`SELECT id FROM stations WHERE lower(name) = lower($1) OR lower(city) = lower($1) ORDER BY id`, v)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 && rows.Err() == nil {
		return nil, badInput(fmt.Sprintf("no station or city named %q", v))
	}
	return ids, rows.Err()
}

type Station struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	City string `json:"city"`
}

func FindStations(ctx context.Context, db *sql.DB, q string) ([]Station, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT id, name, city FROM stations
		WHERE $1 = '' OR name ILIKE '%' || $1 || '%' OR city ILIKE '%' || $1 || '%'
		ORDER BY name LIMIT 50`, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Station{}
	for rows.Next() {
		var s Station
		if err := rows.Scan(&s.ID, &s.Name, &s.City); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

type Stats struct {
	MaxStationID     int64 `json:"max_station_id"`
	MaxTripID        int64 `json:"max_trip_id"`
	OpenTrips        int64 `json:"open_trips"`
	MaxJoinRequestID int64 `json:"max_join_request_id"`
}

func GetStats(ctx context.Context, db *sql.DB) (*Stats, error) {
	s := &Stats{}
	err := db.QueryRowContext(ctx, `
		SELECT (SELECT coalesce(max(id), 0) FROM stations),
		       (SELECT coalesce(max(id), 0) FROM trips),
		       (SELECT count(*) FROM trips WHERE status = 'published'),
		       (SELECT coalesce(max(id), 0) FROM trip_join_requests)`).
		Scan(&s.MaxStationID, &s.MaxTripID, &s.OpenTrips, &s.MaxJoinRequestID)
	return s, err
}

// ---------------------------------------------------------------- helpers

func pgArray(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func optDay(t sql.NullTime) *string {
	if !t.Valid {
		return nil
	}
	s := t.Time.Format("2006-01-02")
	return &s
}

func oneRow(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func validDate(s string) bool {
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}
