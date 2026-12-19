package service

import (
	"context"
	"time"

	log "github.com/sirupsen/logrus"

	spot "github.com/adshao/go-binance/v2"
)

const (
	tickerMaxAge       = 10 * time.Second
	tickerStallTimeout = 30 * time.Second
	bookMaxAge         = 5 * time.Second
	// A quiet book sends no changes. Give it a longer reconnect window
	// without extending the lifetime of its bid and ask overrides.
	bookStallTimeout = 5 * time.Minute
)

type TickerSrv struct {
	ctx        context.Context
	cancel     context.CancelFunc
	si         *symbolInterval
	ticker24hr *quoteFeed[Ticker24hr]
	bookTicker *quoteFeed[BookTicker]
}

type BookTicker struct {
	Symbol      string `json:"symbol"`
	BidPrice    string `json:"bidPrice"`
	BidQuantity string `json:"bidQty"`
	AskPrice    string `json:"askPrice"`
	AskQuantity string `json:"askQty"`
}

type Ticker24hr struct {
	Symbol             string `json:"symbol"`
	PriceChange        string `json:"priceChange"`
	PriceChangePercent string `json:"priceChangePercent"`
	WeightedAvgPrice   string `json:"weightedAvgPrice"`
	PrevClosePrice     string `json:"prevClosePrice"`
	LastPrice          string `json:"lastPrice"`
	LastQty            string `json:"lastQty"`
	BidPrice           string `json:"bidPrice"`
	AskPrice           string `json:"askPrice"`
	OpenPrice          string `json:"openPrice"`
	HighPrice          string `json:"highPrice"`
	LowPrice           string `json:"lowPrice"`
	Volume             string `json:"volume"`
	QuoteVolume        string `json:"quoteVolume"`
	OpenTime           int64  `json:"openTime"`
	CloseTime          int64  `json:"closeTime"`
	FirstID            int64  `json:"firstId"`
	LastID             int64  `json:"lastId"`
	Count              int64  `json:"count"`
}

func NewTickerSrv(ctx context.Context, si *symbolInterval) *TickerSrv {
	s := &TickerSrv{si: si}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.ticker24hr = newQuoteFeed[Ticker24hr](s.ctx, tickerMaxAge, tickerStallTimeout)
	s.bookTicker = newQuoteFeed[BookTicker](s.ctx, bookMaxAge, bookStallTimeout)
	return s
}

func (s *TickerSrv) Start() {
	go s.ticker24hr.run(s.si, "ticker24hr", s.connectTicker24hr)
	go s.bookTicker.run(s.si, "bookTicker", s.connectTickerBook)
}

func (s *TickerSrv) Stop() {
	s.cancel()
	s.ticker24hr.invalidate()
	s.bookTicker.invalidate()
}

func (s *TickerSrv) connectTickerBook(onError func(error)) (doneC, stopC chan struct{}, err error) {
	return spot.WsBookTickerServe(s.si.Symbol, s.wsHandlerBookTicker, onError)
}

func (s *TickerSrv) connectTicker24hr(onError func(error)) (doneC, stopC chan struct{}, err error) {
	return spot.WsMarketStatServe(s.si.Symbol, s.wsHandlerTicker24hr, onError)
}

func (s *TickerSrv) GetTicker() *Ticker24hr {
	s.ticker24hr.waitForInit()
	ticker, tickerAt := s.ticker24hr.snapshot()
	if ticker == nil {
		return nil
	}

	result := *ticker
	if book, bookAt := s.bookTicker.snapshot(); book != nil && !bookAt.Before(tickerAt) {
		result.BidPrice = book.BidPrice
		result.AskPrice = book.AskPrice
	}
	return &result
}

func (s *TickerSrv) wsHandlerBookTicker(event *spot.WsBookTickerEvent) {
	if event == nil || event.BestBidPrice == "" || event.BestAskPrice == "" {
		return
	}

	s.bookTicker.publish(&BookTicker{
		Symbol:      event.Symbol,
		BidPrice:    event.BestBidPrice,
		BidQuantity: event.BestBidQty,
		AskPrice:    event.BestAskPrice,
		AskQuantity: event.BestAskQty,
	}, 0)
	log.Tracef("%s %s bookTicker websocket message received", s.si.Class, s.si.Symbol)
}

func (s *TickerSrv) wsHandlerTicker24hr(event *spot.WsMarketStatEvent) {
	if event == nil || event.Time <= 0 || event.LastPrice == "" {
		return
	}

	s.ticker24hr.publish(&Ticker24hr{
		Symbol:             event.Symbol,
		PriceChange:        event.PriceChange,
		PriceChangePercent: event.PriceChangePercent,
		WeightedAvgPrice:   event.WeightedAvgPrice,
		PrevClosePrice:     event.PrevClosePrice,
		LastPrice:          event.LastPrice,
		LastQty:            event.CloseQty,
		BidPrice:           event.BidPrice,
		AskPrice:           event.AskPrice,
		OpenPrice:          event.OpenPrice,
		HighPrice:          event.HighPrice,
		LowPrice:           event.LowPrice,
		Volume:             event.BaseVolume,
		QuoteVolume:        event.QuoteVolume,
		OpenTime:           event.OpenTime,
		CloseTime:          event.CloseTime,
		FirstID:            event.FirstID,
		LastID:             event.LastID,
		Count:              event.Count,
	}, event.Time)
	log.Tracef("%s %s ticker24hr websocket message received", s.si.Class, s.si.Symbol)
}
