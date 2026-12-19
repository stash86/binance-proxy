package handler

import (
	"binance-proxy/internal/logcache"
	"binance-proxy/internal/service"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// bufferPool implements httputil.BufferPool interface
type bufferPool struct {
	pool sync.Pool
}

func (bp *bufferPool) Get() []byte {
	if bp.pool.New == nil {
		bp.pool.New = func() interface{} {
			buf := make([]byte, 32*1024) // 32KB buffer
			return &buf
		}
	}
	return *(bp.pool.Get().(*[]byte))
}

func (bp *bufferPool) Put(b []byte) {
	bp.pool.Put(&b)
}

// roundTripperFunc allows defining a RoundTripper from a function.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func NewHandler(ctx context.Context, class service.Class, enableFakeKline bool, alwaysShowForwards bool) func(w http.ResponseWriter, r *http.Request) {
	handler := &Handler{
		srv:                service.NewService(ctx, class),
		class:              class,
		enableFakeKline:    enableFakeKline,
		alwaysShowForwards: alwaysShowForwards,
	}
	handler.ctx, handler.cancel = context.WithCancel(ctx)

	return handler.Router
}

type marketService interface {
	Klines(symbol, interval string) []*service.Kline
	Depth(symbol string) *service.Depth
	Ticker(symbol string) *service.Ticker24hr
	ExchangeInfo() []byte
	KlineStatus() service.KlineStatus
	Stop()
}

type Handler struct {
	ctx    context.Context
	cancel context.CancelFunc

	class              service.Class
	srv                marketService
	enableFakeKline    bool
	alwaysShowForwards bool
}

func (s *Handler) Router(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	// Record the request in status tracker
	statusTracker := service.GetStatusTracker()
	statusTracker.RecordRequest()
	switch r.URL.Path {
	case "/status":
		s.status(w)

	case "/status/klines":
		s.klineStatus(w, r)

	case "/restart":
		s.restart(w, r)

	default:
		s.marketRequest(w, r)
	}
	duration := time.Since(start)
	log.Debugf("%s request %s %s from %s served in %s", s.class, r.Method, r.RequestURI, r.RemoteAddr, duration)
}

