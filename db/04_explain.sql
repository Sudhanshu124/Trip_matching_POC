-- Show how PostgreSQL runs each search on the busiest route of the large dataset
-- (Delhi = station 1, Mumbai = station 2). Look for "Index Only Scan" and the
-- absence of "Seq Scan on trips" / "Seq Scan on trip_stops".
--
--   psql -f db/04_explain.sql

\set d '''2027-01-15'''

\echo
\echo '=== Origin + destination: Delhi -> Mumbai, first page of 20 ==='
EXPLAIN (ANALYZE, BUFFERS, COSTS OFF)
WITH candidates AS (
    SELECT o.trip_id,
           CASE WHEN o.stop_type = 'origin' AND d.stop_type = 'destination' THEN 1 ELSE 2 END AS priority,
           o.stop_seq AS join_seq, d.stop_seq AS leave_seq
    FROM trip_stops o
    JOIN trip_stops d ON d.trip_id = o.trip_id AND d.stop_seq > o.stop_seq AND d.station_id = ANY ('{2}'::bigint[])
    WHERE o.station_id = ANY ('{1}'::bigint[]) AND o.departure_date = :d AND o.is_open
    UNION ALL
    SELECT s.trip_id, 3, NULL::smallint, s.stop_seq
    FROM trip_stops s
    WHERE s.station_id = ANY ('{2}'::bigint[]) AND s.arrival_date = :d AND s.is_open
),
best AS (
    SELECT DISTINCT ON (trip_id) * FROM candidates ORDER BY trip_id, priority, join_seq, leave_seq
)
SELECT *, count(*) OVER () FROM best ORDER BY priority, trip_id LIMIT 20;

\echo
\echo '=== Origin only: from Delhi ==='
EXPLAIN (ANALYZE, BUFFERS, COSTS OFF)
WITH best AS (
    SELECT DISTINCT ON (trip_id) trip_id, CASE WHEN stop_type = 'origin' THEN 1 ELSE 2 END AS priority, stop_seq
    FROM trip_stops
    WHERE station_id = ANY ('{1}'::bigint[]) AND departure_date = :d AND is_open
    ORDER BY trip_id, 2, stop_seq
)
SELECT *, count(*) OVER () FROM best ORDER BY priority, trip_id LIMIT 20;

\echo
\echo '=== Destination only: to Mumbai ==='
EXPLAIN (ANALYZE, BUFFERS, COSTS OFF)
WITH best AS (
    SELECT DISTINCT ON (trip_id) trip_id, CASE WHEN stop_type = 'waypoint' THEN 2 ELSE 3 END AS priority, stop_seq
    FROM trip_stops
    WHERE station_id = ANY ('{2}'::bigint[]) AND arrival_date = :d AND is_open
    ORDER BY trip_id, 2, stop_seq
)
SELECT *, count(*) OVER () FROM best ORDER BY priority, trip_id LIMIT 20;
