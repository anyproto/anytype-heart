// Package rpcwatch bounds the idle time of a DRPC transfer using the
// stock subconnection's byte count.
package rpcwatch

import (
	"context"
	"sync"
	"time"

	"storj.io/drpc"
)

// ByteCounter is implemented by Any-Sync's DRPC subconnections.
type ByteCounter interface{ BytesRead() int64 }

type Window struct{ Idle, Check, Fallback time.Duration }

// Watch calls cancel if no more bytes arrive. The returned function joins
// the watcher and is safe to call more than once.
func Watch(ctx context.Context, conn drpc.Conn, window Window, cancel func()) func() {
	done := make(chan struct{})
	exited := make(chan struct{})
	var (
		mu      sync.Mutex
		stopped bool
	)
	stall := func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			cancel()
		}
	}
	counter, hasCounter := conn.(ByteCounter)
	go func() {
		defer close(exited)
		if !hasCounter {
			timer := time.NewTimer(window.Fallback)
			defer timer.Stop()
			select {
			case <-done:
			case <-ctx.Done():
			case <-timer.C:
				stall()
			}
			return
		}
		ticker := time.NewTicker(window.Check)
		defer ticker.Stop()
		last := counter.BytesRead()
		lastProgress := time.Now()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Clock reads, not the tick's value: a ticker delivers the time
				// the tick was scheduled, which after a suspension or starvation
				// is in the past and would backdate the progress stamp.
				// The stall check uses a time read BEFORE the counter: the count
				// is no older than that, so a goroutine descheduled after the
				// read cannot pair a stale count with a later time. Progress is
				// stamped with a time read AFTER the counter: the bytes counted
				// arrived no later than that, so the stamp can only postpone a
				// stall, never bring one forward.
				before := time.Now()
				cur := counter.BytesRead()
				if cur != last {
					last, lastProgress = cur, time.Now()
					continue
				}
				if before.Sub(lastProgress) >= window.Idle {
					stall()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		mu.Lock()
		stopped = true
		mu.Unlock()
		once.Do(func() { close(done) })
		<-exited
	}
}
