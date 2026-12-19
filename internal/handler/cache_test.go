package handler

import (
	"binance-proxy/internal/service"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// Count reads even on a miss, since a lookup can start a real subscription.
type routingCache struct {
	*service.Service
	warm  bool
	reads int
}

func (c *routingCache) Klines(symbol, interval string) []*service.Kline {
	c.reads++
	if !c.warm {
		return nil
	}
	now := time.Now().UnixMilli()
	return []*service.Kline{testKline(now-1000, now+1000, "123")}
}

func (c *routingCache) Depth(symbol string) *service.Depth {
	c.reads++
	if !c.warm {
		return nil
	}
	return &service.Depth{LastUpdateID: 123}
}

func (c *routingCache) Ticker(symbol string) *service.Ticker24hr {
	c.reads++
	if !c.warm {
		return nil
	}
	return &service.Ticker24hr{Symbol: symbol}
}

func (c *routingCache) ExchangeInfo() []byte {
	c.reads++
	if !c.warm {
		return nil
	}
	return []byte(`{"symbols":[{"symbol":"BTCUSDT"},{"symbol":"ETHUSDT"}]}`)
}

func TestMarketMismatchNeverReadsOrForwards(t *testing.T) {
	useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
		t.Fatalf("wrong market forwarded to %s", req.URL)
		return nil, nil
	})
	for _, tc := range []struct {
		class service.Class
		path  string
	}{
		{service.SPOT, "/fapi/v1/klines?symbol=BTCUSDT&interval=1d"},
		{service.SPOT, "/fapi/v1/exchangeInfo"},
		{service.SPOT, "/fapi/v1/time"},
		{service.FUTURES, "/api/v3/depth?symbol=BTCUSDT"},
		{service.FUTURES, "/api/v3/ticker/24hr?symbol=BTCUSDT"},
		{service.FUTURES, "/api/v3/exchangeInfo?symbol=BTCUSDT"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			cache := &routingCache{warm: true}
			h := &Handler{ctx: context.Background(), class: tc.class, srv: cache}
			w := httptest.NewRecorder()
			h.Router(w, httptest.NewRequest(method, tc.path, nil))
			if w.Code != http.StatusBadRequest || cache.reads != 0 {
				t.Errorf("%s %s on %s: status %d, cache reads %d", method, tc.path, tc.class, w.Code, cache.reads)
			}
		}
	}
}

