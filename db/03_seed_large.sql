-- Large synthetic dataset for load testing. WIPES ALL DATA FIRST.
--
--   psql -v trips=300000 -f db/03_seed_large.sql
--
-- What it builds (defaults):
--   * 200 stations; station 1 is "Delhi" and station 2 is "Mumbai". Each of
--     these two appears in about 10% of all stops, an extreme busiest route.
--   * :trips trips with 4 to 15 stops each, spread over 90 days from 2027-01-01.
--     One trip in four is already completed (not open, not searchable).
--   * 5 join requests per trip on average; one in three accepted, capped by
--     each trip's max_companions (6).

\if :{?trips}
\else
  \set trips 300000
\endif

\echo Seeding :trips trips ...
\timing on

BEGIN;
TRUNCATE trip_join_requests, trip_stops, trips, stations RESTART IDENTITY CASCADE;

-- Bulk load is checked by construction, so skip the per-trip route check and the
-- companion counter while loading; the counter is rebuilt in one pass below.
ALTER TABLE trip_stops         DISABLE TRIGGER trip_stops_validate_route;
ALTER TABLE trip_join_requests DISABLE TRIGGER join_requests_sync_count;

INSERT INTO stations (name, city, latitude, longitude)
SELECT CASE g WHEN 1 THEN 'Delhi' WHEN 2 THEN 'Mumbai' ELSE 'Station ' || g END,
       CASE g WHEN 1 THEN 'Delhi' WHEN 2 THEN 'Mumbai' ELSE 'City ' || g END,
       8 + random() * 25, 68 + random() * 25
FROM generate_series(1, 200) g;

INSERT INTO trips (host_id, title, status, max_companions)
SELECT g, 'Trip ' || g,
       (CASE WHEN g % 4 = 0 THEN 'completed' ELSE 'published' END)::trip_status, 6
FROM generate_series(1, :trips) g;

-- Stops: stop 1 departs on the trip's start date; roughly 3 stops per day after that.
INSERT INTO trip_stops (trip_id, stop_seq, station_id, stop_type, arrival_date, departure_date)
SELECT t.id, s.seq,
       CASE WHEN random() < 0.10 THEN 1 WHEN random() < 0.11 THEN 2 ELSE 3 + (random() * 197)::int END,
       CASE WHEN s.seq = 1 THEN 'origin' WHEN s.seq = t.n THEN 'destination' ELSE 'waypoint' END::stop_type,
       CASE WHEN s.seq = 1   THEN NULL ELSE t.d + (s.seq / 3)::int END,
       CASE WHEN s.seq = t.n THEN NULL ELSE t.d + ((s.seq + 1) / 3)::int END
FROM (SELECT id, (4 + (id % 12))::int AS n, date '2027-01-01' + (id % 90)::int AS d FROM trips) t,
     LATERAL generate_series(1, t.n) AS s(seq);

-- Join requests: 5 per trip on average, joining at stop 1 and leaving at stop 2.
INSERT INTO trip_join_requests (trip_id, traveller_id, join_seq, leave_seq, status)
SELECT (g % :trips) + 1, 1000000 + g, 1, 2,
       (CASE WHEN g % 3 = 0 AND (g / :trips) < 6 THEN 'accepted' ELSE 'pending' END)::join_status
FROM generate_series(1, :trips * 5) g;

UPDATE trips t SET companions_count = c.n
FROM (SELECT trip_id, count(*) AS n FROM trip_join_requests WHERE status = 'accepted' GROUP BY 1) c
WHERE c.trip_id = t.id;

ALTER TABLE trip_stops         ENABLE TRIGGER trip_stops_validate_route;
ALTER TABLE trip_join_requests ENABLE TRIGGER join_requests_sync_count;
COMMIT;

VACUUM ANALYZE;

\timing off
SELECT (SELECT count(*) FROM trips)                                AS trips,
       (SELECT count(*) FROM trip_stops)                           AS stops,
       (SELECT count(*) FROM trip_stops WHERE is_open)             AS open_stops,
       (SELECT count(*) FROM trip_join_requests)                   AS join_requests,
       (SELECT count(*) FROM trip_stops
         WHERE station_id = 1 AND departure_date = '2027-01-15' AND is_open) AS open_trips_leaving_delhi_on_15_jan;
