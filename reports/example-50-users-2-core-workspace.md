# Load test report

13 December 2026, 13:13 IST

| Setting | Value |
|---|---|
| API | http://localhost:8080 |
| Simultaneous users | 50 |
| Measured for | 30s (after 5s warm-up) |
| Trips in database | 300000 (225000 open) |
| Stations | 200 |
| Join requests before test | 1500000 |
| Load tester machine | linux/amd64, 2 CPU cores |

**Summary:** 191 operations per second; half finished within 191.1 ms and 99% within 1091.2 ms. 0 errors.

| Operation | Requests | Per second | p50 ms | p95 ms | p99 ms | Max ms | Rejected | Errors |
|---|--:|--:|--:|--:|--:|--:|--:|--:|
| Search: busiest route (Delhi <-> Mumbai) | 2570 | 86 | 215.1 | 747.0 | 1125.8 | 1937.0 | 0 | 0 |
| Search: random origin + destination | 1221 | 41 | 171.3 | 706.1 | 1030.1 | 1860.9 | 0 | 0 |
| Search: origin only | 505 | 17 | 176.0 | 636.3 | 977.7 | 1469.4 | 0 | 0 |
| Search: destination only | 440 | 15 | 187.2 | 663.4 | 907.5 | 1304.5 | 0 | 0 |
| Send a join request | 760 | 25 | 158.6 | 724.4 | 1040.7 | 1323.3 | 206 | 0 |
| Accept a join request | 247 | 8 | 166.1 | 634.5 | 783.6 | 1458.9 | 0 | 0 |
| **All operations** | 5743 | 191 | 191.1 | 716.7 | 1091.2 | 1937.0 | 206 | 0 |

**How to read this**

- p50 / p95 / p99: half, 95% and 99% of requests finished within this time. p99 is what your slowest users feel.
- Times are measured from the load tester, so they include HTTP and queueing, not just the database.
- Rejected: expected business answers, such as accepting on a full trip (409) or a trip that is closed. They are not failures.
- Errors: timeouts, 5xx responses or connection failures. This should be 0.
- When the load tester, API and database share one machine they compete for CPU; numbers on a dedicated database server will be better.
