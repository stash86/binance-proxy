package service

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type trackingReadCloser struct {
	*strings.Reader
	closed bool
}

func (rc *trackingReadCloser) Close() error {
	rc.closed = true
	return nil
}

func TestCheckResponseUsesFirstWeightHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bd := &BanDetector{spotErrorCount: 4, spotBackoffCount: 1}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
		}
		resp.Header.Set("X-MBX-USED-WEIGHT-1M", "1100")

		if bd.CheckResponse(SPOT, resp, nil) {
			t.Fatal("local weight limit suppressed a successful response")
		}
		if bd.spotErrorCount != 0 || bd.spotBackoffCount != 0 {
			t.Fatal("successful response did not reset connection error counters")
		}

		used, limit, resetTime := bd.GetWeightInfo(SPOT)
		if used != 1100 || limit != defaultSpotWeightLimit {
			t.Fatalf("weight = %d/%d, want 1100/%d", used, limit, defaultSpotWeightLimit)
		}
		if banned, until := bd.GetBanStatus(SPOT); !banned || !until.Equal(resetTime) {
			t.Fatalf("expected throttling until %v, got banned=%v until=%v", resetTime, banned, until)
		}
	})
}

func TestCheckResponseExplicitBanTakesPrecedenceOverWeightLimit(t *testing.T) {
	bd := &BanDetector{}
	resp := &http.Response{
		StatusCode: http.StatusTeapot,
		Header:     make(http.Header),
	}
	resp.Header.Set("X-MBX-USED-WEIGHT-1M", "1199")
	resp.Header.Set("Retry-After", "600")

	if !bd.CheckResponse(SPOT, resp, nil) {
		t.Fatal("expected explicit ban response to trigger ban")
	}

	banned, until := bd.GetBanStatus(SPOT)
	if !banned {
		t.Fatal("expected spot to be banned")
	}
	remaining := time.Until(until)
	if remaining < 9*time.Minute || remaining > 10*time.Minute {
		t.Fatalf("ban duration = %v, want close to 10 minutes", remaining)
	}
}

func TestCheckResponseKeepsLatestDeadline(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bd := &BanDetector{}
				until := time.Now().Add(10 * time.Minute)
				bd.CheckResponse(class, &http.Response{
					StatusCode: http.StatusTeapot, Header: http.Header{"Retry-After": {"600"}},
				}, nil)
				time.Sleep(time.Second)
				// Other requests were already in flight when the 418 arrived.
				for _, resp := range []*http.Response{
					{StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"1"}}},
					{StatusCode: http.StatusForbidden},
					{StatusCode: http.StatusOK, Header: http.Header{"X-Mbx-Used-Weight-1m": {"2300"}}},
				} {
					if limited := bd.CheckResponse(class, resp, nil); limited != (resp.StatusCode != http.StatusOK) {
						t.Errorf("unexpected limit result for HTTP %d", resp.StatusCode)
					}
					if banned, got := bd.GetBanStatus(class); !banned || !got.Equal(until) {
						t.Errorf("HTTP %d changed deadline to %v, want %v", resp.StatusCode, got, until)
					}
				}
				for range 5 {
					bd.CheckResponse(class, nil, errors.New("connection refused"))
				}
				if banned, got := bd.GetBanStatus(class); !banned || !got.Equal(until) {
					t.Errorf("connection errors changed deadline to %v, want %v", got, until)
				}
				// A later deadline must still extend the pause.
				bd.CheckResponse(class, &http.Response{
					StatusCode: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"600"}},
				}, nil)
				time.Sleep(time.Until(until))
				if !bd.IsBanned(class) {
					t.Fatal("block expired at the original deadline")
				}
				time.Sleep(time.Second)
				if bd.IsBanned(class) {
					t.Fatal("block remained after the extended deadline")
				}
			})
		})
	}
}

func TestExponentialBackoffSaturates(t *testing.T) {
	bd := &BanDetector{}
	for _, class := range []Class{SPOT, FUTURES} {
		want := 2 * time.Second
		for i := 1; i <= 100; i++ {
			if got := bd.getExponentialBackoff(class); got != want {
				t.Fatalf("%s escalation %d = %v, want %v", class, i, got, want)
			}
			want = min(2*want, 10*time.Minute)
		}
		bd.resetBackoffCount(class)
		if got := bd.getExponentialBackoff(class); got != 2*time.Second {
			t.Fatalf("%s first delay after reset = %v", class, got)
		}
	}
}

func TestParseRetryAfterHTTPDate(t *testing.T) {
	bd := &BanDetector{}
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	want := now.Add(2 * time.Minute)
	resp := &http.Response{Header: make(http.Header)}
	resp.Header.Set("Retry-After", want.Format(http.TimeFormat))

	got := bd.parseRetryAfter(resp, now)
	if !got.Equal(want) {
		t.Fatalf("retry-after = %v, want %v", got, want)
	}
}

func TestParseBanExpiryRestoresBodyAndClosesOriginal(t *testing.T) {
	bd := &BanDetector{}
	body := `{"code":-1003,"msg":"IP banned until 1782813600000"}`
	originalBody := &trackingReadCloser{Reader: strings.NewReader(body)}
	resp := &http.Response{Body: originalBody}

	got := bd.parseBanExpiryNonDestructive(resp)
	if got.Unix() != 1782813600 {
		t.Fatalf("ban expiry unix = %d, want 1782813600", got.Unix())
	}
	if !originalBody.closed {
		t.Fatal("expected original body to be closed")
	}
	restoredBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read restored body: %v", err)
	}
	if string(restoredBody) != body {
		t.Fatalf("restored body = %q, want %q", string(restoredBody), body)
	}
}

func TestGetBanStatusExpiresStaleBan(t *testing.T) {
	bd := &BanDetector{
		spotBanned:       true,
		spotRecoveryTime: time.Now().Add(-time.Second),
	}

	banned, _ := bd.GetBanStatus(SPOT)
	if banned {
		t.Fatal("expected stale ban to be cleared")
	}
	if bd.spotBanned {
		t.Fatal("expected detector state to clear stale ban")
	}
}
