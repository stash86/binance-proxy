# Binance Proxy improvement scan

Reviewed `ac0c0df` on 2026-12-19. This report covers the Go services, HTTP handlers, command, tests, CI, packaging and operator documentation. The scan left the implementation unchanged.

**Start with response integrity.** A client can receive a failure for an operation that succeeded, data from the wrong market, or stale quotes labeled as live. Put the reproductions below into CI before changing the proxy.

| Priority | Findings | Focus |
| --- | --- | --- |
| High | BPX-01 through BPX-06 | Response integrity, rate limits and restart control |
| Next | BPX-07 through BPX-17 | Recovery, API compatibility, health and forwarding |
| Policy decision | BPX-18 | Fresh candle reads during REST backoff |
| Resource use | BPX-19 through BPX-22 | Worker lifetime and measured allocations |
| Development | BPX-23 through BPX-25 | CI, Go compatibility and setup |

## High priority

### BPX-01 · Preserve successful upstream responses when throttling

**Fixed locally on 2026-12-19.** High weight now pauses future requests while preserving the completed response and publishing successful exchange-info refreshes. Synthetic 429 responses drop the discarded body's encoding, validators, digests and trailers.

**Regression coverage.** A mock `POST /api/v3/order` with `X-MBX-USED-WEIGHT-1M: 1100` now returns the original HTTP 200 and `{"orderId":123}`. Previously the client received HTTP 429 with `{}`, risking a duplicate retry. Tests also verify local backoff, forwarding after reset, Futures metadata refresh and replacement of a gzip-tagged 429.

`internal/handler/handler.go:335-365` · `internal/service/ban_detector.go:153-184` · `internal/service/exchangeinfo.go:175-183`

### BPX-02 · Match cache reads to the market and complete request

**Fixed locally on 2026-12-19.** Spot and Futures paths on the wrong listener now return HTTP 400 before cache lookup or forwarding. On the correct listener, requests outside the cache's supported method, query and response format use REST. This covers filtered exchange info, time zones, duplicate or malformed parameters, alternate timestamp units and binary responses.

