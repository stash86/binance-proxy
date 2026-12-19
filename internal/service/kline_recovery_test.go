package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	spot "github.com/adshao/go-binance/v2"
	"golang.org/x/time/rate"
)

// The handler package's equivalent adapter is private and importing the handler
// here would create an import cycle. Keep this HTTP fixture in service tests.
type klineTestTransport func(*http.Request) (*http.Response, error)

func (f klineTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func useKlineTestREST(t *testing.T, transport klineTestTransport) {
	t.Helper()
	oldClient, oldBan := http.DefaultClient, globalBanDetector
	oldSpot, oldFutures := SpotLimiter, FuturesLimiter
	http.DefaultClient = &http.Client{Transport: transport}
	globalBanDetector = &BanDetector{}
	SpotLimiter = rate.NewLimiter(rate.Inf, 1200)
	FuturesLimiter = rate.NewLimiter(rate.Inf, 2400)
	t.Cleanup(func() {
		http.DefaultClient, globalBanDetector = oldClient, oldBan
		SpotLimiter, FuturesLimiter = oldSpot, oldFutures
	})
}

func klineRESTResponse(t *testing.T, req *http.Request, candles ...*Kline) *http.Response {
	t.Helper()
	rows := make([][]interface{}, 0, len(candles))
	for _, k := range candles {
		rows = append(rows, []interface{}{k.OpenTime, k.Open, k.High, k.Low, k.Close, k.Volume,
			k.CloseTime, k.QuoteAssetVolume, k.TradeNum, k.TakerBuyBaseAssetVolume, k.TakerBuyQuoteAssetVolume, "0"})
	}
	body, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(string(body))), Request: req}
}

func TestKlineHistoryHonorsRateLimits(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		for _, tc := range []struct {
			name       string
			status     int
			retryAfter string
		}{
			{"429", http.StatusTooManyRequests, "73"},
			{"418", http.StatusTeapot, "73"},
			{"418 body expiry", http.StatusTeapot, ""},
		} {
			t.Run(string(class)+"/"+tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					srv := NewKlinesSrv(context.Background(), newSymbolInterval(class, "BTCUSDT", "1m"))
					defer srv.Stop()
					// Distinguish the upstream deadline from both default wait times.
					until := time.Now().Add(73 * time.Second)
					body := `{"code":-1003,"msg":"Too many requests"}`
					if tc.retryAfter == "" {
						until = until.Add(321 * time.Millisecond)
						body = fmt.Sprintf(`{"code":-1003,"msg":"IP banned until %d"}`, until.UnixMilli())
					}
					original := &trackingReadCloser{Reader: strings.NewReader(body)}
					calls := 0
					useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							header := make(http.Header)
							header.Set("X-MBX-USED-WEIGHT-1M", "456")
							if tc.retryAfter != "" {
								header.Set("Retry-After", tc.retryAfter)
							}
							return &http.Response{Request: req, StatusCode: tc.status, Header: header, Body: original}, nil
						}
						if time.Now().Before(until) {
							t.Fatalf("history retried %s before the deadline", time.Until(until))
						}
						k, _, _ := klineFromWSEvent(newFuturesKlineEvent(time.Now().UnixMilli(), "105.00"))
						return klineRESTResponse(t, req, k), nil
					})

					srv.initKlineData(srv.ctx)
					bd := GetBanDetector()
					if blocked, got := bd.GetBanStatus(class); !blocked || !got.Equal(until) {
						t.Fatalf("blocked=%v until %v, want a block until %v", blocked, got, until)
					}
					if used, _, _ := bd.GetWeightInfo(class); used != 456 || !original.closed {
						t.Fatalf("used weight=%d, response body closed=%v", used, original.closed)
					}
					other := FUTURES
					if class == FUTURES {
						other = SPOT
					}
					if bd.IsBanned(other) {
						t.Fatalf("%s history incorrectly blocked %s", class, other)
					}
					// New events can trigger bootstrap again, including on a replacement socket.
					for time.Until(until) > time.Second {
						time.Sleep(time.Second)
						srv.initKlineData(srv.ctx)
					}
					time.Sleep(time.Until(until) - time.Millisecond)
					srv.initKlineData(srv.ctx)
					if calls != 1 || srv.klinesList != nil {
						t.Fatalf("history during block: calls=%d snapshot=%v", calls, srv.klinesArr)
					}
					time.Sleep(time.Millisecond)
					srv.initKlineData(srv.ctx)
					if calls != 2 || len(srv.klinesArr) != 1 || bd.IsBanned(class) {
						t.Fatalf("history did not recover at deadline: calls=%d snapshot=%v", calls, srv.klinesArr)
					}
				})
			})
		}
	}
}

