package app

import (
	"context"
	"database/sql"
	"time"
)

// The three search queries from the design, unchanged in logic:
//   1. candidates : one row per matching rule, priority 1 exact, 2 overlap, 3 convergence
//   2. best       : DISTINCT ON keeps the best match per trip (a trip is never shown twice)
//   3. page       : order by category, count all matches, cut one page
//   4. final      : add display details for that page only
//
// Parameters are passed as text and cast in SQL ($1::text::bigint[]), so any
// database/sql driver can send them. Station lists are PostgreSQL array
// literals such as '{1,2}'. All three queries return the same columns.

const sqlOriginDestination = `
WITH candidates AS (
    SELECT o.trip_id,
           CASE WHEN o.stop_type = 'origin' AND d.stop_type = 'destination' THEN 1 ELSE 2 END AS priority,
           o.stop_seq AS join_seq,
           d.stop_seq AS leave_seq
    FROM trip_stops o
    JOIN trip_stops d
      ON  d.trip_id    = o.trip_id
      AND d.stop_seq   > o.stop_seq                     -- origin before destination
      AND d.station_id = ANY ($2::text::bigint[])
    WHERE o.station_id     = ANY ($1::text::bigint[])
      AND o.departure_date = $3::text::date
      AND o.is_open
    UNION ALL
    SELECT s.trip_id, 3, NULL::smallint, s.stop_seq
    FROM trip_stops s
    WHERE s.station_id   = ANY ($2::text::bigint[])
      AND s.arrival_date = $3::text::date
      AND s.is_open
),
best AS (
    SELECT DISTINCT ON (c.trip_id) c.* FROM candidates c
    ORDER BY c.trip_id, c.priority, c.join_seq, c.leave_seq
),
page AS (
    SELECT b.*, count(*) OVER () AS total_matches FROM best b
    ORDER BY b.priority, b.trip_id
    LIMIT $4 OFFSET $5
)
SELECT p.trip_id, p.priority, p.total_matches,
       ts.title, ts.host_id, ts.max_companions, ts.companions_count,
       ts.origin_name, ts.trip_departure_date, ts.destination_name, ts.trip_arrival_date,
       bst.name, bs.departure_date, ast.name, al.arrival_date
FROM page p
JOIN      trip_summary ts ON ts.trip_id = p.trip_id
LEFT JOIN trip_stops   bs ON bs.trip_id = p.trip_id AND bs.stop_seq = p.join_seq
LEFT JOIN stations    bst ON bst.id = bs.station_id
LEFT JOIN trip_stops   al ON al.trip_id = p.trip_id AND al.stop_seq = p.leave_seq
LEFT JOIN stations    ast ON ast.id = al.station_id
ORDER BY p.priority, p.trip_id`

const sqlOriginOnly = `
WITH candidates AS (
    SELECT s.trip_id,
           CASE WHEN s.stop_type = 'origin' THEN 1 ELSE 2 END AS priority,
           s.stop_seq AS join_seq
    FROM trip_stops s
    WHERE s.station_id     = ANY ($1::text::bigint[])
      AND s.departure_date = $2::text::date             -- never matches a final stop
      AND s.is_open
),
best AS (
    SELECT DISTINCT ON (c.trip_id) c.* FROM candidates c
    ORDER BY c.trip_id, c.priority, c.join_seq
),
page AS (
    SELECT b.*, count(*) OVER () AS total_matches FROM best b
    ORDER BY b.priority, b.trip_id
    LIMIT $3 OFFSET $4
)
SELECT p.trip_id, p.priority, p.total_matches,
       ts.title, ts.host_id, ts.max_companions, ts.companions_count,
       ts.origin_name, ts.trip_departure_date, ts.destination_name, ts.trip_arrival_date,
       bst.name, bs.departure_date, NULL::text, NULL::date
FROM page p
JOIN trip_summary ts ON ts.trip_id = p.trip_id
JOIN trip_stops   bs ON bs.trip_id = p.trip_id AND bs.stop_seq = p.join_seq
JOIN stations    bst ON bst.id = bs.station_id
ORDER BY p.priority, p.trip_id`

