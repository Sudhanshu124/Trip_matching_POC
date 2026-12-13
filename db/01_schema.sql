-- =====================================================================
-- Multi-stop travel-companion matching: schema (PostgreSQL 15+)
-- =====================================================================
-- Design notes
--   * A trip is an ordered list of stops (trip_stops), numbered 1..N.
--   * Stop 1 is the origin (no arrival_date), stop N is the final
--     destination (no departure_date), anything between is a waypoint.
--   * Each stop has its own dates, so multi-day trips need no special case.
--   * Search never walks a graph: "A -> B is a sub-route" is simply
--     "the trip has a stop at A whose stop_seq is lower than a stop at B".
-- =====================================================================

BEGIN;

CREATE TYPE trip_status AS ENUM ('draft', 'published', 'closed', 'cancelled', 'completed');
                     -- closed = host stopped accepting companions
CREATE TYPE join_status AS ENUM ('pending', 'accepted', 'declined', 'withdrawn');
CREATE TYPE stop_type   AS ENUM ('origin', 'waypoint', 'destination');

-- ---------------------------------------------------------------------
-- Stations / places
-- ---------------------------------------------------------------------
CREATE TABLE stations (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name        text             NOT NULL,          -- "Delhi", "Kashmere Gate ISBT"
    city        text             NOT NULL,
    state       text,
    country     char(2)          NOT NULL DEFAULT 'IN',
    latitude    double precision NOT NULL CHECK (latitude  BETWEEN -90  AND 90),
    longitude   double precision NOT NULL CHECK (longitude BETWEEN -180 AND 180),
    -- Future "nearby" matching: enable PostGIS and add
    --   geog geography(Point, 4326) GENERATED ALWAYS AS
    --        (ST_SetSRID(ST_MakePoint(longitude, latitude), 4326)::geography) STORED
    --   + CREATE INDEX ON stations USING gist (geog);
    created_at  timestamptz      NOT NULL DEFAULT now(),
    UNIQUE (name, city, country)
);

CREATE INDEX stations_city_idx ON stations (lower(city));

-- ---------------------------------------------------------------------
-- Trips (one row per hosted journey)
-- ---------------------------------------------------------------------
CREATE TABLE trips (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    host_id         bigint        NOT NULL,        -- FK to users(id) in the real system
    title           text          NOT NULL,
    description     text,
    status          trip_status   NOT NULL DEFAULT 'draft',
    max_companions  smallint      CHECK (max_companions > 0),   -- NULL = no limit
    -- Kept in step by a trigger on trip_join_requests, so search never has to count.
    companions_count smallint     NOT NULL DEFAULT 0 CHECK (companions_count >= 0),
    created_at      timestamptz   NOT NULL DEFAULT now(),
    updated_at      timestamptz   NOT NULL DEFAULT now(),
    -- The database itself refuses to accept more companions than the host allows,
    -- even when two hosts' "accept" clicks race (the counter UPDATE locks the trip row).
    CONSTRAINT trip_not_over_capacity
        CHECK (max_companions IS NULL OR companions_count <= max_companions)
);

CREATE INDEX trips_host_idx ON trips (host_id);

-- ---------------------------------------------------------------------
-- Trip stops (the ordered route)
-- ---------------------------------------------------------------------
CREATE TABLE trip_stops (
    trip_id         bigint     NOT NULL REFERENCES trips (id) ON DELETE CASCADE,
    stop_seq        smallint   NOT NULL CHECK (stop_seq >= 1),
    station_id      bigint     NOT NULL REFERENCES stations (id),
    stop_type       stop_type  NOT NULL,
    arrival_date    date,                 -- NULL only for the origin
    departure_date  date,                 -- NULL only for the final destination
    -- Copy of "trips.status = 'published'", kept in step by triggers below.
    -- Lets search filter open trips inside the index, without reading trips.
    is_open         boolean    NOT NULL DEFAULT false,
    PRIMARY KEY (trip_id, stop_seq),

    CONSTRAINT stop_dates_match_type CHECK (
        CASE stop_type
            WHEN 'origin'      THEN arrival_date IS NULL     AND departure_date IS NOT NULL
            WHEN 'destination' THEN arrival_date IS NOT NULL AND departure_date IS NULL
            ELSE                    arrival_date IS NOT NULL AND departure_date IS NOT NULL
        END
    ),
    CONSTRAINT stop_departs_after_arrival CHECK (departure_date >= arrival_date),
    CONSTRAINT origin_is_first CHECK ((stop_type = 'origin') = (stop_seq = 1))
);

