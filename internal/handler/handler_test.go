package handler

import (
	"binance-proxy/internal/service"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/time/rate"
)

func TestGetProxyHTTPClientReusesTransport(t *testing.T) {
	proxyHTTPClient = nil
	proxyHTTPClientOnce = sync.Once{}
	defer func() {
		proxyHTTPClient = nil
		proxyHTTPClientOnce = sync.Once{}
	}()

	first := getProxyHTTPClient()
	second := getProxyHTTPClient()

	if first == nil {
		t.Fatal("first client is nil")
	}
	if second == nil {
		t.Fatal("second client is nil")
	}
	if first != second {
		t.Fatal("getProxyHTTPClient returned different clients, want shared client")
	}
	if first.Transport == nil {
		t.Fatal("client transport is nil")
	}
	if first.Transport != second.Transport {
		t.Fatal("client transport was not reused")
	}
}

func useProxyTestTransport(t *testing.T, transport roundTripperFunc) {
	t.Helper()
	client := getProxyHTTPClient()
	original := client.Transport
	client.Transport = transport
	t.Cleanup(func() {
		client.Transport = original
		// These serial tests exercise the process-wide detector through the handler.
		*service.GetBanDetector() = service.BanDetector{}
	})
}

func TestReverseProxyRechecksBlockAfterRateWait(t *testing.T) {
	for class, path := range map[service.Class]string{service.SPOT: "/api/v3/time", service.FUTURES: "/fapi/v1/time"} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{Request: req, StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
				})
				oldSpot, oldFutures := service.SpotLimiter, service.FuturesLimiter
				defer func() { service.SpotLimiter, service.FuturesLimiter = oldSpot, oldFutures }()
				limiter := rate.NewLimiter(rate.Every(10*time.Second), 1)
				limiter.Allow()
				service.SpotLimiter, service.FuturesLimiter = limiter, limiter

				// A different request gets a 30-second block one second into this wait.
				time.AfterFunc(time.Second, func() {
					service.GetBanDetector().CheckResponse(class, &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": {"30"}},
					}, nil)
				})
				h := &Handler{ctx: context.Background(), class: class}
				w := httptest.NewRecorder()
				h.Router(w, httptest.NewRequest(http.MethodGet, path, nil))
				if calls != 0 || w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "21" ||
					w.Header().Get("Data-Source") != "ban-protection" || w.Body.String() != "{}" {
					t.Fatalf("expected local backoff, got %d calls, HTTP %d %v %s", calls, w.Code, w.Header(), w.Body)
				}
			})
		})
	}
}

func TestReverseProxyLateResponseReportsLongerBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
			status, retry := http.StatusTeapot, "600"
			if req.URL.Path == "/api/v3/time" {
				close(entered)
				<-release
				status, retry = http.StatusTooManyRequests, "1"
			}
			return &http.Response{Request: req, StatusCode: status,
				Header: http.Header{"Retry-After": {retry}}, Body: http.NoBody}, nil
		})
		h := &Handler{ctx: context.Background(), class: service.SPOT}
		late, first := httptest.NewRecorder(), httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.Router(late, httptest.NewRequest(http.MethodGet, "/api/v3/time", nil))
		}()
		<-entered
		until := time.Now().Add(10 * time.Minute)
		h.Router(first, httptest.NewRequest(http.MethodGet, "/api/v3/ping", nil))
		time.Sleep(1500 * time.Millisecond)
		close(release)
		<-done

		for w, retry := range map[*httptest.ResponseRecorder]string{first: "600", late: "599"} {
			if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != retry ||
				w.Header().Get("X-Backoff-Until") != until.Format(time.RFC3339Nano) {
				t.Fatalf("expected a %s-second wait until %v, got HTTP %d %v", retry, until, w.Code, w.Header())
			}
		}
	})
}

