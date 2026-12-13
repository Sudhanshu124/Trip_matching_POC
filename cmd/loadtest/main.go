// Command loadtest simulates many travellers and hosts using the API at once
// and reports throughput and latency per operation. It writes a Markdown report.
//
//	go run ./cmd/loadtest -url http://localhost:8080 -c 50 -d 30s
//
// Default mix (weights): busiest-route searches 10, random-route searches 5,
// origin-only 2, destination-only 2, join requests 3, accepts 1. It is meant
// for the dataset from db/03_seed_large.sql (Delhi = station 1, Mumbai = 2,
// trips from 2027-01-01 over 90 days).
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"
)

type op struct {
	name, label string
	weight      int
}

var ops = []op{
	{"hot", "Search: busiest route (Delhi <-> Mumbai)", 10},
	{"random", "Search: random origin + destination", 5},
	{"origin", "Search: origin only", 2},
	{"dest", "Search: destination only", 2},
	{"join", "Send a join request", 3},
	{"accept", "Accept a join request", 1},
}

type sample struct {
	op     int
	dur    time.Duration
	status int // 0 = transport error
}

type stats struct {
	MaxStationID     int64 `json:"max_station_id"`
	MaxTripID        int64 `json:"max_trip_id"`
	OpenTrips        int64 `json:"open_trips"`
	MaxJoinRequestID int64 `json:"max_join_request_id"`
}

func main() {
	base := flag.String("url", "http://localhost:8080", "API base URL")
	conc := flag.Int("c", 50, "simultaneous users")
	dur := flag.Duration("d", 30*time.Second, "test length (after warm-up)")
	warm := flag.Duration("warmup", 5*time.Second, "warm-up, not measured")
	mix := flag.String("mix", "", `operation weights, e.g. "hot=10,random=5,origin=2,dest=2,join=3,accept=1"`)
	from := flag.String("from", "2027-01-01", "first travel date in the data")
	days := flag.Int("days", 90, "number of travel days in the data")
	reportDir := flag.String("report", "reports", "folder for the Markdown report (empty = none)")
	flag.Parse()

	if *mix != "" {
		for _, kv := range strings.Split(*mix, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
			w, err := strconv.Atoi(v)
			found := false
			for i := range ops {
				if ops[i].name == k && err == nil {
					ops[i].weight, found = w, true
				}
			}
			if !found {
				fail("bad -mix entry %q", kv)
			}
		}
	}
	start0, err := time.Parse("2006-01-02", *from)
	if err != nil {
		fail("bad -from date: %v", err)
	}

	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{MaxIdleConns: *conc * 2, MaxIdleConnsPerHost: *conc * 2, MaxConnsPerHost: *conc * 2},
	}
	var st stats
	if err := getJSON(client, *base+"/stats", &st); err != nil {
		fail("cannot reach %s/stats: %v (is the API running?)", *base, err)
	}
	if st.MaxTripID == 0 || st.MaxStationID < 3 {
		fail("the database looks empty: load data first (make seed-large)")
	}

	totalW := 0
	for _, o := range ops {
		totalW += o.weight
	}
	if totalW == 0 {
		fail("all operation weights are zero")
	}

	fmt.Printf("Load test: %d simultaneous users, %s warm-up + %s measured, against %s\n", *conc, *warm, *dur, *base)
	fmt.Printf("Data: %d trips (%d open), %d stations, %d join requests\n\n", st.MaxTripID, st.OpenTrips, st.MaxStationID, st.MaxJoinRequestID)

	var measuring atomic.Bool
	var stop atomic.Bool
	results := make([][]sample, *conc)
	var wg sync.WaitGroup
	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(time.Now().UnixNano() + int64(w)))
			for !stop.Load() {
				i := pick(rng, totalW)
				t0 := time.Now()
				status := do(client, *base, ops[i].name, rng, st, start0, *days)
				if measuring.Load() {
					results[w] = append(results[w], sample{i, time.Since(t0), status})
				}
			}
		}(w)
	}
	time.Sleep(*warm)
	measuring.Store(true)
	t0 := time.Now()
	time.Sleep(*dur)
	measuring.Store(false)
	elapsed := time.Since(t0)
	stop.Store(true)
	wg.Wait()

	report := summarize(results, elapsed)
	printTable(os.Stdout, report, elapsed)

	if *reportDir != "" {
		path, err := writeMarkdown(*reportDir, report, elapsed, *conc, *warm, *dur, *base, st)
		if err != nil {
			fmt.Println("could not write report:", err)
		} else {
			fmt.Println("\nReport written to", path)
		}
	}
}