func (s *Handler) marketRequest(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if (s.class == service.SPOT && strings.HasPrefix(path, "/fapi/")) ||
		(s.class == service.FUTURES && strings.HasPrefix(path, "/api/")) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"market_mismatch","message":"API path does not match this market listener"}`))
		return
	}

	var serve func(http.ResponseWriter, *http.Request, url.Values)
	switch path {
	case "/api/v3/klines", "/fapi/v1/klines":
		serve = s.klines
	case "/api/v3/depth", "/fapi/v1/depth":
		serve = s.depth
	case "/api/v3/ticker/24hr":
		serve = s.ticker
	case "/api/v3/exchangeInfo", "/fapi/v1/exchangeInfo":
		serve = s.exchangeInfo
	}
	if serve == nil || !supportsCachedResponse(r) {
		s.reverseProxy(w, r)
		return
	}

	// URL.Query silently drops malformed fields, which could turn a filtered
	// request into an unfiltered cache hit. Keep the original URL for REST.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.reverseProxy(w, r)
		return
	}
	serve(w, r, query)
}

func supportsCachedResponse(r *http.Request) bool {
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return false
	}
	// Cached responses are default JSON with millisecond timestamps.
	if len(r.Header.Values("X-MBX-TIME-UNIT")) != 0 || len(r.Header.Values("X-MBX-SBE")) != 0 {
		return false
	}
	for _, accept := range r.Header.Values("Accept") {
		for mediaType := range strings.SplitSeq(accept, ",") {
			switch strings.ToLower(strings.TrimSpace(mediaType)) {
			case "*/*", "application/*", "application/json":
			default:
				return false
			}
		}
	}
	return true
}

func hasOnlySingleParams(query url.Values, allowed ...string) bool {
	for key, values := range query {
		if len(values) != 1 || !slices.Contains(allowed, key) {
			return false
		}
	}
	return true
}

// HTTP client with connection pooling for reverse proxy
var (
	proxyHTTPClientOnce sync.Once
	proxyHTTPClient     *http.Client
)

const (
	spotProxyBaseURL    = "https://api.binance.com"
	futuresProxyBaseURL = "https://fapi.binance.com"
)

func getProxyHTTPClient() *http.Client {
	proxyHTTPClientOnce.Do(func() {
		transport := &http.Transport{
			MaxIdleConns:        200,
			MaxIdleConnsPerHost: 20,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  false,
			ForceAttemptHTTP2:   true,
			// Connection pooling settings for high throughput
			MaxConnsPerHost: 50,
		}

		proxyHTTPClient = &http.Client{
			Transport: transport,
			Timeout:   60 * time.Second, // Longer timeout for proxy requests
		}

		if proxyHTTPClient == nil {
			log.Errorf("Failed to create HTTP client")
			proxyHTTPClient = &http.Client{
				Transport: http.DefaultTransport,
				Timeout:   60 * time.Second,
			}
		}

		if proxyHTTPClient.Transport == nil {
			log.Errorf("Created HTTP client has nil transport, using default transport")
			proxyHTTPClient.Transport = http.DefaultTransport
		}
	})

	if proxyHTTPClient == nil {
		log.Errorf("HTTP client is nil after sync.Once, creating emergency default client")
		return &http.Client{
			Transport: http.DefaultTransport,
			Timeout:   60 * time.Second,
		}
	}

	// Double-check transport is not nil before sharing the pooled client.
	if proxyHTTPClient.Transport == nil {
		log.Errorf("HTTP client transport is nil, fixing with default transport")
		proxyHTTPClient.Transport = http.DefaultTransport
	}

	return proxyHTTPClient
}

func proxyTargetURL(class service.Class) (*url.URL, error) {
	if class == service.SPOT {
		return url.Parse(spotProxyBaseURL)
	}

	return url.Parse(futuresProxyBaseURL)
}

func requestPath(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}

	return r.URL.Path
}

func responsePath(resp *http.Response) string {
	if resp == nil || resp.Request == nil {
		return ""
	}

	return requestPath(resp.Request)
}

func syntheticEmptyResponseBody(path string) []byte {
	switch path {
	case "/api/v3/klines", "/fapi/v1/klines":
		return []byte("[]")
	case "/api/v3/depth", "/fapi/v1/depth":
		return []byte(`{"lastUpdateId":0,"bids":[],"asks":[]}`)
	case "/api/v3/ticker/24hr":
		return []byte("{}")
	default:
		return []byte("{}")
	}
}

func setBackoffHeaders(header http.Header, class service.Class) {
	if header == nil {
		return
	}

	if bd := service.GetBanDetector(); bd != nil {
		if banned, until := bd.GetBanStatus(class); banned {
			remaining := time.Until(until)
			secs := remaining / time.Second
			if remaining%time.Second > 0 {
				secs++
			}
			header.Set("Retry-After", fmt.Sprintf("%d", max(1, secs)))
			header.Set("X-Backoff-Until", until.Format(time.RFC3339Nano))
		}
	}
}

func (s *Handler) reverseProxy(w http.ResponseWriter, r *http.Request) {
	// Validate handler state
	if s == nil {
		log.Errorf("Handler is nil in reverseProxy")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	if w == nil {
		log.Errorf("ResponseWriter is nil in reverseProxy")
		return
	}

	if r == nil {
		log.Errorf("Request is nil in reverseProxy")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Check if context is cancelled
	if s.ctx != nil {
		select {
		case <-s.ctx.Done():
			logcache.LogOncePerDuration("warn", "Reverse proxy called but context is cancelled")
			http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
			return
		default:
			// Context is still valid, continue
		}
	}

	// Check if API is banned
	banDetector := service.GetBanDetector()
	if banDetector != nil {
		banned, recoveryTime := banDetector.GetBanStatus(s.class)
		if banned {
			msg := fmt.Sprintf("%s API is banned, returning empty response. Recovery time: %v", s.class, recoveryTime)
			logcache.LogOncePerDuration("warn", msg)
			s.returnEmptyResponse(w, r)
			return
		}
	}

	msg := fmt.Sprintf("%s request %s %s from %s is not cachable", s.class, r.Method, r.RequestURI, r.RemoteAddr)
	if s.alwaysShowForwards {
		log.Info(msg)
	} else {
		log.Trace(msg)
	}

	if err := service.RateWait(s.ctx, s.class, r.Method, r.URL.Path, r.URL.Query()); err != nil {
		logcache.LogOncePerDuration("warn", fmt.Sprintf("%s rate wait failed: %v", s.class, err))
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	// Another request may have triggered a block while we waited for capacity.
	if banDetector != nil && banDetector.IsBanned(s.class) {
		s.returnEmptyResponse(w, r)
		return
	}

	u, err := proxyTargetURL(s.class)
	if err != nil || u == nil {
		logcache.LogOncePerDuration("error", fmt.Sprintf("Failed to parse URL for %s: %v", s.class, err))
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Use custom HTTP client with connection pooling
	httpClient := getProxyHTTPClient()
	if httpClient == nil {
		logcache.LogOncePerDuration("error", "HTTP client is nil, cannot create proxy")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	transport := httpClient.Transport
	if transport == nil {
		logcache.LogOncePerDuration("error", "HTTP transport is nil, using default transport")
		transport = http.DefaultTransport
	}

	// Use ReverseProxy hooks instead of a custom RoundTripper for ban handling.
	// Wrap transport to be context-aware and fail fast on canceled requests.
	baseTransport := transport
	contextAwareTransport := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req == nil {
			return nil, fmt.Errorf("nil request")
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		default:
		}
		return baseTransport.RoundTrip(req)
	})
	// IMPORTANT:
	// - Do NOT write to the ResponseWriter from RoundTrip; it can cause
	//   ReverseProxy to see a nil *http.Response and trigger panics or
	//   duplicate WriteHeader logs. Instead, either:
	//   * return a synthetic *http.Response from RoundTrip, or
	//   * prefer ReverseProxy.ModifyResponse and ReverseProxy.ErrorHandler
	//     (as implemented below) which integrate cleanly with its flow.
	// - returnEmptyResponse is only safe to call from handler paths, not from
	//   inside a RoundTripper.

	// Create a fresh reverse proxy for each request to avoid shared state issues
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			if req == nil {
				log.Errorf("Request is nil in proxy director")
				return
			}

			// Set the target URL
			req.URL.Scheme = u.Scheme
			req.URL.Host = u.Host
			req.Host = u.Host

			// Preserve the original path and query
			// req.URL.Path is already set from the original request
		},
		Transport:  contextAwareTransport,
		BufferPool: &bufferPool{},
		ModifyResponse: func(resp *http.Response) error {
			bd := service.GetBanDetector()
			if bd != nil && bd.CheckResponse(s.class, resp, nil) {
				if resp.Body != nil {
					resp.Body.Close()
				}
				// The upstream encoding, validators and trailers describe the discarded body.
				for _, name := range []string{
					"Content-Encoding", "Content-Range", "Content-Language", "Content-Location",
					"Content-Disposition", "Content-MD5", "Digest", "Content-Digest", "Repr-Digest",
					"ETag", "Last-Modified", "Accept-Ranges",
				} {
					resp.Header.Del(name)
				}
				resp.Trailer = nil
				resp.TransferEncoding = nil
				body := syntheticEmptyResponseBody(responsePath(resp))
				resp.Header.Set("Content-Type", "application/json")
				resp.Header.Set("Data-Source", "ban-protection")
				resp.Header.Set("Cache-Control", "no-store")
				// Prefer non-200 to instruct clients to back off
				// Use 429 Too Many Requests with Retry-After when ban/limit detected
				resp.StatusCode = http.StatusTooManyRequests
				resp.Status = "429 Too Many Requests"
				// Populate Retry-After based on ban detector recovery time if available
				setBackoffHeaders(resp.Header, s.class)
				resp.Header.Set("X-Proxy-Empty", "1")
				resp.Body = io.NopCloser(bytes.NewReader(body))
				resp.ContentLength = int64(len(body))
				resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
				logcache.LogOncePerDuration("warn", fmt.Sprintf("%s API banned/limited; returned synthetic response", s.class))
			}
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			// Always log via logcache to avoid noisy net/http defaults
			logcache.LogOncePerDuration("error", fmt.Sprintf("%s proxy transport error: %v", s.class, err))

			// If ban detector suggests a backoff, reuse the synthetic empty path
			bd := service.GetBanDetector()
			if bd != nil && bd.CheckResponse(s.class, nil, err) {
				logcache.LogOncePerDuration("warn", fmt.Sprintf("%s API transport error treated as ban", s.class))
				s.returnEmptyResponse(rw, req)
				return
			}

			// Otherwise, send a single controlled JSON 502 response
			rw.Header().Set("Content-Type", "application/json")
			rw.Header().Set("Cache-Control", "no-store")
			rw.Header().Set("Data-Source", "proxy-error")
			rw.WriteHeader(http.StatusBadGateway)
			_, _ = rw.Write([]byte(`{"error":"bad_gateway","message":"upstream fetch failed"}`))
		},
	}

	// Additional safety check before calling ServeHTTP
	if proxy.Director == nil {
		logcache.LogOncePerDuration("error", "Proxy director is nil, cannot serve request")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Add panic recovery for the proxy ServeHTTP call
	defer func() {
		if panicVal := recover(); panicVal != nil {
			logcache.LogOncePerDuration("error", fmt.Sprintf("Panic recovered in reverseProxy.ServeHTTP for %s %s: %v", r.Method, r.URL.Path, panicVal))
			defer func() { recover() }()
			http.Error(w, "Internal server error", http.StatusInternalServerError)
		}
	}()

	// Create a copy of the request to avoid concurrent modification issues
	reqCopy := r.Clone(r.Context())
	if reqCopy == nil {
		log.Errorf("Failed to clone request")
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	log.Debugf("About to call proxy.ServeHTTP for %s %s", reqCopy.Method, reqCopy.URL.Path)
	proxy.ServeHTTP(w, reqCopy)
	log.Debugf("Completed proxy.ServeHTTP for %s %s", reqCopy.Method, reqCopy.URL.Path)
}

func (s *Handler) returnEmptyResponse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Data-Source", "ban-protection")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Proxy-Empty", "1")

	setBackoffHeaders(w.Header(), s.class)

	// Return 429 to signal clients to slow down/back off
	w.WriteHeader(http.StatusTooManyRequests)
	if _, err := w.Write(syntheticEmptyResponseBody(requestPath(r))); err != nil {
		log.Errorf("%s empty response write failed: %v", s.class, err)
	}
}

func (s *Handler) status(w http.ResponseWriter) {
	// Check if context is still valid
	select {
	case <-s.ctx.Done():
		log.Warnf("Status endpoint called but context is canceled")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error": "service shutting down", "status": "unavailable"}`))
		return
	default:
		// Context is still valid, proceed normally
	}

	statusTracker := service.GetStatusTracker()

	// Get current status
	status := statusTracker.GetStatus()

	// Add ban information from the existing ban detector
	banDetector := service.GetBanDetector()
	isBanned, recoveryTime := banDetector.GetBanStatus(s.class)
	// Create response with both status and ban info
	response := map[string]interface{}{
		"proxy_status": status,
		"class":        string(s.class),
		"ban_info": map[string]interface{}{
			"banned":        isBanned,
			"recovery_time": nil,
		},
		"config": map[string]interface{}{
			"fake_kline_enabled":   s.enableFakeKline,
			"always_show_forwards": s.alwaysShowForwards,
		},
	}

	if isBanned {
		response["ban_info"].(map[string]interface{})["recovery_time"] = recoveryTime.Format(time.RFC3339Nano)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func (s *Handler) restart(w http.ResponseWriter, r *http.Request) {
	// Security check - only allow GET requests
	if r.Method != http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMethodNotAllowed)
		w.Write([]byte(`{"error": "only GET method allowed", "status": "failed"}`))
		return
	}

	log.Warnf("RESTART requested from %s for class %s", r.RemoteAddr, s.class)

	// Send immediate response before restart
	w.Header().Set("Content-Type", "application/json")
	response := map[string]interface{}{
		"message":   "Restart initiated",
		"status":    "success",
		"class":     string(s.class),
		"timestamp": time.Now().Format(time.RFC3339),
		"warning":   "Service will restart in 2 seconds. This will interrupt all active connections.",
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Errorf("Failed to encode restart response: %v", err)
	}

	// Flush the response to ensure it's sent
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	// Give the response time to be sent
	go func() {
		time.Sleep(2 * time.Second)
		log.Warnf("Executing restart for class %s...", s.class)

		// Cancel the context to trigger graceful shutdown
		s.cancel()
		if s.srv != nil {
			s.srv.Stop()
		}

		// Give some time for graceful shutdown, then force exit
		time.Sleep(3 * time.Second)
		log.Fatalf("Force restart for class %s", s.class)
	}()
}