func TestReverseProxyPreservesSuccessBeforeWeightBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const body = `{"orderId":123}`
		calls := 0
		useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
			calls++
			header := make(http.Header)
			header.Set("X-MBX-USED-WEIGHT-1M", "1100")
			header.Set("ETag", `"order-123"`)
			return &http.Response{
				Request: req, StatusCode: http.StatusOK, Header: header,
				Body: io.NopCloser(strings.NewReader(body)),
			}, nil
		})
		h := &Handler{ctx: context.Background(), class: service.SPOT}
		first := httptest.NewRecorder()
		h.Router(first, httptest.NewRequest(http.MethodPost, "/api/v3/order", nil))
		if first.Code != http.StatusOK || first.Body.String() != body ||
			first.Header().Get("X-MBX-USED-WEIGHT-1M") != "1100" ||
			first.Header().Get("ETag") != `"order-123"` || first.Header().Get("X-Proxy-Empty") != "" {
			t.Fatalf("successful order response changed: %d %v %s", first.Code, first.Header(), first.Body)
		}

		next := httptest.NewRecorder()
		h.Router(next, httptest.NewRequest(http.MethodGet, "/api/v3/time", nil))
		if calls != 1 || next.Code != http.StatusTooManyRequests || next.Header().Get("Retry-After") == "" {
			t.Fatalf("expected local backoff, got %d upstream calls, %d %v", calls, next.Code, next.Header())
		}

		time.Sleep(time.Minute)
		after := httptest.NewRecorder()
		h.Router(after, httptest.NewRequest(http.MethodGet, "/api/v3/time", nil))
		if calls != 2 || after.Code != http.StatusOK {
			t.Fatalf("expected forwarding to resume after reset, got %d calls, HTTP %d", calls, after.Code)
		}
	})
}

func TestReverseProxyDiscardsUpstreamBodyMetadataOnBan(t *testing.T) {
	staleHeaders := []string{"Content-Encoding", "Content-Range", "Content-MD5", "ETag", "Last-Modified", "Digest", "Content-Digest", "Repr-Digest"}
	useProxyTestTransport(t, func(req *http.Request) (*http.Response, error) {
		header := make(http.Header)
		for _, name := range staleHeaders {
			header.Set(name, "stale")
		}
		header.Set("Content-Encoding", "gzip")
		header.Set("Retry-After", "120")
		header.Set("X-MBX-USED-WEIGHT-1M", "2300")
		return &http.Response{
			Request: req, StatusCode: http.StatusTooManyRequests, Header: header,
			Body:    io.NopCloser(strings.NewReader("upstream body")),
			Trailer: http.Header{"Digest": {"stale"}},
		}, nil
	})
	h := &Handler{ctx: context.Background(), class: service.FUTURES}
	w := httptest.NewRecorder()
	h.reverseProxy(w, httptest.NewRequest(http.MethodGet, "/fapi/v1/klines", nil))
	if w.Code != http.StatusTooManyRequests || w.Body.String() != "[]" ||
		w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Content-Length") != "2" ||
		w.Header().Get("X-MBX-USED-WEIGHT-1M") != "2300" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("unexpected backoff response: %d %v %s", w.Code, w.Header(), w.Body)
	}
	for _, name := range append(staleHeaders, "Trailer") {
		if got := w.Header().Get(name); got != "" {
			t.Errorf("replacement body retained %s: %q", name, got)
		}
	}
}

func TestProxyTargetURL(t *testing.T) {
	tests := []struct {
		name       string
		class      service.Class
		wantURL    string
		wantHost   string
		wantScheme string
	}{
		{name: "spot", class: service.SPOT, wantURL: spotProxyBaseURL, wantHost: "api.binance.com", wantScheme: "https"},
		{name: "futures", class: service.FUTURES, wantURL: futuresProxyBaseURL, wantHost: "fapi.binance.com", wantScheme: "https"},
		{name: "unknown defaults to futures", class: service.Class("UNKNOWN"), wantURL: futuresProxyBaseURL, wantHost: "fapi.binance.com", wantScheme: "https"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := proxyTargetURL(tt.class)
			if err != nil {
				t.Fatalf("proxyTargetURL() error = %v", err)
			}
			if got.String() != tt.wantURL {
				t.Fatalf("proxyTargetURL() = %q, want %q", got.String(), tt.wantURL)
			}
			if got.Host != tt.wantHost {
				t.Fatalf("host = %q, want %q", got.Host, tt.wantHost)
			}
			if got.Scheme != tt.wantScheme {
				t.Fatalf("scheme = %q, want %q", got.Scheme, tt.wantScheme)
			}
		})
	}
}

