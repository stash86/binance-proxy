package service

import (
	"binance-proxy/internal/tool"
	"time"
)

type Class string

const (
	SPOT    Class = "SPOT"
	FUTURES Class = "FUTURES"
)

var intervalDurations = map[string]time.Duration{
	"1s":  1 * time.Second,
	"1m":  1 * time.Minute,
	"3m":  3 * time.Minute,
	"5m":  5 * time.Minute,
	"15m": 15 * time.Minute,
	"30m": 30 * time.Minute,
	"1h":  1 * time.Hour,
	"2h":  2 * time.Hour,
	"4h":  4 * time.Hour,
	"6h":  6 * time.Hour,
	"8h":  8 * time.Hour,
	"12h": 12 * time.Hour,
	"1d":  1 * 24 * time.Hour,
	"3d":  3 * 24 * time.Hour,
	"1w":  7 * 24 * time.Hour,
	"1M":  31 * 24 * time.Hour,
}

func intervalDuration(interval string) (time.Duration, bool) {
	duration, ok := intervalDurations[interval]
	return duration, ok
}

// SupportsKlineInterval reports whether the cache can manage this interval.
func SupportsKlineInterval(interval string) bool {
	_, ok := intervalDuration(interval)
	return ok
}

type symbolInterval struct {
	Class    Class
	Symbol   string
	Interval string
}

func newSymbolInterval(class Class, symbol, interval string) *symbolInterval {
	return &symbolInterval{Class: class, Symbol: symbol, Interval: interval}
}

func newStreamRetryDelay() *tool.DelayIterator {
	delay := tool.NewDelayIterator()
	delay.SetDelayList([]time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute})
	return delay
}