func pick(rng *rand.Rand, total int) int {
	n := rng.Intn(total)
	for i, o := range ops {
		if n < o.weight {
			return i
		}
		n -= o.weight
	}
	return len(ops) - 1
}

// do performs one operation and returns the HTTP status (0 on transport error).
func do(c *http.Client, base, name string, rng *rand.Rand, st stats, from time.Time, days int) int {
	date := from.AddDate(0, 0, rng.Intn(days)).Format("2006-01-02")
	station := func() int64 { return 1 + rng.Int63n(st.MaxStationID) }
	switch name {
	case "hot":
		o, d := 1, 2
		if rng.Intn(2) == 0 {
			o, d = 2, 1
		}
		return get(c, fmt.Sprintf("%s/search?origin=%d&destination=%d&date=%s", base, o, d, date))
	case "random":
		o, d := station(), station()
		for d == o {
			d = station()
		}
		return get(c, fmt.Sprintf("%s/search?origin=%d&destination=%d&date=%s", base, o, d, date))
	case "origin":
		return get(c, fmt.Sprintf("%s/search?origin=%d&date=%s", base, station(), date))
	case "dest":
		return get(c, fmt.Sprintf("%s/search?destination=%d&date=%s", base, station(), date))
	case "join":
		trip := 1 + rng.Int63n(st.MaxTripID)
		body := fmt.Sprintf(`{"traveller_id":%d,"join_seq":1,"leave_seq":2}`, 50_000_000+rng.Int63n(1_000_000_000))
		return send(c, "POST", fmt.Sprintf("%s/trips/%d/join-requests", base, trip), body)
	case "accept":
		if st.MaxJoinRequestID == 0 {
			return get(c, base+"/health")
		}
		req := 1 + rng.Int63n(st.MaxJoinRequestID)
		return send(c, "PATCH", fmt.Sprintf("%s/join-requests/%d", base, req), `{"status":"accepted"}`)
	}
	return 0
}

func get(c *http.Client, url string) int {
	resp, err := c.Get(url)
	return finish(resp, err)
}