func TestKlineHistoryRechecksBlockAfterRateWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", "1m"))
		defer srv.Stop()
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			t.Fatal("queued history request reached the transport during a block")
			return nil, nil
		})
		FuturesLimiter = rate.NewLimiter(rate.Every(time.Second), 5)
		FuturesLimiter.AllowN(time.Now(), 5)
		bd := GetBanDetector()
		time.AfterFunc(time.Second, func() {
			bd.CheckResponse(FUTURES, &http.Response{StatusCode: http.StatusTooManyRequests}, nil)
		})
		srv.initKlineData(srv.ctx)
		if !bd.IsBanned(FUTURES) || srv.klinesList != nil {
			t.Fatal("expected blocked history after waiting for capacity")
		}
	})
}

func TestKlineHistoryPublishesSuccessBeforeWeightBackoff(t *testing.T) {
	for class, weight := range map[Class]int{SPOT: 1100, FUTURES: 2300} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewKlinesSrv(context.Background(), newSymbolInterval(class, "BTCUSDT", "1m"))
				defer srv.Stop()
				calls := 0
				useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
					calls++
					k, _, _ := klineFromWSEvent(newFuturesKlineEvent(time.Now().UnixMilli(), "105.00"))
					resp := klineRESTResponse(t, req, k)
					resp.Header.Set("X-MBX-USED-WEIGHT-1M", strconv.Itoa(weight))
					return resp, nil
				})
				srv.initKlineData(srv.ctx)
				if len(srv.klinesArr) != 1 || srv.klinesArr[0].Close != "105.00" {
					t.Fatal("weight backoff discarded successful history")
				}
				srv.initKlineData(srv.ctx)
				if calls != 1 || !GetBanDetector().IsBanned(class) {
					t.Fatalf("expected weight backoff after one download, got %d calls", calls)
				}
			})
		})
	}
}

func TestKlineHistoryCountsTransportErrorsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", "1m"))
		defer srv.Stop()
		calls := 0
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			calls++
			if calls > 5 {
				t.Fatal("expected a local block after five connection errors")
			}
			return nil, errors.New("connection refused")
		})
		srv.initKlineData(srv.ctx)
		if calls != 5 || !GetBanDetector().IsBanned(SPOT) {
			t.Fatalf("expected one error per attempt, got %d attempts before backoff", calls)
		}
	})
}

func TestKlineBootstrapWaitsForNewerEvent(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewKlinesSrv(context.Background(), newSymbolInterval(class, "BTCUSDT", "1m"))
				defer srv.Stop()
				open := time.Now().Truncate(time.Minute).UnixMilli()
				oldEvent := newFuturesKlineEvent(open, "100.00")
				calls := 0
				useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
					calls++
					wantPath := "/api/v3/klines"
					if class == FUTURES {
						wantPath = "/fapi/v1/klines"
					}
					if req.URL.Path != wantPath || req.URL.Query().Get("limit") != "1000" {
						t.Fatalf("unexpected bootstrap request: %s", req.URL)
					}
					time.Sleep(time.Second)
					k, _, _ := klineFromWSEvent(newFuturesKlineEvent(open, "105.00"))
					return klineRESTResponse(t, req, k), nil
				})
				if class == SPOT {
					srv.wsHandler(srv.ctx, &spot.WsKlineEvent{Time: oldEvent.Time, Kline: spot.WsKline{
						StartTime: open, EndTime: open + 59999, Open: "100.00", Close: "100.00",
					}})
				} else {
					srv.wsHandler(srv.ctx, oldEvent)
				}
				if calls != 1 || len(srv.klinesArr) != 1 || srv.klinesArr[0].Close != "105.00" {
					t.Fatal("triggering event overwrote the REST snapshot or bootstrap was skipped")
				}
				if got := srv.GetKlines(); got != nil {
					t.Fatal("bootstrap alone exposed websocket cache")
				}
				srv.wsHandler(srv.ctx, oldEvent)
				if !srv.lastUpdate.IsZero() || srv.klinesArr[0].Close != "105.00" {
					t.Fatal("buffered event renewed freshness or regressed REST history")
				}
				srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "106.00"))
				if got := srv.GetKlines(); len(got) != 1 || got[0].Close != "106.00" {
					t.Fatalf("fresh event did not restore cache: %#v", got)
				}
			})
		})
	}
}

func TestKlineCanceledBootstrapCannotPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", "1m"))
		defer srv.Stop()
		connectionCtx, cancel := context.WithCancel(srv.ctx)
		defer cancel()
		entered := make(chan struct{})
		finished := make(chan struct{})
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			close(entered)
			<-req.Context().Done()
			// Even a transport completing successfully after cancellation must
			// not repopulate the old connection's cache.
			k, _, _ := klineFromWSEvent(newFuturesKlineEvent(time.Now().UnixMilli(), "200.00"))
			return klineRESTResponse(t, req, k), nil
		})
		go func() {
			srv.initKlineData(connectionCtx)
			close(finished)
		}()
		<-entered
		cancel()
		<-finished
		if srv.klinesList != nil || srv.klinesArr != nil || !srv.historyAt.IsZero() {
			t.Fatal("canceled bootstrap published history")
		}
	})
}

func TestKlineRepairsGapAndMissedFinalUpdate(t *testing.T) {
	for _, missedWholeCandle := range []bool{false, true} {
		t.Run(map[bool]string{false: "missed final update", true: "missing candle"}[missedWholeCandle], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewKlinesSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", "1m"))
				defer srv.Stop()
				open := time.Now().Truncate(time.Minute).UnixMilli()
				previousOpen := open - 60000
				if missedWholeCandle {
					previousOpen -= 60000
				}
				old, _, _ := klineFromWSEvent(newFuturesKlineEvent(previousOpen, "90.00"))
				old.IsFinal = missedWholeCandle
				seedKlineHistory(srv, old)
				srv.initDone()
				calls := 0
				useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
					calls++
					if got := srv.GetKlines(); got != nil {
						t.Fatal("cache remained available during gap repair")
					}
					previous, _, _ := klineFromWSEvent(newFuturesKlineEvent(open-60000, "99.00"))
					current, _, _ := klineFromWSEvent(newFuturesKlineEvent(open, "101.00"))
					return klineRESTResponse(t, req, previous, current), nil
				})
				srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "100.00"))
				if calls != 1 || len(srv.klinesArr) != 2 || srv.klinesArr[0].Close != "99.00" {
					t.Fatal("missing/final candle was not repaired from REST")
				}
				if got := srv.GetKlines(); got != nil {
					t.Fatal("repair published before receiving a newer event")
				}
				time.Sleep(time.Millisecond)
				srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "102.00"))
				got := srv.GetKlines()
				if len(got) != 2 || got[0].Close != "99.00" || got[1].Close != "102.00" {
					t.Fatalf("unexpected recovered history: %#v", got)
				}
			})
		})
	}
}

func TestKlineStaleHistoryCannotExtendRecovery(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewKlinesSrv(context.Background(), newSymbolInterval(class, "BTCUSDT", "1m"))
				defer srv.Stop()
				start := time.Now()
				open := start.UnixMilli()
				old, _, _ := klineFromWSEvent(newFuturesKlineEvent(open-120000, "90"))
				var calls []time.Time
				useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
					calls = append(calls, time.Now())
					return klineRESTResponse(t, req, old), nil
				})

				// Model the SDK's synchronous callback on a socket that keeps
				// getting valid events while REST stays two candles behind.
				stopped := make(chan time.Time, 1)
				connect := func(ctx context.Context) (chan struct{}, chan struct{}, error) {
					done, stop := make(chan struct{}), make(chan struct{})
					go func() {
						defer close(done)
						for {
							if class == SPOT {
								srv.wsHandler(ctx, &spot.WsKlineEvent{Time: time.Now().UnixMilli(), Kline: spot.WsKline{
									StartTime: open, EndTime: open + 59999, Close: "100",
								}})
							} else {
								srv.wsHandler(ctx, newFuturesKlineEvent(open, "100"))
							}
							select {
							case <-stop:
								stopped <- time.Now()
								return
							case <-time.After(time.Second):
							}
						}
					}()
					return done, stop, nil
				}
				go srv.run(connect, func(context.Context) error { return nil })
				synctest.Wait()
				time.Sleep(29 * time.Second)
				synctest.Wait()
				if status := srv.klineStatus(time.Now()); status.State == "fresh" || status.UpdateAgeMS != nil {
					t.Fatalf("old REST history exposed as fresh: %+v", status)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case at := <-stopped:
					if at.Sub(start) != 30*time.Second {
						t.Errorf("watchdog stopped at %s", at.Sub(start))
					}
				default:
					t.Errorf("watchdog did not stop a persistently stale connection")
				}
				if len(calls) < 4 || len(calls) > 5 {
					t.Fatalf("got %d history calls in 30s, want 4 or 5 with backoff", len(calls))
				}
				for i := 1; i < len(calls); i++ {
					minimum := time.Second << (i - 1)
					if gap := calls[i].Sub(calls[i-1]); gap < minimum || gap > 2*minimum {
						t.Fatalf("retry %d after %s, want %s..%s", i, gap, minimum, 2*minimum)
					}
				}
			})
		})
	}
}

func TestKlineRepairResetsOnlyAfterConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", "1m"))
		defer srv.Stop()
		open := time.Now().Add(time.Minute).UnixMilli()
		seedKlineHistory(srv)
		time.Sleep(59 * time.Second)
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open-60000, "90"))
		// The next candle arrives without a final update for the previous one.
		time.Sleep(time.Second)
		stale, _, _ := klineFromWSEvent(newFuturesKlineEvent(open-120000, "90"))
		current, _, _ := klineFromWSEvent(newFuturesKlineEvent(open, "105"))
		calls := 0
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return klineRESTResponse(t, req, stale), nil
			case 2:
				return klineRESTResponse(t, req), nil
			case 3:
				return nil, errors.New("temporary transport failure")
			default:
				return klineRESTResponse(t, req, current), nil
			}
		})

		start := time.Now()
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "100"))
		if calls != 1 || !srv.recoveryAt.Equal(start) {
			t.Fatalf("initial repair: calls=%d, recovery started %v", calls, srv.recoveryAt)
		}
		for _, minimum := range []time.Duration{time.Second, 2 * time.Second} {
			wait := time.Until(srv.retryHistoryAt)
			if wait < minimum || wait > 2*minimum {
				t.Fatalf("retry delay = %s, want %s..%s", wait, minimum, 2*minimum)
			}
			before := calls
			time.Sleep(wait - time.Millisecond)
			srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "101"))
			if calls != before || srv.GetKlines() != nil || !srv.recoveryAt.Equal(start) {
				t.Fatalf("unconfirmed history escaped backoff: calls=%d, recovery=%v", calls, srv.recoveryAt)
			}
			time.Sleep(time.Millisecond)
			srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "102"))
		}
		if calls != 4 || len(srv.klinesArr) != 1 || srv.GetKlines() != nil || !srv.recoveryAt.Equal(start) {
			t.Fatalf("REST recovery must await confirmation: calls=%d, recovery=%v", calls, srv.recoveryAt)
		}
		if wait := time.Until(srv.retryHistoryAt); wait < 8*time.Second || wait > 16*time.Second {
			t.Fatalf("transport and history retries lost their shared backoff: %s", wait)
		}
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "103"))
		if srv.GetKlines() != nil || !srv.recoveryAt.Equal(start) {
			t.Fatal("buffered event confirmed the REST response")
		}
		time.Sleep(time.Millisecond)
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "106"))
		got := srv.GetKlines()
		if len(got) != 1 || got[0].Close != "106" || !srv.recoveryAt.IsZero() || !srv.retryHistoryAt.IsZero() {
			t.Fatalf("newer event did not finish recovery: %+v", got)
		}
		srv.clearKlineList()
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "107"))
		if wait := time.Until(srv.retryHistoryAt); calls != 5 || wait < time.Second || wait > 2*time.Second || !srv.recoveryAt.Equal(time.Now()) {
			t.Fatalf("next repair did not start a new retry sequence: calls=%d delay=%s", calls, wait)
		}
	})
}

func TestKlineRepairNeedsFinalUpdateAfterClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", "1m"))
		defer srv.Stop()
		open := time.Now().UnixMilli()
		candle, _, _ := klineFromWSEvent(newFuturesKlineEvent(open, "100"))
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			return klineRESTResponse(t, req, candle), nil
		})
		time.Sleep(59 * time.Second)
		srv.clearKlineList()
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "100"))
		start, retry := srv.recoveryAt, srv.retryHistoryAt

		time.Sleep(time.Second)
		srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "101"))
		if !srv.lastUpdate.IsZero() || !srv.recoveryAt.Equal(start) || !srv.retryHistoryAt.Equal(retry) {
			t.Fatal("unfinished candle confirmed history after close")
		}
		time.Sleep(time.Millisecond)
		final := newFuturesKlineEvent(open, "102")
		final.Kline.IsFinal = true
		srv.wsHandler(srv.ctx, final)
		if got := srv.GetKlines(); len(got) != 1 || !got[0].IsFinal || !srv.recoveryAt.IsZero() {
			t.Fatalf("final event did not confirm history within boundary grace: %+v", got)
		}
	})
}

