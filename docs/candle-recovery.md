# Candle cache freshness and recovery

The spot and futures kline endpoints use the WebSocket cache only after REST
history has loaded and a newer, valid Binance kline event has arrived. Otherwise
they use the existing rate-limited REST forwarding path.

The cache accepts short histories, including a single candle. Each candle must
close at or after its open, and each following candle must open exactly one
millisecond after the preceding close. This works for calendar months of
different lengths. A gap, overlap, duplicate or reversed row causes the proxy
to discard the entire download and retry. Forwarded REST responses pass through
unchanged by this check.

A cached series becomes unavailable when:

- No accepted WebSocket update has arrived for more than 15 seconds, or the
  Binance event timestamp is more than 15 seconds old.
- The last candle has ended without a confirmed final update.
- The last candle ended more than 5 seconds ago, or the next candle has
  already ended, whichever comes first.
- The connection reports an error, is being replaced, or the service stops.

While waiting for the first update of the next interval, the proxy can serve
a finalized previous candle for up to 5 seconds. For `1s`, a candle covering
0–999 ms remains eligible through 1,999 ms. At 2,000 ms the cache becomes stale
and requests use REST, even with synthetic candles disabled.

During this grace period the proxy can append one zero-volume candle for the
current interval at the previous closing price. A monthly (`1M`) candle ends
one millisecond before the next UTC month begins. Use `--disable-fake-candles`
to return only exchange-provided candles.

The watchdog checks once a second. A new connection has 30 seconds from the
handshake to deliver fresh data. If a gap or missed final update invalidates a
confirmed series, the proxy starts a 30-second repair window and requests
history immediately. Repeated downloads cannot extend either deadline.
After 30 seconds without an accepted update, the proxy cancels the connection's
REST work, clears the cache, stops the socket, and waits for its callback to
finish before opening a replacement. Each connection loads up to 1,000 candles.

Connection and history retries use separate delays. Both grow through 2, 4, 8,
16, 32, and 60 seconds, with each wait randomly chosen between half and all of
that delay. Connection retries reset after a minute of continuously healthy
delivery. Each series uses one history retry sequence for transient failures,
empty or discontinuous histories and snapshots that leave a gap before the
incoming candle.
After empty or unusable history, the next valid event after the delay triggers
another download. A newer event that confirms the history can restore the cache
immediately. Only that confirmation resets the history retry delay.

History downloads share the market's REST rate-limit detector. HTTP 418 and
429 responses pause further downloads until the `Retry-After` deadline. For a
418 without that header, the detector checks the response body for a ban
expiry. The pause survives WebSocket reconnects. Once it expires, the next
valid event can trigger a new download. A successful download that reaches
the local weight threshold still supplies history for WebSocket confirmation.

Initial candle connections and reconnects share an allowance of one attempt
every 1.5 seconds per market type, per process, with an initial burst of one.
This spreads startup and recovery work; bringing up hundreds of distinct series
can take several minutes, during which requests may use REST. This limiter does
not account for depth/ticker connections, other processes, or other clients
sharing the public IP.

These thresholds apply to feed updates, including unchanged OHLCV values, rather
than the candle timeframe. A daily candle can therefore become unavailable
while its closing time is still hours away. Old, duplicate, or buffered events
cannot renew freshness. Clock comparisons use Binance event timestamps and the
host clock; hosts should keep their clocks synchronized.

REST forwarding can still fail or be rate-limited. Recovery does not substitute
old cache data for such failures. Time-bounded requests still bypass the cache.
This change does not introduce clustering or combined WebSocket subscriptions.

## Inspecting candle freshness

`GET /status/klines` reports the existing WS candle caches for that listener's
market (spot or futures). The existing `/status` response is unchanged.

```json
{
  "class": "SPOT",
  "ready": false,
  "total": 1,
  "fresh": 0,
  "stale": 1,
  "initializing": 0,
  "recovering": 0,
  "series": [
    {
      "symbol": "BTCUSDT",
      "interval": "1m",
      "state": "stale",
      "reason": "update_stale",
      "update_age_ms": 17000,
      "event_age_ms": 17100
    }
  ]
}
```

Each series uses the same freshness check as candle reads. `fresh` means its WS
cache is eligible; `stale` means it has expired, lacks a current candle, or has
stopped. `initializing` means initial history/WS confirmation is pending;
`recovering` means the cache was invalidated and repair/WS confirmation is
pending. The `reason` identifies the first failing condition, including
`no_history`, `rebuilding_history`, `awaiting_ws_event`, `update_stale`,
`event_stale`, `candle_not_current`, or `stopped`.

Ages describe the last accepted WS receipt and Binance event, not arbitrary
socket traffic. Unknown ages are `null`, including after recovery clears the
cache. Small negative ages from clock skew are reported as zero. Series are
sorted by symbol and interval. `ready` is true only when at least one series
exists and every series is fresh; an unused proxy returns zero counts and `[]`.

This diagnostic endpoint returns HTTP 200 even when data is stale; inspect its
JSON fields. Shutdown returns 503, and methods other than GET return 405.
Responses use `Cache-Control: no-store`. Polling does not start subscriptions,
download history, wait for initialization, or extend idle retention. It reports
WS cache freshness only; REST availability and bans remain visible in `/status`.