func TestSyntheticEmptyResponseBody(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "spot klines", path: "/api/v3/klines", want: "[]"},
		{name: "futures klines", path: "/fapi/v1/klines", want: "[]"},
		{name: "spot depth", path: "/api/v3/depth", want: `{"lastUpdateId":0,"bids":[],"asks":[]}`},
		{name: "futures depth", path: "/fapi/v1/depth", want: `{"lastUpdateId":0,"bids":[],"asks":[]}`},
		{name: "ticker", path: "/api/v3/ticker/24hr", want: "{}"},
		{name: "unknown", path: "/api/v3/exchangeInfo", want: "{}"},
		{name: "empty", want: "{}"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := syntheticEmptyResponseBody(tt.path)
			if string(got) != tt.want {
				t.Fatalf("syntheticEmptyResponseBody() = %q, want %q", string(got), tt.want)
			}
		})
	}
}

func TestRequestAndResponsePath(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v3/depth?symbol=BTCUSDT", nil)
	if got := requestPath(req); got != "/api/v3/depth" {
		t.Fatalf("requestPath() = %q, want /api/v3/depth", got)
	}
	if got := requestPath(nil); got != "" {
		t.Fatalf("requestPath(nil) = %q, want empty", got)
	}
	if got := responsePath(&http.Response{Request: req}); got != "/api/v3/depth" {
		t.Fatalf("responsePath() = %q, want /api/v3/depth", got)
	}
	if got := responsePath(nil); got != "" {
		t.Fatalf("responsePath(nil) = %q, want empty", got)
	}
}

func TestBackoffHeadersRoundUpRemainingSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bd := service.GetBanDetector()
		t.Cleanup(func() { *bd = service.BanDetector{} })
		time.Sleep(125 * time.Millisecond)
		until := time.Now().Add(2 * time.Second)
		bd.CheckResponse(service.SPOT, &http.Response{
			StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"2"}},
		}, nil)
		h := &Handler{ctx: context.Background(), class: service.SPOT}
		status := httptest.NewRecorder()
		h.Router(status, httptest.NewRequest(http.MethodGet, "/status", nil))
		if !strings.Contains(status.Body.String(), `"recovery_time":"`+until.Format(time.RFC3339Nano)+`"`) {
			t.Fatalf("status lost fractional deadline %v: %s", until, status.Body)
		}
		for _, tc := range []struct {
			remaining time.Duration
			want      string
		}{
			{2 * time.Second, "2"},
			{time.Second + time.Nanosecond, "2"},
			{time.Second, "1"},
			{time.Nanosecond, "1"},
			{0, ""},
		} {
			time.Sleep(time.Until(until) - tc.remaining)
			header := make(http.Header)
			setBackoffHeaders(header, service.SPOT)
			if got := header.Get("Retry-After"); got != tc.want {
				t.Errorf("remaining %v: Retry-After = %q, want %q", tc.remaining, got, tc.want)
			}
			if tc.remaining > 0 && header.Get("X-Backoff-Until") != until.Format(time.RFC3339Nano) {
				t.Errorf("expected exact deadline %v, got %v", until, header)
			}
		}
	})
}

func TestReturnEmptyResponse(t *testing.T) {
	handler := &Handler{class: service.SPOT}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v3/depth", nil)

	handler.returnEmptyResponse(recorder, req)

	result := recorder.Result()
	defer result.Body.Close()

	if result.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want %d", result.StatusCode, http.StatusTooManyRequests)
	}
	if got := result.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := result.Header.Get("Data-Source"); got != "ban-protection" {
		t.Fatalf("Data-Source = %q, want ban-protection", got)
	}
	if got := result.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if got := result.Header.Get("X-Proxy-Empty"); got != "1" {
		t.Fatalf("X-Proxy-Empty = %q, want 1", got)
	}

	wantBody := `{"lastUpdateId":0,"bids":[],"asks":[]}`
	if got := recorder.Body.String(); got != wantBody {
		t.Fatalf("body = %q, want %q", got, wantBody)
	}
}
