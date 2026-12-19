package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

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
