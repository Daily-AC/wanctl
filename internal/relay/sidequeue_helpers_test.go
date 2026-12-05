package relay

import (
	"bytes"
	"context"
	"errors"
	"time"
)

// Test-only convenience wrappers over sideQueue's production scatter-gather and
// reserve/commit methods. Production paths use takeBatchUpTo, takeWindowBatch,
// pollDrainBatch, drainUpTo, admitSeq/commitSeq directly (and push in bridge.go).

func (q *sideQueue) pushSeq(seq uint64, b []byte) bool {
	n := int64(len(b))
	switch err := q.admitSeq(context.Background(), seq, n); {
	case errors.Is(err, errRepeatWrite):
		return true
	case err != nil:
		return false
	}
	return q.commitSeq(seq, dataChunk{Data: bytes.Clone(b)}, n) == nil
}

func (q *sideQueue) take(ctx context.Context, ack uint64, timeout time.Duration) (data []byte, seq uint64, closed, ok bool) {
	return q.takeUpTo(ctx, ack, timeout, maxDrainBytes)
}

func (q *sideQueue) takeUpTo(ctx context.Context, ack uint64, timeout time.Duration, limit int) (data []byte, seq uint64, closed, ok bool) {
	batch, seq, closed, ok := q.takeBatchUpTo(ctx, ack, timeout, limit)
	return batch.Flatten(), seq, closed, ok
}

func (q *sideQueue) takeWindow(ctx context.Context, ack, want uint64, timeout time.Duration, limit int) (data []byte, seq uint64, closed, ok bool) {
	batch, seq, closed, ok := q.takeWindowBatch(ctx, ack, want, timeout, limit)
	return batch.Flatten(), seq, closed, ok
}

func (q *sideQueue) pollDrain(ctx context.Context, timeout time.Duration) (data []byte, closed, ok bool) {
	batch, closed, ok := q.pollDrainBatch(ctx, timeout)
	return batch.Flatten(), closed, ok
}

func (q *sideQueue) drain(ctx context.Context, timeout time.Duration) (data []byte, closed bool) {
	batch, closed := q.drainUpTo(ctx, timeout, maxDrainBytes)
	return batch.Flatten(), closed
}