**Regression coverage.** Tests exercise all four cache types with cold and warm data. They verify that unsupported requests skip cache reads and reach the correct host with their method, raw query, format headers and body intact. Supported requests still hit warm caches. See the [routing rules](README.md) and [Binance Spot REST contract](https://github.com/binance/binance-spot-api-docs/blob/master/rest-api.md).

`internal/handler/handler.go:102-166` · `internal/handler/exchangeinfo.go:10-20` · `internal/handler/kline.go:86-104` · `internal/handler/depth.go:25-37` · `internal/handler/ticker.go:34-37` · `internal/handler/cache_test.go`

### BPX-03 · Expire stale depth, ticker and book data independently

**Fixed locally on 2026-12-19.** Depth and 24-hour ticker requests fall back to REST after 5 and 10 seconds respectively without fresh data. Book quotes expire after 5 seconds and cannot override a more recent ticker. Each feed reconnects independently after a stall. See [depth and ticker freshness](README.md#depth-and-ticker-freshness).

**Regression coverage.** One read per minute for ten simulated minutes no longer keeps silent feeds fresh. A recovered ticker returns 199/201 even with an old 99.50/100.50 book. Tests also cover delayed events, open sockets that stop sending updates, late callbacks during reconnect and a quiet book alongside a healthy ticker.

`internal/service/quote.go` · `internal/service/depth.go:59-95` · `internal/service/ticker.go:86-143` · `internal/service/quote_test.go`

### BPX-04 · Honor rate limits during candle history downloads

**Fixed locally on 2026-12-19.** Spot and Futures candle downloads now pass each HTTP response to the market's detector before the SDK consumes it. A 418 or 429 pauses further history downloads. A successful high-weight response still supplies history. See [candle recovery](docs/candle-recovery.md).

**Regression coverage.** Mock 418 and 429 responses with `Retry-After: 73` previously triggered retries after 1–2 seconds. Tests now verify zero further calls throughout the wait and successful recovery at the deadline on both markets. They also cover millisecond ban deadlines in 418 bodies, requests queued behind the limiter, weight tracking and counting each connection error once.

`internal/service/kline.go:191-278` · `internal/service/ban_detector.go:95-149` · `internal/service/ban_detector.go:212-220` · `internal/service/kline_recovery_test.go:57-199`

### BPX-05 · Keep rate-limit deadlines in force across concurrent requests

**Fixed locally on 2026-12-19.** Forwarding and exchange-info refreshes now recheck the market's block after waiting for capacity, matching BPX-04's candle history check. Overlapping responses preserve the latest deadline. `Retry-After` rounds up to whole seconds, while `X-Backoff-Until` and `/status` retain fractional seconds. Connection-error backoff caps at ten minutes before the shift can overflow.

**Regression coverage.** Queued requests on both markets make zero upstream calls during a block, and skipped refreshes preserve the previous snapshot. A one-second 429 arriving 1.5 seconds into a 600-second ban reports 599 seconds remaining. Tests also cover deadline extensions, subsecond waits and 100 consecutive backoff escalations per market.

`internal/handler/handler.go:264-280` · `internal/handler/handler.go:313-341` · `internal/service/kline.go:220-236` · `internal/service/exchangeinfo.go:144-169` · `internal/service/ban_detector.go:308-344`

### BPX-06 · Restrict restart access and drain both listeners

**Fixed locally on 2026-12-19.** Restart is disabled by default. Setting `BPX_RESTART_TOKEN` enables authenticated `POST /restart` on each enabled listener. Main handles one shared request, drains both HTTP servers concurrently for up to five seconds, then exits with code 1 for the supervisor. See [restart configuration](README.md#-restart-endpoint).

**Regression coverage.** Tests reject disabled, unauthenticated and wrong-method requests. Two simultaneous authorized requests receive HTTP 202 while both listeners stop accepting connections and finish existing work. Tests also cover forced closure at the drain deadline and normal signal shutdown. Isolated process checks with Binance downloads disabled verified exit code 1 for restart and 0 for SIGTERM.

`internal/handler/restart.go` · `internal/handler/handler.go:79-106` · `cmd/binance-proxy/main.go:35-108` · `cmd/binance-proxy/main.go:212-223` · `internal/handler/restart_test.go` · `cmd/binance-proxy/shutdown_test.go`

## Data quality and recovery

### BPX-07 · Bound history repair when REST keeps returning old candles

**Fixed locally on 2026-12-19.** Repeated history downloads now share one 30-second recovery window. Old or empty REST results and transient failures use the same jittered retry schedule per series. Only a newer WebSocket event that confirms usable history ends recovery and resets the delay. See [candle recovery](docs/candle-recovery.md).

**Regression coverage.** With one event per second and REST history two candles behind, the original Futures reproduction dropped from 40 history calls to 5 in 40 simulated seconds. Spot and Futures tests verify that the watchdog stops the connection at 30 seconds after 4–5 calls. Tests also cover eventual recovery, buffered events and late updates to unfinished candles.

`internal/service/kline.go:225-311` · `internal/service/kline.go:334-377` · `internal/service/kline.go:429-445` · `internal/tool/iterator.go:55-69` · `internal/service/kline_recovery_test.go:321-489`

### BPX-08 · Check continuity inside downloaded history

**Fixed locally on 2026-12-19.** Spot and Futures now check every downloaded candle before caching history. Each candle must open one millisecond after the previous close. The proxy discards the entire download on a gap, overlap, duplicate, reversed row or close before open. Requests use the existing REST fallback while BPX-07 limits retries. See [candle recovery](docs/candle-recovery.md).

**Regression coverage.** A newer event for T can no longer make a series containing only T−2 minutes and T appear `fresh`. Both markets reject repeated invalid downloads and resume cached reads after complete history and a newer event arrive. A three-candle monthly history spanning leap-year February remains usable.

`internal/service/kline.go:51-54` · `internal/service/kline.go:297-321` · `internal/service/kline.go:361-367` · `internal/service/kline_recovery_test.go:491-586`

### BPX-09 · Generate synthetic candles only for the current interval

**Fixed locally on 2026-12-19.** Synthetic candles use the requested interval. Monthly candles close one millisecond before the next UTC month. Cache reads, HTTP responses and `/status/klines` now end the five-second grace as soon as a full candle has been missed. See [candle recovery](docs/candle-recovery.md).

**Regression coverage.** Synthetic February candles close on February 28 in 2026 and February 29 in 2024. A finalized 0–999 ms candle remains eligible through 1,999 ms and requires REST at 2,000 ms and 5,400 ms with synthetic candles enabled or disabled. Tests also verify that expired events cannot renew the watchdog.

`internal/handler/kline.go:120-132` · `internal/handler/kline.go:159-173` · `internal/service/kline.go:44-65` · `internal/handler/kline_test.go:186-270` · `internal/service/kline_status_test.go:104-132`

### BPX-10 · Validate exchange metadata before publishing it

**Reproduced.** An HTTP 200 maintenance page replaced a valid exchange-info snapshot. The refresh returned no error and subsequent reads served HTML under a JSON content type. Conversely, repeated failed refreshes leave the previous snapshot available indefinitely, with no age indicator.

Validate the JSON object and expected symbols array before swapping the snapshot. Keep the last successful payload on failure, expose its age, and define a maximum age for normal cache reads. Test malformed 200, empty 204 and repeated failed refreshes.

`internal/service/exchangeinfo.go:94-103` · `internal/service/exchangeinfo.go:194-213` · `internal/handler/exchangeinfo.go:23-27`

### BPX-11 · Include bid and ask quantities in cached Spot tickers

**Reproduced.** Decoding a cached response into the pinned SDK's `PriceChangeStats` gave empty `bidQty` and `askQty`, even though the book event contained both. The [full REST ticker](https://github.com/binance/binance-spot-api-docs/blob/master/rest-api.md#24hr-ticker-price-change-statistics) includes them.

Return each quantity with its price from the same selected event. Test both the market-stat-only and fresh-book paths. BPX-03 corrected the README's description of the source of `lastPrice`.

`internal/service/ticker.go:29-57` · `internal/service/ticker.go:86-143` · `README.md:107`

## Request handling and operations

### BPX-12 · Make health reporting reflect actual failures and recovery

**Reproduced.** After 101 mocked HTTP 502 responses, `/status` reported 102 requests including the probe, zero errors and `healthy=true`. Production code never calls `RecordError`. The tracker can mark itself unhealthy but cannot recover automatically on successes. The documented HTTP-only health check cannot see a false JSON health flag.

Record one terminal outcome per request, distinguish client errors from service failures, and recompute health on success as well as failure. Separate liveness from readiness. Test failure and recovery across the documented threshold, including the response used by the container probe.

`internal/handler/handler.go:71-73` · `internal/handler/handler.go:359-376` · `internal/handler/handler.go:437-464` · `internal/service/status.go:89-118` · `README.md:234-239`

### BPX-13 · Apply one cancellation and timeout budget to forwarding

**Reproduced.** A canceled request waited ten simulated seconds behind an exhausted limiter. The outbound transport saw no deadline despite the configured 60-second client timeout. Waiting uses the handler context, and the proxy calls the transport directly, bypassing `http.Client.Timeout`.

Use a request context with an explicit deadline and shutdown cancellation for both the limiter and upstream I/O. Test cancellation while queued, delayed headers and a stalled body. Keep timed-out requests from consuming capacity after their callers leave.

`internal/handler/handler.go:114-129` · `internal/handler/handler.go:266-270` · `internal/handler/handler.go:287-305` · `internal/handler/handler.go:397-405`

### BPX-14 · Let interrupted response streams abort cleanly

**Reproduced with an HTTP recorder.** A 200 body interrupted after `{"abc":` acquired the suffix `Internal server error` while retaining status 200. The blanket recovery intercepts the reverse proxy's intentional [http.ErrAbortHandler](https://pkg.go.dev/net/http#ErrAbortHandler) panic.

Propagate that sentinel to the HTTP server. Only generate an error response while the headers remain uncommitted. Test a body reader returning bytes followed by an unexpected EOF.

`internal/handler/handler.go:387-394`

### BPX-15 · Correct Spot request weights

**Compared local function outputs with the [Binance Spot REST reference](https://github.com/binance/binance-spot-api-docs/blob/master/rest-api.md).** The limiter can admit more requests than its configured budget allows. The detector also counts only one unit per response when the upstream weight header is absent.

| Spot GET path | Local weight | Documented weight |
| --- | ---: | ---: |
| `/api/v3/trades` | 1 | 25 |
| `/api/v3/aggTrades` | 1 | 4 |
| `/api/v3/account` | 10 | 20 |
| `/api/v3/myTrades` without / with `orderId` | 10 / 10 | 20 / 5 |
| `/api/v3/openOrders` without / with `symbol` | 1 / 1 | 80 / 6 |

Extend the existing weight table and its parameterized tests. Reuse the calculated cost for missing-header estimates. Keep the local safety budget configurable independently of per-endpoint costs.

`internal/service/limiter.go:37-75` · `internal/service/ban_detector.go:255-296` · `internal/service/limiter_test.go:15-60`

### BPX-16 · Pace reconnects for every feed

**Code review.** Only candle dials use the connection limiter. Each Spot ticker opens two sockets, and depth opens another. The [Spot connection limit](https://github.com/binance/binance-spot-api-docs/blob/master/web-socket-streams.md#websocket-limits) applies across streams on the IP.

BPX-03 added jittered retry delays to depth and both ticker connections. Budget each dial with the connection limiter and verify that repeated immediate disconnects retain backoff until a sustained healthy run resets it.

`internal/service/quote.go:89-133` · `internal/service/limiter.go:23-35` · `internal/service/kline.go:84-110`

### BPX-17 · Keep signed query parameters out of logs

**Reproduced using a dummy value.** With `--always-show-forwards`, an info-level log included the sample `signature` parameter. Debug logging also formats the entire request URI. The README asks users to share logs in issue reports.

Log the method and path with an allowlist of useful public fields. Keep the outgoing query intact. Test captured logs at each verbosity and remind users to remove sensitive data before sharing, following [OWASP logging guidance](https://cheatsheetseries.owasp.org/cheatsheets/Logging_Cheat_Sheet.html#data-to-exclude).

`internal/handler/handler.go:99-100` · `internal/handler/handler.go:259-264` · `README.md:503-505`

### BPX-18 · Decide how REST backoff affects fresh candle reads

**Policy choice, reproduced behavior.** During a simulated REST block, `/status/klines` correctly reported a fresh, ready series. Reading that series returned 429 before cache lookup, while exchange info continued to serve its cache. This difference matters to clients that rely on cached data during throttling.

Consider serving already active, fresh candle series without starting subscriptions or sending any REST request. Keep returning 429 on misses. If the intention is to block all candle reads, document it and distinguish cache freshness from request availability in diagnostics.

`internal/handler/kline.go:29-49` · `internal/service/service.go:184-197` · `internal/service/kline_status.go:63-65` · `docs/candle-recovery.md:91-95`

## Resource use and performance

### BPX-19 · Cancel unused workers after concurrent cache misses

**Reproduced.** A controlled test paused 32 concurrent depth lookups between a miss and insertion, installed a winning worker, then released the contenders. After removing the winner, 32 extra child contexts were still registered on the parent. Ticker and candle lookups use the same construction pattern.

Keep a reference to each candidate passed to `LoadOrStore` and call `Stop` on candidates that lose. Start only the winner. Test cancellation of the unused candidates separately from eviction of the winner.

`internal/service/service.go:165-172` · `internal/service/service.go:188-195` · `internal/service/service.go:204-211` · `internal/service/depth.go:44-49`

### BPX-20 · Copy only the requested candle window

**Measured.** Reading a warm 1,000-row series through `GetKlines` allocated about 168,193 bytes in 1,001 allocations per read before JSON encoding. The handler applies `limit` after this copy, so even a one-row request pays the full cost.

Pass the validated limit down to the read path, select the tail under the read lock and clone just that slice. Preserve snapshot isolation and final trimming after synthetic candle insertion. Benchmark limits 1, 500 and 1,000.

`internal/service/kline.go:331-343` · `internal/service/kline.go:486-500` · `internal/handler/kline.go:45-53` · `internal/handler/kline.go:116-144`

### BPX-21 · Reuse the reverse proxy's copy buffer across requests

**Measured.** An isolated get/copy/put loop using the current per-request pool took 34,682 bytes and five allocations per operation. A reused pool took 24 bytes and one allocation. Each request currently discards its own pool.

Initialize `sync.Pool.New` before sharing the pool. The current lazy assignment would race on concurrent first use. Keep the byte-slice adapter distinct from the JSON handlers' buffer pool. Verify concurrent forwarding under the race detector.

`internal/handler/handler.go:20-37` · `internal/handler/handler.go:317-334` · `internal/handler/pools.go:8-29`

### BPX-22 · Avoid a full exchange-info copy on every HTTP hit

**Measured.** A synthetic 1 MiB snapshot allocated about 1 MiB per `GetExchangeInfo` call. Every hit copies the payload under the read lock before writing it.

Consider a write-to-writer path for the handler. Capture the immutable snapshot under the lock, release the lock before writing, and keep copy semantics for callers that need mutable bytes. Test a slow writer concurrent with a refresh.

`internal/service/exchangeinfo.go:94-103` · `internal/service/exchangeinfo.go:206-209` · `internal/handler/exchangeinfo.go:9-26`

## Development and deployment

### BPX-23 · Run tests in CI and fail on formatting differences

**Workflow review and local checks.** CI runs lint and build with the test job commented out. Lint rewrites files before vetting. `gofmt -s -l .` reported `internal/handler/kline_test.go`. Baseline tests covered 0% of `reverseProxy`, `status`, `restart`, and the four main cache handler functions.

Enable package tests and a race job. Run the race job with CGO enabled because the Makefile exports `CGO_ENABLED=0`. Use a read-only formatting check in CI and keep formatting as an explicit local target. Start with mock transports and fake clocks for the six high-priority cases.

`.github/workflows/ci.yml:11-47` · `Makefile:14-15` · `Makefile:56-75` · `internal/handler/kline_test.go:126-129`

### BPX-24 · Migrate forwarding to the supported Go proxy API

**Staticcheck SA1019.** The handler uses the deprecated `Director` callback and checks it for nil immediately after construction. Use [httputil.ReverseProxy.Rewrite](https://pkg.go.dev/net/http/httputil#ReverseProxy) with explicit host and forwarding-header behavior. Verify that the upstream path and valid signed query bytes remain unchanged for both markets.

`internal/handler/handler.go:317-334` · `internal/handler/handler.go:380-385`

### BPX-25 · Fix the local run, install and container examples

**Reproduced locally.** `make run` expands its glob to include `main_test.go`, which `go run` rejects. The README's install path failed from this checkout because the module is named `binance-proxy`. Installing `./cmd/binance-proxy` to a temporary directory and invoking `--help` succeeded. Use the package path in the Makefile and document installation from a clone.

**Container configuration review.** The quick start omits [host port publishing](https://docs.docker.com/engine/network/port-publishing/). Show loopback mappings for local clients. The sample health checks require curl but neither Dockerfile installs it explicitly. Provide a probe included in both images and test it with Spot disabled as well as enabled.

`Makefile:40-42` · `go.mod:1-5` · `README.md:33-51` · `README.md:233-239` · `README.md:252-258` · `Dockerfile:10-15` · `Dockerfile.goreleaser:3-7`

## Verification and limits

- Go 1.26.4 on Linux amd64 with the pinned go-binance v2.8.12. Package build, CGO-disabled netgo build, `go vet ./...` and `go mod verify` passed.
- `go test -count=1 -coverprofile=/tmp/binance-proxy-cover.out ./...` and `go test -race -count=1 ./...` passed all five packages. Repeated runs covered 57.2–57.3% of statements overall, 40.3–40.5% in handlers and 63.6% in services. One concurrent lookup branch varied between runs at `internal/handler/intern.go:53-55`.
- Staticcheck 2026.2.2 was built in a temporary directory from cached modules because the installed binary predates Go 1.26. Besides the two production warnings above, it flagged three deliberate test inputs in `internal/handler/pools_test.go:37`, `internal/tool/iterator_test.go:95` and `internal/tool/iterator_test.go:138`.
- Additional reproductions used temporary Go test overlays with mocked transports, seeded caches, simulated time and a stubbed exit function. They are separate from the baseline suite and were not added to the project. Allocation figures are local microbenchmarks. Production throughput and latency remain unmeasured.
- No live Binance traffic, real orders, process restarts, Docker runs or release deployments were performed. API comparisons used published documentation. The frequency of these issues in production is unknown.