-- Exactly one origin and one destination per trip.
CREATE UNIQUE INDEX trip_stops_one_destination ON trip_stops (trip_id) WHERE stop_type = 'destination';

-- Search indexes. Every search starts from "which stops are at station X on date D".
--   Origin-side lookups use departure_date, destination-side lookups use arrival_date.
--   The INCLUDE columns make these index-only scans.
--   Partial on is_open: only trips open for companions are indexed, so drafts,
--   cancelled and completed trips never slow search down, however many pile up.
CREATE INDEX trip_stops_depart_idx ON trip_stops (station_id, departure_date)
    INCLUDE (trip_id, stop_seq, stop_type) WHERE is_open AND departure_date IS NOT NULL;
CREATE INDEX trip_stops_arrive_idx ON trip_stops (station_id, arrival_date)
    INCLUDE (trip_id, stop_seq, stop_type) WHERE is_open AND arrival_date IS NOT NULL;

-- Keep trip_stops.is_open in step with trips.status.
CREATE FUNCTION stops_inherit_open() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.is_open := EXISTS (SELECT 1 FROM trips WHERE id = NEW.trip_id AND status = 'published');
    RETURN NEW;
END $$;

CREATE TRIGGER trip_stops_set_open
    BEFORE INSERT OR UPDATE OF trip_id ON trip_stops
    FOR EACH ROW EXECUTE FUNCTION stops_inherit_open();

CREATE FUNCTION trip_status_to_stops() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE trip_stops SET is_open = (NEW.status = 'published')
    WHERE trip_id = NEW.id AND is_open IS DISTINCT FROM (NEW.status = 'published');
    RETURN NULL;
END $$;

CREATE TRIGGER trips_status_sync
    AFTER UPDATE OF status ON trips
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION trip_status_to_stops();
-- Used for the "later stop on the same trip is at the destination" probe.
CREATE INDEX trip_stops_trip_station_idx ON trip_stops (trip_id, station_id) INCLUDE (stop_seq, stop_type);

-- ---------------------------------------------------------------------
-- Whole-route validation (runs once per transaction, after all stops are written)
--   * stop_seq is contiguous 1..N
--   * stop 1 is the origin, stop N is the destination
--   * dates never go backwards along the route
-- ---------------------------------------------------------------------
CREATE FUNCTION validate_trip_route() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    v_trip_id bigint := COALESCE(NEW.trip_id, OLD.trip_id);
    v_count   int;
    v_max     int;
    v_bad     int;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM trips WHERE id = v_trip_id) THEN
        RETURN NULL;                       -- trip deleted, cascade in progress
    END IF;

    SELECT count(*), max(stop_seq) INTO v_count, v_max
    FROM trip_stops WHERE trip_id = v_trip_id;

    IF v_count = 0 THEN RETURN NULL; END IF;

    IF v_count < 2 OR v_count <> v_max THEN
        RAISE EXCEPTION 'trip %: stops must be numbered 1..N with N >= 2', v_trip_id;
    END IF;

    IF NOT EXISTS (SELECT 1 FROM trip_stops
                   WHERE trip_id = v_trip_id AND stop_seq = v_max AND stop_type = 'destination') THEN
        RAISE EXCEPTION 'trip %: last stop must be the destination', v_trip_id;
    END IF;

    -- arrival at stop k must not be before departure from stop k-1
    SELECT count(*) INTO v_bad
    FROM trip_stops cur
    JOIN trip_stops prev ON prev.trip_id = cur.trip_id AND prev.stop_seq = cur.stop_seq - 1
    WHERE cur.trip_id = v_trip_id AND cur.arrival_date < prev.departure_date;

    IF v_bad > 0 THEN
        RAISE EXCEPTION 'trip %: stop dates go backwards along the route', v_trip_id;
    END IF;

    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER trip_stops_validate_route
    AFTER INSERT OR UPDATE OR DELETE ON trip_stops
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION validate_trip_route();

