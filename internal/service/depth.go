package service

import (
	"context"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"

	spot "github.com/adshao/go-binance/v2"
	futures "github.com/adshao/go-binance/v2/futures"
)

const (
	depthLevels         = 20
	depthUpdateInterval = 100 * time.Millisecond
	depthMaxAge         = 5 * time.Second
	depthStallTimeout   = 30 * time.Second
)

type DepthSrv struct {
	ctx    context.Context
	cancel context.CancelFunc
	si     *symbolInterval
	depth  *quoteFeed[Depth]
}

type Depth struct {
	LastUpdateID int64
	Time         int64
	TradeTime    int64
	Bids         []futures.Bid
	Asks         []futures.Ask
}

func NewDepthSrv(ctx context.Context, si *symbolInterval) *DepthSrv {
	s := &DepthSrv{si: si}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.depth = newQuoteFeed[Depth](s.ctx, depthMaxAge, depthStallTimeout)
	return s
}

func (s *DepthSrv) Start() {
	go s.depth.run(s.si, "depth", s.connect)
}

func (s *DepthSrv) Stop() {
	s.cancel()
	s.depth.invalidate()
}

func (s *DepthSrv) connect(onError func(error)) (doneC, stopC chan struct{}, err error) {
	if s.si.Class == SPOT {
		return spot.WsPartialDepthServe100Ms(s.si.Symbol, strconv.Itoa(depthLevels), s.wsHandler, onError)
	}
	return futures.WsPartialDepthServeWithRate(s.si.Symbol, depthLevels, depthUpdateInterval, s.wsHandlerFutures, onError)
}

func (s *DepthSrv) GetDepth() *Depth {
	s.depth.waitForInit()
	depth, _ := s.depth.snapshot()
	return cloneDepth(depth)
}

func (s *DepthSrv) wsHandlerFutures(event *futures.WsDepthEvent) {
	if event == nil || event.LastUpdateID <= 0 || event.Time <= 0 {
		return
	}

	s.depth.publish(&Depth{
		LastUpdateID: event.LastUpdateID,
		Time:         event.Time,
		TradeTime:    event.TransactionTime,
		Bids:         event.Bids,
		Asks:         event.Asks,
	}, event.Time)
	log.Tracef("%s %s depth websocket message received", s.si.Class, s.si.Symbol)
}

func (s *DepthSrv) wsHandler(event *spot.WsPartialDepthEvent) {
	if event == nil || event.LastUpdateID <= 0 {
		return
	}

	now := time.Now().UnixMilli()

	s.depth.publish(&Depth{
		LastUpdateID: event.LastUpdateID,
		Time:         now,
		TradeTime:    now,
		Bids:         event.Bids,
		Asks:         event.Asks,
	}, 0)
	log.Tracef("%s %s depth websocket message received", s.si.Class, s.si.Symbol)
}

func cloneDepth(depth *Depth) *Depth {
	if depth == nil {
		return nil
	}

	cloned := *depth
	cloned.Bids = append([]futures.Bid(nil), depth.Bids...)
	cloned.Asks = append([]futures.Ask(nil), depth.Asks...)
	return &cloned
}
