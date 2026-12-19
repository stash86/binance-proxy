package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/time/rate"
)

func TestExchangeInfoRechecksBlockAfterRateWait(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := getHTTPClient()
				oldTransport, oldDetector := client.Transport, globalBanDetector
				defer func() { client.Transport, globalBanDetector = oldTransport, oldDetector }()
				globalBanDetector = &BanDetector{}
				calls := 0
				client.Transport = klineTestTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{Request: req, StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
				})
				oldSpot, oldFutures := SpotLimiter, FuturesLimiter
				defer func() { SpotLimiter, FuturesLimiter = oldSpot, oldFutures }()
				limiter := rate.NewLimiter(rate.Every(2*time.Second), 20)
				limiter.AllowN(time.Now(), 20)
				SpotLimiter, FuturesLimiter = limiter, limiter

				srv := NewExchangeInfoSrv(context.Background(), newSymbolInterval(class, "", ""))
				defer srv.Stop()
				const previous = `{"symbols":[{"symbol":"BTCUSDT"}]}`
				srv.exchangeInfo = []byte(previous)
				srv.initDone()
				bd := GetBanDetector()
				time.AfterFunc(time.Second, func() {
					bd.CheckResponse(class, &http.Response{StatusCode: http.StatusTooManyRequests}, nil)
				})
				if err := srv.refreshExchangeInfo(); err != nil {
					t.Fatalf("skipping a blocked refresh should not trigger retries: %v", err)
				}
				if got := srv.GetExchangeInfo(); calls != 0 || !bd.IsBanned(class) || string(got) != previous {
					t.Fatalf("expected previous snapshot during block, got %d calls and %q", calls, got)
				}
			})
		})
	}
}

func TestExchangeInfoPublishesSuccessBeforeWeightBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := getHTTPClient()
		oldTransport, oldDetector := client.Transport, globalBanDetector
		defer func() { client.Transport, globalBanDetector = oldTransport, oldDetector }()
		globalBanDetector = &BanDetector{}
		const payload = `{"symbols":[{"symbol":"BTCUSDT"}]}`
		calls := 0
		client.Transport = klineTestTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			header := make(http.Header)
			header.Set("X-MBX-USED-WEIGHT-1M", "2300")
			return &http.Response{
				Request: req, StatusCode: http.StatusOK, Header: header,
				Body: io.NopCloser(strings.NewReader(payload)),
			}, nil
		})

		srv := NewExchangeInfoSrv(context.Background(), newSymbolInterval(FUTURES, "", ""))
		defer srv.Stop()
		for range 2 {
			if err := srv.refreshExchangeInfo(); err != nil {
				t.Fatal(err)
			}
			if got := srv.GetExchangeInfo(); string(got) != payload {
				t.Fatalf("exchangeInfo = %q, want %q", got, payload)
			}
		}
		if calls != 1 {
			t.Fatalf("got %d upstream calls, want one followed by local backoff", calls)
		}
	})
}

func TestExchangeInfoGetReturnsNilWhenStoppedBeforeInit(t *testing.T) {
	srv := NewExchangeInfoSrv(context.Background(), newSymbolInterval(SPOT, "", ""))
	srv.Stop()

	if got := srv.GetExchangeInfo(); got != nil {
		t.Fatalf("exchangeInfo = %q, want nil", string(got))
	}
}

func TestExchangeInfoGetReturnsCopy(t *testing.T) {
	srv := NewExchangeInfoSrv(context.Background(), newSymbolInterval(SPOT, "", ""))

	srv.rw.Lock()
	srv.exchangeInfo = []byte(`{"symbols":[]}`)
	srv.rw.Unlock()
	srv.initDone()

	got := srv.GetExchangeInfo()
	if string(got) != `{"symbols":[]}` {
		t.Fatalf("exchangeInfo = %q, want cached payload", string(got))
	}
	got[0] = '['

	got = srv.GetExchangeInfo()
	if string(got) != `{"symbols":[]}` {
		t.Fatalf("exchangeInfo = %q, want unmodified cached payload", string(got))
	}
}

func TestExchangeInfoStopCancelsContext(t *testing.T) {
	srv := NewExchangeInfoSrv(context.Background(), newSymbolInterval(FUTURES, "", ""))
	srv.Stop()

	select {
	case <-srv.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("service context was not canceled")
	}
}