-- ---------------------------------------------------------------------
-- One row per trip with its endpoints: keeps search queries short.
-- ---------------------------------------------------------------------
CREATE VIEW trip_summary AS
SELECT t.id              AS trip_id,
       t.status,
       t.host_id,
       t.title,
       t.max_companions,
       t.companions_count,
       o.station_id      AS origin_station_id,
       os.name           AS origin_name,
       o.departure_date  AS trip_departure_date,
       d.station_id      AS destination_station_id,
       ds.name           AS destination_name,
       d.arrival_date    AS trip_arrival_date,
       d.stop_seq        AS stop_count
FROM trips t
JOIN trip_stops o  ON o.trip_id = t.id AND o.stop_seq = 1
JOIN trip_stops d  ON d.trip_id = t.id AND d.stop_type = 'destination'
JOIN stations   os ON os.id = o.station_id
JOIN stations   ds ON ds.id = d.station_id;

-- ---------------------------------------------------------------------
-- Join requests: a traveller asks to join a hosted trip.
--   join_seq / leave_seq record which part of the route they want to
--   travel together (e.g. only Delhi -> Mumbai of a longer trip).
--   Either can be NULL when the traveller searched by one end only.
-- ---------------------------------------------------------------------
CREATE TABLE trip_join_requests (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    trip_id       bigint      NOT NULL REFERENCES trips (id) ON DELETE CASCADE,
    traveller_id  bigint      NOT NULL,          -- FK to users(id)
    join_seq      smallint,
    leave_seq     smallint,
    status        join_status NOT NULL DEFAULT 'pending',
    message       text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    responded_at  timestamptz,
    FOREIGN KEY (trip_id, join_seq)  REFERENCES trip_stops (trip_id, stop_seq),
    FOREIGN KEY (trip_id, leave_seq) REFERENCES trip_stops (trip_id, stop_seq),
    CHECK (leave_seq > join_seq)
);

-- One live request per traveller per trip (they can re-request after declining/withdrawing).
CREATE UNIQUE INDEX join_requests_one_active
    ON trip_join_requests (trip_id, traveller_id) WHERE status IN ('pending', 'accepted');
CREATE INDEX join_requests_trip_idx      ON trip_join_requests (trip_id, status);
CREATE INDEX join_requests_traveller_idx ON trip_join_requests (traveller_id, status);

-- Keep trips.companions_count equal to the number of accepted requests.
CREATE FUNCTION sync_companions_count() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    was_in boolean := TG_OP IN ('UPDATE', 'DELETE') AND OLD.status = 'accepted';
    now_in boolean := TG_OP IN ('UPDATE', 'INSERT') AND NEW.status = 'accepted';
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.trip_id <> NEW.trip_id THEN
        RAISE EXCEPTION 'a join request cannot move to another trip';
    END IF;
    IF now_in AND NOT was_in THEN
        UPDATE trips SET companions_count = companions_count + 1 WHERE id = NEW.trip_id;
    ELSIF was_in AND NOT now_in THEN
        UPDATE trips SET companions_count = companions_count - 1 WHERE id = OLD.trip_id;
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER join_requests_sync_count
    AFTER INSERT OR UPDATE OF status OR DELETE ON trip_join_requests
    FOR EACH ROW EXECUTE FUNCTION sync_companions_count();

COMMIT;
