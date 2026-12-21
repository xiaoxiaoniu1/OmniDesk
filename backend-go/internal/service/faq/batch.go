package faq

import (
	"context"
	"sync"
	"time"
)

// 日志和热度各自使用有界队列，慢 Redis 不阻塞日志落库。只有显式刷盘才等待写入。
type batchWriter[T any] struct {
	mu     sync.RWMutex
	closed bool
	in     chan batchEvent[T]
	done   chan struct{}
}

type batchEvent[T any] struct {
	value   T
	flushed chan struct{}
}

func newBatchWriter[T any](write func([]T)) *batchWriter[T] {
	w := &batchWriter[T]{in: make(chan batchEvent[T], 2048), done: make(chan struct{})}
	go w.run(write)
	return w
}

func (w *batchWriter[T]) add(v T) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.closed {
		select {
		case w.in <- batchEvent[T]{value: v}:
		default: // 遥测过载时丢弃，客户请求不排队。
		}
	}
}

func (w *batchWriter[T]) flush(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.RLock()
	done := w.done
	if !w.closed {
		done = make(chan struct{})
		select {
		case w.in <- batchEvent[T]{flushed: done}:
		case <-ctx.Done():
		}
	}
	w.mu.RUnlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (w *batchWriter[T]) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.closed = true
	close(w.in)
	w.mu.Unlock()
	<-w.done
}

func (w *batchWriter[T]) run(write func([]T)) {
	defer close(w.done)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	batch := make([]T, 0, 128)
	flush := func() {
		if len(batch) > 0 {
			write(batch)
			clear(batch)
			batch = batch[:0]
		}
	}
	for {
		select {
		case event, ok := <-w.in:
			if !ok {
				flush()
				return
			}
			if event.flushed != nil {
				flush()
				close(event.flushed)
				continue
			}
			batch = append(batch, event.value)
			if len(batch) == cap(batch) {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}
