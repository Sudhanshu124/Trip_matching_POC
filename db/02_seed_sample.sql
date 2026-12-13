-- Small, hand-checked sample data. Every expected search result in the
-- API tests is based on this file. Safe to re-run: it wipes the tables first.
BEGIN;
TRUNCATE trip_join_requests, trip_stops, trips, stations RESTART IDENTITY CASCADE;

INSERT INTO stations (name, city, latitude, longitude) VALUES
 ('Chandigarh', 'Chandigarh', 30.73, 76.78),   -- 1
 ('Delhi',      'Delhi',      28.61, 77.21),   -- 2
 ('Jaipur',     'Jaipur',     26.91, 75.79),   -- 3
 ('Mumbai',     'Mumbai',     19.08, 72.88),   -- 4
 ('Bangalore',  'Bangalore',  12.97, 77.59),   -- 5
 ('Pune',       'Pune',       18.52, 73.86);   -- 6

INSERT INTO trips (host_id, title, status, max_companions) VALUES
 (101, 'Trip by host 101', 'published', 3),  -- T1 Chandigarh -> Delhi -> Mumbai -> Bangalore (hosted by User A)
 (102, 'Trip by host 102', 'published', 3),  -- T2 Delhi -> Mumbai
 (103, 'Trip by host 103', 'published', 3),  -- T3 Jaipur -> Mumbai
 (104, 'Trip by host 104', 'published', 3),  -- T4 Delhi -> Jaipur -> Mumbai (exact AND convergence: exact wins)
 (105, 'Trip by host 105', 'published', 3),  -- T5 Mumbai -> Delhi (wrong direction)
 (106, 'Trip by host 106', 'cancelled', 3),  -- T6 Delhi -> Mumbai, cancelled
 (107, 'Trip by host 107', 'published', 3),  -- T7 Delhi -> Mumbai -> Pune -> Mumbai (loop: dedup test)
 (108, 'Trip by host 108', 'published', 3);  -- T8 Delhi -> Mumbai, a day later

INSERT INTO trip_stops (trip_id, stop_seq, station_id, stop_type, arrival_date, departure_date) VALUES
 (1,1,1,'origin',      NULL,         '2026-12-19'),
 (1,2,2,'waypoint',    '2026-12-19', '2026-12-20'),
 (1,3,4,'waypoint',    '2026-12-21', '2026-12-22'),
 (1,4,5,'destination', '2026-12-23', NULL),
 (2,1,2,'origin',      NULL,         '2026-12-20'),
 (2,2,4,'destination', '2026-12-21', NULL),
 (3,1,3,'origin',      NULL,         '2026-12-20'),
 (3,2,4,'destination', '2026-12-20', NULL),
 (4,1,2,'origin',      NULL,         '2026-12-20'),
 (4,2,3,'waypoint',    '2026-12-20', '2026-12-20'),
 (4,3,4,'destination', '2026-12-20', NULL),
 (5,1,4,'origin',      NULL,         '2026-12-20'),
 (5,2,2,'destination', '2026-12-21', NULL),
 (6,1,2,'origin',      NULL,         '2026-12-20'),
 (6,2,4,'destination', '2026-12-21', NULL),
 (7,1,2,'origin',      NULL,         '2026-12-20'),
 (7,2,4,'waypoint',    '2026-12-20', '2026-12-20'),
 (7,3,6,'waypoint',    '2026-12-20', '2026-12-20'),
 (7,4,4,'destination', '2026-12-20', NULL),
 (8,1,2,'origin',      NULL,         '2026-12-21'),
 (8,2,4,'destination', '2026-12-22', NULL);

INSERT INTO trip_join_requests (trip_id, traveller_id, join_seq, leave_seq, status)
 VALUES (1, 201, 2, 3, 'accepted');   -- User B joined Delhi -> Mumbai of User A's trip

COMMIT;
