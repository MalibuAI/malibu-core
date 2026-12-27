package flopbridge

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// ErrQueueFull indicates the serialized wallet queue has reached max_queue_depth.
var ErrQueueFull = errors.New("wallet execution queue is full")

// WalletQueue serializes access to the buyer's single Substrate signing
// account so concurrent HTTP requests never race nonces, while bounding queue
// depth and honoring request cancellation immediately.
type WalletQueue struct {
	slot     chan struct{}
	maxDepth int64
	depth    atomic.Int64
}

// NewWalletQueue creates a serialized queue permitting up to maxDepth total
// active and queued callers before rejecting new callers with ErrQueueFull.
func NewWalletQueue(maxDepth int) *WalletQueue {
	if maxDepth < 1 {
		maxDepth = 1
	}
	slot := make(chan struct{}, 1)
	slot <- struct{}{}
	return &WalletQueue{
		slot:     slot,
		maxDepth: int64(maxDepth),
	}
}

// Acquire blocks until the caller owns the single wallet execution slot or
// returns immediately if the queue is saturated or ctx is canceled.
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
				q.depth.Add(-1)
				q.slot <- struct{}{}
			})
		}, nil
	case <-ctx.Done():
		q.depth.Add(-1)
		return nil, ctx.Err()
	}
}

// TryAcquire acquires the single wallet execution slot only when no request
// is active or waiting. It never blocks or queues behind live traffic.
func (q *WalletQueue) TryAcquire() (func(), bool) {
	if !q.depth.CompareAndSwap(0, 1) {
		return nil, false
	}
	select {
	case <-q.slot:
		var once sync.Once
		return func() {
			once.Do(func() {
				q.depth.Add(-1)
				q.slot <- struct{}{}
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
