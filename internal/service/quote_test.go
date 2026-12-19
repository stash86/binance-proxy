package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	spot "github.com/adshao/go-binance/v2"
	futures "github.com/adshao/go-binance/v2/futures"
)

func TestSilentQuotesExpireDespiteContinuedReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		svc := newTestService(t)
		si := newSymbolInterval(SPOT, "BTCUSDT", "")
		depth := NewDepthSrv(svc.ctx, si)
		ticker := NewTickerSrv(svc.ctx, si)
		svc.depthSrv.Store(*si, depth)
		svc.tickerSrv.Store(*si, ticker)
		depth.wsHandler(&spot.WsPartialDepthEvent{LastUpdateID: 1})
		ticker.wsHandlerTicker24hr(newMarketStatEvent("100", "99", "101"))
		ticker.wsHandlerBookTicker(&spot.WsBookTickerEvent{BestBidPrice: "99.50", BestAskPrice: "100.50"})
		if svc.Depth(si.Symbol) == nil || svc.Ticker(si.Symbol) == nil {
			t.Fatal("expected initial snapshots")
		}
		for range 10 {
			time.Sleep(time.Minute)
			svc.autoRemoveExpired()
			if svc.Depth(si.Symbol) != nil || svc.Ticker(si.Symbol) != nil {
				t.Fatal("client reads kept silent feeds available")
			}
		}
		depth.wsHandler(&spot.WsPartialDepthEvent{LastUpdateID: 2})
		ticker.wsHandlerTicker24hr(newMarketStatEvent("200", "199", "201"))
		if got := svc.Depth(si.Symbol); got == nil || got.LastUpdateID != 2 {
			t.Fatalf("depth did not recover: %+v", got)
		}
		if got := svc.Ticker(si.Symbol); got == nil || got.BidPrice != "199" || got.AskPrice != "201" {
			t.Fatalf("old book overrode the recovered ticker: %+v", got)
		}
	})
}

func TestTickerAndBookExpireIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewTickerSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", ""))
		defer s.Stop()
		s.wsHandlerTicker24hr(newMarketStatEvent("100", "99", "101"))
		book := &spot.WsBookTickerEvent{BestBidPrice: "99.5", BestAskPrice: "100.5"}
		s.wsHandlerBookTicker(book)
		time.Sleep(6 * time.Second)
		s.wsHandlerBookTicker(&spot.WsBookTickerEvent{})
		if got := s.GetTicker(); got == nil || got.BidPrice != "99" || got.AskPrice != "101" {
			t.Fatalf("expired book should leave ticker prices intact: %+v", got)
		}
		time.Sleep(5 * time.Second)
		s.wsHandlerTicker24hr(&spot.WsMarketStatEvent{Time: time.Now().UnixMilli()})
		s.wsHandlerBookTicker(book)
		if got := s.GetTicker(); got != nil {
			t.Fatalf("book refreshed expired market stats: %+v", got)
		}
		time.Sleep(time.Second)
		s.wsHandlerTicker24hr(newMarketStatEvent("200", "199", "201"))
		if got := s.GetTicker(); got == nil || got.BidPrice != "199" {
			t.Fatalf("older book overrode a newer ticker: %+v", got)
		}
		s.wsHandlerBookTicker(book)
		if got := s.GetTicker(); got == nil || got.BidPrice != "99.5" || got.AskPrice != "100.5" || got.LastPrice != "200" {
			t.Fatalf("fresh book should override both prices and preserve last trade: %+v", got)
		}
	})
}

func TestTickerFreshnessIncludesExchangeEventAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewTickerSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", ""))
		defer s.Stop()
		stat := newMarketStatEvent("100", "99", "101")
		time.Sleep(4 * time.Second)
		s.wsHandlerTicker24hr(stat)
		time.Sleep(6 * time.Second)
		older := newMarketStatEvent("200", "199", "201")
		older.Time = stat.Time - 1
		s.wsHandlerTicker24hr(older)
		if got := s.GetTicker(); got == nil || got.LastPrice != "100" {
			t.Fatalf("expected the latest ticker at the age limit: %+v", got)
		}
		time.Sleep(time.Millisecond)
		if got := s.GetTicker(); got != nil {
			t.Fatalf("late delivery extended ticker lifetime: %+v", got)
		}
		for _, invalid := range []int64{0, stat.Time, time.Now().Add(time.Minute).UnixMilli()} {
			older.Time = invalid
			s.wsHandlerTicker24hr(older)
			if got := s.GetTicker(); got != nil {
				t.Fatalf("event time %d renewed ticker: %+v", invalid, got)
			}
		}
	})
}

func TestFuturesDepthExpiresAndRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewDepthSrv(context.Background(), newSymbolInterval(FUTURES, "BTCUSDT", ""))
		defer s.Stop()
		event := &futures.WsDepthEvent{Time: time.Now().UnixMilli(), LastUpdateID: 123}
		s.wsHandlerFutures(event)
		time.Sleep(5 * time.Second)
		if s.GetDepth() == nil {
			t.Fatal("snapshot expired before the freshness limit")
		}
		time.Sleep(time.Millisecond)
		s.wsHandlerFutures(event)
		if got := s.GetDepth(); got != nil {
			t.Fatalf("buffered event renewed stale depth: %+v", got)
		}
		event.Time = time.Now().UnixMilli()
		s.wsHandlerFutures(event)
		if s.GetDepth() == nil {
			t.Fatal("unchanged prices in a new event must restore freshness")
		}
		s.Stop()
		s.wsHandlerFutures(event)
		if s.GetDepth() != nil {
			t.Fatal("stopped service returned a snapshot")
		}
	})
}

