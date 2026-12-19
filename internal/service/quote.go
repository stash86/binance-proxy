package service

import (
	"context"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	quoteInitTimeout  = 2 * time.Second
	quoteMaxClockSkew = 5 * time.Second
)

// Each socket owns an independent snapshot. Only incoming events advance the
// freshness clock. Published values are immutable and callers copy on read.
type quoteFeed[T any] struct {
	ctx        context.Context
	maxAge     time.Duration
	stallAfter time.Duration
	ready      chan struct{}
	readyOnce  sync.Once

	mu         sync.RWMutex
	value      *T
	receivedAt time.Time
	eventMS    int64
	stopping   bool
}

func newQuoteFeed[T any](ctx context.Context, maxAge, stallAfter time.Duration) *quoteFeed[T] {
	return &quoteFeed[T]{ctx: ctx, maxAge: maxAge, stallAfter: stallAfter, ready: make(chan struct{})}
}

// Spot depth and book events have no exchange timestamp. Other streams must
// also be current by event time so buffered data cannot renew a stale feed.
func (f *quoteFeed[T]) publish(value *T, eventMS int64) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ctx.Err() != nil || f.stopping {
		return
	}
	if eventMS != 0 && (eventMS <= f.eventMS || eventMS < now.Add(-f.maxAge).UnixMilli() ||
		eventMS > now.Add(quoteMaxClockSkew).UnixMilli()) {
		return
	}
	f.value, f.receivedAt, f.eventMS = value, now, eventMS
	f.readyOnce.Do(func() { close(f.ready) })
}

func (f *quoteFeed[T]) waitForInit() {
	select {
	case <-f.ready:
		return
	default:
	}
	timer := time.NewTimer(quoteInitTimeout)
	defer timer.Stop()
	select {
	case <-f.ready:
	case <-f.ctx.Done():
	case <-timer.C:
	}
}

func (f *quoteFeed[T]) snapshot() (*T, time.Time) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	now := time.Now()
	if f.ctx.Err() != nil || f.value == nil || now.Sub(f.receivedAt) > f.maxAge ||
		(f.eventMS != 0 && f.eventMS < now.Add(-f.maxAge).UnixMilli()) {
		return nil, time.Time{}
	}
	return f.value, f.receivedAt
}

func (f *quoteFeed[T]) invalidate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Keep the last receipt time so repeated errors cannot defer recovery.
	f.value = nil
}

type quoteDialer func(onError func(error)) (doneC, stopC chan struct{}, err error)

func (f *quoteFeed[T]) run(si *symbolInterval, name string, connect quoteDialer) {
	onError := func(err error) {
		if err == nil {
			return
		}
		f.invalidate()
		if strings.Contains(strings.ToLower(err.Error()), "use of closed network connection") {
			log.Infof("%s %s %s websocket closed by peer.", si.Class, si.Symbol, name)
		} else if f.ctx.Err() == nil {
			log.Errorf("%s %s %s websocket error: %s", si.Class, si.Symbol, name, err)
		}
	}

	delay := newStreamRetryDelay()
	for f.ctx.Err() == nil {
		f.mu.Lock()
		f.value, f.receivedAt, f.stopping = nil, time.Time{}, false
		f.mu.Unlock()

		doneC, stopC, err := connect(onError)
		if err != nil {
			log.Errorf("%s %s %s websocket connection error: %s", si.Class, si.Symbol, name, err)
		} else {
			log.Debugf("%s %s %s websocket connected.", si.Class, si.Symbol, name)
			started := time.Now()
			f.watch(doneC, started)
			f.mu.Lock()
			healthy := f.receivedAt.Sub(started) >= time.Minute
			f.stopping, f.value = true, nil
			f.mu.Unlock()
			// The SDK closes doneC after its final synchronous callback returns.
			close(stopC)
			<-doneC
			if healthy {
				delay.Reset()
			}
			if f.ctx.Err() == nil {
				log.Warnf("%s %s %s websocket disconnected or stalled, reconnecting.", si.Class, si.Symbol, name)
			}
		}
		if !delay.DelayContextWithJitter(f.ctx) {
			return
		}
	}
}

// Check only at the next possible stall, even for high-frequency depth updates.
func (f *quoteFeed[T]) watch(doneC <-chan struct{}, started time.Time) {
	timer := time.NewTimer(f.stallAfter)
	defer timer.Stop()
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-doneC:
			return
		case <-timer.C:
			f.mu.RLock()
			last := f.receivedAt
			f.mu.RUnlock()
			if last.IsZero() {
				last = started
			}
			remaining := f.stallAfter - time.Since(last)
			if remaining <= 0 {
				return
			}
			timer.Reset(remaining)
		}
	}
}
