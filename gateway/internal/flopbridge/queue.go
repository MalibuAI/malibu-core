package flopbridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrQueueFull indicates the serialized wallet queue has reached max_queue_depth.
var ErrQueueFull = errors.New("wallet execution queue is full")

// WalletQueue bounds concurrent and queued inference execution against the
// buyer's Substrate wallet while honoring request cancellation immediately.
type WalletQueue struct {
	slot           chan struct{}
	maxConcurrency int
	maxDepth       int64
	depth          atomic.Int64
}

// NewWalletQueue creates a serialized queue permitting up to maxDepth total
// active and queued callers before rejecting new callers with ErrQueueFull.
func NewWalletQueue(maxDepth int) *WalletQueue {
	return NewWalletQueueWithConcurrency(1, maxDepth)
}

// NewWalletQueueWithConcurrency creates a bounded execution queue permitting
// up to maxConcurrency active callers and up to maxDepth total active plus
// waiting callers before rejecting new callers with ErrQueueFull.
func NewWalletQueueWithConcurrency(maxConcurrency, maxDepth int) *WalletQueue {
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}
	if maxDepth < maxConcurrency {
		maxDepth = maxConcurrency
	}
	slot := make(chan struct{}, maxConcurrency)
	for i := 0; i < maxConcurrency; i++ {
		slot <- struct{}{}
	}
	return &WalletQueue{
		slot:           slot,
		maxConcurrency: maxConcurrency,
		maxDepth:       int64(maxDepth),
	}
}

// MaxConcurrency reports the maximum number of concurrent active callers.
func (q *WalletQueue) MaxConcurrency() int {
	return q.maxConcurrency
}

// Acquire blocks until the caller owns an execution slot or returns immediately
// if the queue is saturated or ctx is canceled.
func (q *WalletQueue) Acquire(ctx context.Context) (func(), error) {
	if q.depth.Add(1) > q.maxDepth {
		q.depth.Add(-1)
		return nil, ErrQueueFull
	}
	select {
	case <-q.slot:
		var once sync.Once
		return func() {
			once.Do(func() {
				q.slot <- struct{}{}
				q.depth.Add(-1)
			})
		}, nil
	case <-ctx.Done():
		q.depth.Add(-1)
		return nil, ctx.Err()
	}
}

// TryAcquire acquires a wallet execution slot only when no request is active
// or waiting. It never blocks or queues behind live traffic.
func (q *WalletQueue) TryAcquire() (func(), bool) {
	if !q.depth.CompareAndSwap(0, 1) {
		return nil, false
	}
	select {
	case <-q.slot:
		var once sync.Once
		return func() {
			once.Do(func() {
				q.slot <- struct{}{}
				q.depth.Add(-1)
			})
		}, true
	default:
		q.depth.Add(-1)
		return nil, false
	}
}

// Depth reports the current count of active plus waiting requests.
func (q *WalletQueue) Depth() int64 {
	return q.depth.Load()
}