const sqlDestinationOnly = `
WITH candidates AS (
    SELECT s.trip_id,
           CASE WHEN s.stop_type = 'waypoint' THEN 2 ELSE 3 END AS priority,
           s.stop_seq AS leave_seq
    FROM trip_stops s
    WHERE s.station_id   = ANY ($1::text::bigint[])
      AND s.arrival_date = $2::text::date               -- never matches a first stop
      AND s.is_open
),
best AS (
    SELECT DISTINCT ON (c.trip_id) c.* FROM candidates c
    ORDER BY c.trip_id, c.priority, c.leave_seq
),
page AS (
    SELECT b.*, count(*) OVER () AS total_matches FROM best b
    ORDER BY b.priority, b.trip_id
    LIMIT $3 OFFSET $4
)
SELECT p.trip_id, p.priority, p.total_matches,
       ts.title, ts.host_id, ts.max_companions, ts.companions_count,
       ts.origin_name, ts.trip_departure_date, ts.destination_name, ts.trip_arrival_date,
       NULL::text, NULL::date, ast.name, al.arrival_date
FROM page p
JOIN trip_summary ts ON ts.trip_id = p.trip_id
JOIN trip_stops   al ON al.trip_id = p.trip_id AND al.stop_seq = p.leave_seq
JOIN stations    ast ON ast.id = al.station_id
ORDER BY p.priority, p.trip_id`

var matchTypes = map[int]string{1: "exact", 2: "overlap", 3: "convergence"}

type Place struct {
	Name string `json:"name"`
	Date string `json:"date"`
}

type Match struct {
	TripID           int64  `json:"trip_id"`
	MatchType        string `json:"match_type"`
	Title            string `json:"title"`
	HostID           int64  `json:"host_id"`
	Origin           Place  `json:"trip_origin"`
	Destination      Place  `json:"trip_destination"`
	JoinAt           *Place `json:"join_at"`  // where the traveller meets the host (nil in destination-only mode and convergence)
	LeaveAt          *Place `json:"leave_at"` // where the traveller parts ways (nil in origin-only mode)
	MaxCompanions    *int64 `json:"max_companions"`
	CompanionsJoined int64  `json:"companions_joined"`
}

type SearchResult struct {
	Mode    string  `json:"mode"`
	Date    string  `json:"date"`
	Total   int64   `json:"total_matches"`
	Limit   int     `json:"limit"`
	Offset  int     `json:"offset"`
	TookMS  float64 `json:"took_ms"`
	Results []Match `json:"results"`
}

// Search runs the query for the mode implied by which station lists are set.
func Search(ctx context.Context, db *sql.DB, origins, dests []int64, date string, limit, offset int) (*SearchResult, error) {
	start := time.Now()
	res := &SearchResult{Date: date, Limit: limit, Offset: offset, Results: []Match{}}
	var rows *sql.Rows
	var err error
	switch {
	case len(origins) > 0 && len(dests) > 0:
		res.Mode = "origin_destination"
		rows, err = db.QueryContext(ctx, sqlOriginDestination, pgArray(origins), pgArray(dests), date, limit, offset)
	case len(origins) > 0:
		res.Mode = "origin_only"
		rows, err = db.QueryContext(ctx, sqlOriginOnly, pgArray(origins), date, limit, offset)
	default:
		res.Mode = "destination_only"
		rows, err = db.QueryContext(ctx, sqlDestinationOnly, pgArray(dests), date, limit, offset)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var m Match
		var priority int
		var maxComp sql.NullInt64
		var oDate, dDate time.Time
		var joinName, leaveName sql.NullString
		var joinDate, leaveDate sql.NullTime
		if err := rows.Scan(&m.TripID, &priority, &res.Total,
			&m.Title, &m.HostID, &maxComp, &m.CompanionsJoined,
			&m.Origin.Name, &oDate, &m.Destination.Name, &dDate,
			&joinName, &joinDate, &leaveName, &leaveDate); err != nil {
			return nil, err
		}
		m.MatchType = matchTypes[priority]
		m.Origin.Date, m.Destination.Date = day(oDate), day(dDate)
		if maxComp.Valid {
			v := maxComp.Int64
			m.MaxCompanions = &v
		}
		if joinName.Valid {
			m.JoinAt = &Place{Name: joinName.String, Date: day(joinDate.Time)}
		}
		if leaveName.Valid {
			m.LeaveAt = &Place{Name: leaveName.String, Date: day(leaveDate.Time)}
		}
		res.Results = append(res.Results, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.TookMS = float64(time.Since(start).Microseconds()) / 1000
	return res, nil
}

func day(t time.Time) string { return t.Format("2006-01-02") }