func TestMarketCacheRouting(t *testing.T) {
	oldSpot, oldFutures := service.SpotLimiter, service.FuturesLimiter
	service.SpotLimiter = rate.NewLimiter(rate.Inf, 1200)
	service.FuturesLimiter = rate.NewLimiter(rate.Inf, 2400)
	t.Cleanup(func() { service.SpotLimiter, service.FuturesLimiter = oldSpot, oldFutures })

	const (
		klines = "/api/v3/klines?symbol=BTCUSDT&interval=1d"
		depth  = "/fapi/v1/depth?symbol=BTCUSDT"
		ticker = "/api/v3/ticker/24hr?symbol=BTCUSDT"
		info   = "/api/v3/exchangeInfo"
	)
	tests := []struct {
		name, path string
		method     string
		body       string
		header     http.Header
		source     string // Empty means the request must bypass the cache entirely.
	}{
		{name: "spot klines", path: klines + "&limit=1", source: "websocket"},
		{name: "futures klines", path: "/fapi/v1/klines?interval=1m&symbol=ETHUSDT", source: "websocket"},
		{name: "spot depth", path: "/api/v3/depth?symbol=BTCUSDT&limit=10", source: "websocket"},
		{name: "futures depth", path: depth + "&limit=5", source: "websocket"},
		{name: "ticker", path: ticker, header: http.Header{"Accept": {"application/json"}}, source: "websocket"},
		{name: "spot info", path: info, header: http.Header{"Accept": {"*/*"}}, source: "cache"},
		{name: "futures info", path: "/fapi/v1/exchangeInfo", source: "cache"},
		{name: "futures ticker", path: "/fapi/v1/ticker/24hr?symbol=BTCUSDT"},
		{name: "unsupported interval", path: "/api/v3/klines?symbol=BTCUSDT&interval=2m"},
		{name: "unsupported futures depth", path: depth + "&limit=6"},
		{name: "spot depth with custom limit", path: "/api/v3/depth?symbol=BTCUSDT&limit=6", source: "websocket"},
		{name: "non GET", path: klines, method: http.MethodPost, body: "a=1&b=2"},
		{name: "GET body", path: ticker, body: "type=MINI"},
		{name: "filtered info", path: info + "?symbol=BTCUSDT"},
		{name: "encoded symbols", path: info + "?symbols=%5b%22BTCUSDT%22%5d&showPermissionSets=false"},
		{name: "futures info filter", path: "/fapi/v1/exchangeInfo?extra="},
		{name: "timezone", path: klines + "&timeZone=8"},
		{name: "duplicate interval", path: klines + "&interval=1m"},
		{name: "duplicate limit", path: klines + "&limit=1&limit=2"},
		{name: "duplicate symbol", path: depth + "&symbol=ETHUSDT"},
		{name: "duplicate encoded symbol", path: klines + "&%73ymbol=BTCUSDT"},
		{name: "duplicate depth limit", path: depth + "&limit=10&limit=10"},
		{name: "unknown depth option", path: depth + "&extra="},
		{name: "ticker option", path: ticker + "&type=MINI"},
		{name: "malformed option", path: ticker + "&type=%ZZ"},
		{name: "microseconds", path: klines, header: http.Header{"X-Mbx-Time-Unit": {"MICROSECOND"}}},
		{name: "SBE schema", path: info, header: http.Header{"X-Mbx-Sbe": {"1:0"}}},
		{name: "multiple formats", path: depth, header: http.Header{"Accept": {"application/json", "application/sbe"}}},
		{name: "JSON excluded", path: ticker, header: http.Header{"Accept": {"application/json;q=0"}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			class, host := service.SPOT, "api.binance.com"
			if strings.HasPrefix(tc.path, "/fapi/") {
				class, host = service.FUTURES, "fapi.binance.com"
			}
			for _, warm := range []bool{false, true} {
				cache := &routingCache{warm: warm}
				h := &Handler{ctx: context.Background(), class: class, srv: cache}
				req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
				if tc.header != nil {
					req.Header = tc.header.Clone()
				}
				calls := 0
				useProxyTestTransport(t, func(out *http.Request) (*http.Response, error) {
					calls++
					if out.Host != host || out.URL.Host != host || out.Method != req.Method || out.URL.RequestURI() != tc.path {
						t.Fatalf("unexpected upstream request: %s %s", out.Method, out.URL)
					}
					for name, values := range tc.header {
						if !slices.Equal(out.Header.Values(name), values) {
							t.Errorf("lost %s: %v", name, out.Header)
						}
					}
					if tc.body != "" {
						data, err := io.ReadAll(out.Body)
						if err != nil || string(data) != tc.body {
							t.Errorf("forwarded body %q, error %v", data, err)
						}
					}
					return &http.Response{Request: out, StatusCode: http.StatusOK, Header: make(http.Header),
						Body: io.NopCloser(strings.NewReader("upstream"))}, nil
				})
				w := httptest.NewRecorder()
				h.Router(w, req)
				wantReads := 0
				if tc.source != "" {
					wantReads = 1
				}
				if w.Code != http.StatusOK || cache.reads != wantReads {
					t.Fatalf("warm=%t: status %d, cache reads %d, want %d", warm, w.Code, cache.reads, wantReads)
				}
				if warm && tc.source != "" {
					if calls != 0 || w.Header().Get("Data-Source") != tc.source {
						t.Fatalf("expected %s cache hit, got %d upstream calls and %v", tc.source, calls, w.Header())
					}
				} else if calls != 1 || w.Body.String() != "upstream" {
					t.Fatalf("warm=%t: expected REST response, got %d calls, body %q", warm, calls, w.Body)
				}
			}
		})
	}
}