func TestKlineHistoryRejectsDiscontinuities(t *testing.T) {
	for _, class := range []Class{SPOT, FUTURES} {
		t.Run(string(class), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				open := time.Now().UnixMilli()
				first, _, _ := klineFromWSEvent(newFuturesKlineEvent(open-120000, "90"))
				previous, _, _ := klineFromWSEvent(newFuturesKlineEvent(open-60000, "95"))
				current, _, _ := klineFromWSEvent(newFuturesKlineEvent(open, "100"))
				overlap := *previous
				overlap.CloseTime++
				invalid := *current
				invalid.CloseTime = open - 1

				for _, tc := range []struct {
					name string
					rows []*Kline
				}{
					{"missing minute", []*Kline{first, current}},
					{"duplicate", []*Kline{first, previous, previous, current}},
					{"reversed", []*Kline{previous, first, current}},
					{"overlap", []*Kline{first, &overlap, current}},
					{"close before open", []*Kline{previous, &invalid}},
				} {
					srv := NewKlinesSrv(context.Background(), newSymbolInterval(class, "BTCUSDT", "1m"))
					defer srv.Stop()
					calls := 0
					useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
						calls++
						if calls <= 2 {
							return klineRESTResponse(t, req, tc.rows...), nil
						}
						return klineRESTResponse(t, req, first, previous, current), nil
					})

					srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "101"))
					delay := time.Until(srv.retryHistoryAt)
					if delay < time.Second || delay > 2*time.Second {
						t.Fatalf("%s: first retry delay = %s", tc.name, delay)
					}
					time.Sleep(delay - time.Millisecond)
					srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "102"))
					status := srv.klineStatus(time.Now())
					if calls != 1 || status.Reason != "no_history" || !srv.historyAt.IsZero() {
						t.Fatalf("%s: invalid history accepted or retried early, calls=%d status=%+v", tc.name, calls, status)
					}

					time.Sleep(time.Millisecond)
					srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "103"))
					delay = time.Until(srv.retryHistoryAt)
					if calls != 2 || delay < 2*time.Second || delay > 4*time.Second || srv.GetKlines() != nil {
						t.Fatalf("%s: expected REST fallback during repair, calls=%d delay=%s", tc.name, calls, delay)
					}
					time.Sleep(time.Until(srv.retryHistoryAt))
					srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "104"))
					if calls != 3 || srv.klineStatus(time.Now()).Reason != "awaiting_ws_event" {
						t.Fatalf("%s: repaired history did not wait for confirmation", tc.name)
					}
					time.Sleep(time.Millisecond)
					srv.wsHandler(srv.ctx, newFuturesKlineEvent(open, "105"))
					got := srv.GetKlines()
					if len(got) != 3 || got[1].OpenTime != previous.OpenTime || got[2].Close != "105" {
						t.Fatalf("%s: unexpected recovered history: %+v", tc.name, got)
					}
				}
			})
		})
	}
}

func TestKlineHistoryAcceptsShortMonthlySeries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewKlinesSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", "1M"))
		defer srv.Stop()
		march := time.Date(2000, time.March, 1, 0, 0, 0, 0, time.UTC)
		time.Sleep(time.Until(march))
		var rows []*Kline
		for offset := -2; offset <= 0; offset++ {
			rows = append(rows, &Kline{
				OpenTime:  march.AddDate(0, offset, 0).UnixMilli(),
				CloseTime: march.AddDate(0, offset+1, 0).UnixMilli() - 1,
			})
		}
		useKlineTestREST(t, func(req *http.Request) (*http.Response, error) {
			return klineRESTResponse(t, req, rows...), nil
		})
		srv.initKlineData(srv.ctx)
		time.Sleep(time.Millisecond)
		srv.wsHandler(srv.ctx, &spot.WsKlineEvent{Time: time.Now().UnixMilli(), Kline: spot.WsKline{
			StartTime: rows[2].OpenTime, EndTime: rows[2].CloseTime, Close: "105",
		}})
		got := srv.GetKlines()
		if len(got) != 3 || !got[1].IsFinal || got[2].Close != "105" {
			t.Fatalf("short history spanning leap February was rejected: %+v", got)
		}
	})
}