func send(c *http.Client, method, url, body string) int {
	req, _ := http.NewRequest(method, url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.Do(req)
	return finish(resp, err)
}

func finish(resp *http.Response, err error) int {
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func getJSON(c *http.Client, url string, v any) error {
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// ---------------------------------------------------------------- reporting

type row struct {
	label                       string
	count, ok, rejected, errors int
	perSec                      float64
	p50, p95, p99, max          time.Duration
}

func summarize(results [][]sample, elapsed time.Duration) []row {
	per := make([][]time.Duration, len(ops))
	rows := make([]row, len(ops)+1)
	var all []time.Duration
	for i, o := range ops {
		rows[i].label = o.label
	}
	rows[len(ops)].label = "All operations"
	for _, rs := range results {
		for _, s := range rs {
			r := &rows[s.op]
			r.count++
			switch {
			case s.status >= 200 && s.status < 300:
				r.ok++
			case s.status == 404 || s.status == 409:
				r.rejected++ // expected business outcomes: trip full / closed, request already handled
			default:
				r.errors++
			}
			per[s.op] = append(per[s.op], s.dur)
			all = append(all, s.dur)
		}
	}
	fill := func(r *row, d []time.Duration) {
		sort.Slice(d, func(a, b int) bool { return d[a] < d[b] })
		r.perSec = float64(r.count) / elapsed.Seconds()
		if len(d) > 0 {
			r.p50, r.p95, r.p99, r.max = pct(d, 50), pct(d, 95), pct(d, 99), d[len(d)-1]
		}
	}
	for i := range ops {
		fill(&rows[i], per[i])
	}
	tot := &rows[len(ops)]
	for i := range ops {
		tot.count += rows[i].count
		tot.ok += rows[i].ok
		tot.rejected += rows[i].rejected
		tot.errors += rows[i].errors
	}
	fill(tot, all)
	return rows
}

func pct(d []time.Duration, p float64) time.Duration {
	i := int(float64(len(d)-1) * p / 100)
	return d[i]
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d.Microseconds())/1000) }

func printTable(f *os.File, rows []row, elapsed time.Duration) {
	tw := tabwriter.NewWriter(f, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "Operation\tRequests\tPer second\tp50 ms\tp95 ms\tp99 ms\tMax ms\tRejected\tErrors\t")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%d\t%.0f\t%s\t%s\t%s\t%s\t%d\t%d\t\n", r.label, r.count, r.perSec, ms(r.p50), ms(r.p95), ms(r.p99), ms(r.max), r.rejected, r.errors)
	}
	tw.Flush()
	fmt.Println("\nRejected = expected business answers (trip full or closed, duplicate request). Errors = anything else.")
}

func writeMarkdown(dir string, rows []row, elapsed time.Duration, conc int, warm, dur time.Duration, base string, st stats) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	now := time.Now()
	path := filepath.Join(dir, "loadtest-"+now.Format("2006-01-02-150405")+".md")
	var b strings.Builder
	fmt.Fprintf(&b, "# Load test report\n\n%s\n\n", now.Format("2 January 2006, 15:04 MST"))
	fmt.Fprintf(&b, "| Setting | Value |\n|---|---|\n")
	fmt.Fprintf(&b, "| API | %s |\n| Simultaneous users | %d |\n| Measured for | %s (after %s warm-up) |\n", base, conc, dur, warm)
	fmt.Fprintf(&b, "| Trips in database | %d (%d open) |\n| Stations | %d |\n| Join requests before test | %d |\n", st.MaxTripID, st.OpenTrips, st.MaxStationID, st.MaxJoinRequestID)
	fmt.Fprintf(&b, "| Load tester machine | %s/%s, %d CPU cores |\n\n", runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	tot := rows[len(rows)-1]
	fmt.Fprintf(&b, "**Summary:** %.0f operations per second; half finished within %s ms and 99%% within %s ms. %d errors.\n\n",
		tot.perSec, ms(tot.p50), ms(tot.p99), tot.errors)
	fmt.Fprintf(&b, "| Operation | Requests | Per second | p50 ms | p95 ms | p99 ms | Max ms | Rejected | Errors |\n|---|--:|--:|--:|--:|--:|--:|--:|--:|\n")
	for _, r := range rows {
		label := r.label
		if r.label == "All operations" {
			label = "**All operations**"
		}
		fmt.Fprintf(&b, "| %s | %d | %.0f | %s | %s | %s | %s | %d | %d |\n", label, r.count, r.perSec, ms(r.p50), ms(r.p95), ms(r.p99), ms(r.max), r.rejected, r.errors)
	}
	b.WriteString(`
**How to read this**

- p50 / p95 / p99: half, 95% and 99% of requests finished within this time. p99 is what your slowest users feel.
- Times are measured from the load tester, so they include HTTP and queueing, not just the database.
- Rejected: expected business answers, such as accepting on a full trip (409) or a trip that is closed. They are not failures.
- Errors: timeouts, 5xx responses or connection failures. This should be 0.
- When the load tester, API and database share one machine they compete for CPU; numbers on a dedicated database server will be better.
`)
	return path, os.WriteFile(path, []byte(b.String()), 0o644)
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	os.Exit(1)
}