// Simulate a socket that stays open until stopped, even without updates.
type silentQuoteSocket struct {
	dials   atomic.Int32
	onStop  func(attempt int32)
	onError func(error)
}

func (s *silentQuoteSocket) connect(onError func(error)) (chan struct{}, chan struct{}, error) {
	attempt := s.dials.Add(1)
	s.onError = onError
	done, stop := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-stop
		if s.onStop != nil {
			s.onStop(attempt)
		}
	}()
	return done, stop, nil
}

func TestDepthWatchdogReplacesSilentSocketAfterLastEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewDepthSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", ""))
		defer s.Stop()
		var stoppedAt time.Time
		release := make(chan struct{})
		socket := silentQuoteSocket{onStop: func(attempt int32) {
			if attempt != 1 {
				return
			}
			stoppedAt = time.Now()
			select {
			case <-release:
				// An in-flight callback finishes while the old socket closes.
				s.wsHandler(&spot.WsPartialDepthEvent{LastUpdateID: 99})
			case <-s.ctx.Done():
			}
		}}
		go s.depth.run(s.si, "depth", socket.connect)
		synctest.Wait()
		time.Sleep(10 * time.Second)
		s.wsHandler(&spot.WsPartialDepthEvent{LastUpdateID: 1})
		last := time.Now()
		for i := 1; i <= 30; i++ {
			time.Sleep(time.Second)
			// A frame without a depth update must not reset either timer.
			s.wsHandler(&spot.WsPartialDepthEvent{})
			if got := s.GetDepth(); (got != nil) != (i <= 5) {
				t.Fatalf("depth %ds after last message = %+v", i, got)
			}
		}
		synctest.Wait()
		if stoppedAt.Sub(last) != 30*time.Second {
			t.Fatalf("socket stopped %s after last message", stoppedAt.Sub(last))
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if socket.dials.Load() != 1 {
			t.Fatal("reconnected before the old callback returned")
		}
		close(release)
		synctest.Wait()
		if got := s.GetDepth(); got != nil {
			t.Fatalf("late callback revived old socket data: %+v", got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if socket.dials.Load() != 2 {
			t.Fatalf("got %d attempts after releasing the old socket", socket.dials.Load())
		}
		s.wsHandler(&spot.WsPartialDepthEvent{LastUpdateID: 2})
		if got := s.GetDepth(); got == nil || got.LastUpdateID != 2 {
			t.Fatalf("replacement failed to restore depth: %+v", got)
		}
	})
}

func TestTickerWatchdogsReconnectIndependently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewTickerSrv(context.Background(), newSymbolInterval(SPOT, "BTCUSDT", ""))
		defer s.Stop()
		var ticker, book silentQuoteSocket
		go s.ticker24hr.run(s.si, "ticker24hr", ticker.connect)
		go s.bookTicker.run(s.si, "bookTicker", book.connect)
		synctest.Wait()
		started := time.Now()
		// No initial ticker event. The book must neither satisfy a read nor
		// delay replacing the stalled ticker.
		s.wsHandlerBookTicker(&spot.WsBookTickerEvent{BestBidPrice: "50", BestAskPrice: "51"})
		if got := s.GetTicker(); got != nil || time.Since(started) != 2*time.Second {
			t.Fatalf("cold ticker returned %+v after %s", got, time.Since(started))
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if ticker.dials.Load() != 2 || book.dials.Load() != 1 {
			t.Fatalf("after ticker stall: ticker dials=%d book dials=%d", ticker.dials.Load(), book.dials.Load())
		}
		for time.Since(started) < 5*time.Minute {
			s.wsHandlerTicker24hr(newMarketStatEvent("100", "99", "101"))
			if got := s.GetTicker(); got == nil || got.BidPrice != "99" {
				t.Fatalf("quiet book interfered with ticker: %+v", got)
			}
			synctest.Wait()
			if ticker.dials.Load() != 2 || book.dials.Load() != 1 {
				t.Fatalf("premature reconnect at %s: ticker=%d book=%d", time.Since(started), ticker.dials.Load(), book.dials.Load())
			}
			time.Sleep(5 * time.Second)
		}
		synctest.Wait()
		if ticker.dials.Load() != 2 || book.dials.Load() != 2 {
			t.Fatalf("after quiet book: ticker dials=%d book dials=%d", ticker.dials.Load(), book.dials.Load())
		}
		s.wsHandlerBookTicker(&spot.WsBookTickerEvent{BestBidPrice: "99.5", BestAskPrice: "100.5"})
		if got := s.GetTicker(); got == nil || got.BidPrice != "99.5" {
			t.Fatalf("book did not recover: %+v", got)
		}
		book.onError(errors.New("book disconnected"))
		if got := s.GetTicker(); got == nil || got.BidPrice != "99" {
			t.Fatalf("book error should clear only the override: %+v", got)
		}
	})
}
