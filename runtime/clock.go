package runtime

import (
	"context"
	"sync"
	"time"
)

// clock is the running time of a run: it stands still while everything the
// run does waits for people. Work is counted in busy: each goroutine of the
// run is, except while it waits for others of them or for an answer.
type clock struct {
	mu       sync.Mutex
	busy     int
	since    time.Time     // when busy last left zero
	ran      time.Duration // up to since
	timeouts map[*clockTimeout]struct{}
	stops    int            // how often busy became zero
	onStop   func(stop int) // called with stops each time busy becomes zero; may be nil
}

func (c *clock) enter() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.busy++
	if c.busy > 1 {
		return
	}
	c.since = time.Now()
	for t := range c.timeouts {
		t.timer = time.AfterFunc(t.at-c.ran, t.expire)
	}
}

func (c *clock) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.busy--
	if c.busy > 0 {
		return
	}
	c.ran += time.Since(c.since)
	for t := range c.timeouts {
		t.timer.Stop()
	}
	c.stops++
	if c.onStop != nil {
		go c.onStop(c.stops)
	}
}

// stopped returns whether the clock stands still, and since which stop.
func (c *clock) stopped() (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stops, c.busy == 0
}

// waiting runs wait without counting its caller as busy.
func (c *clock) waiting(wait func()) {
	c.leave()
	defer c.enter()
	wait()
}

func (c *clock) now() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nowLocked()
}

func (c *clock) nowLocked() time.Duration {
	if c.busy == 0 {
		return c.ran
	}
	return c.ran + time.Since(c.since)
}

// withTimeout is context.WithTimeout measured by the clock.
func (c *clock) withTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	t := &clockTimeout{Context: parent, done: make(chan struct{})}
	stopParent := context.AfterFunc(parent, func() { t.end(parent.Err()) })
	c.mu.Lock()
	defer c.mu.Unlock()
	t.at = c.nowLocked() + d
	t.timer = time.AfterFunc(d, t.expire)
	if c.busy == 0 {
		t.timer.Stop()
	}
	if c.timeouts == nil {
		c.timeouts = map[*clockTimeout]struct{}{}
	}
	c.timeouts[t] = struct{}{}
	return t, func() {
		stopParent()
		c.mu.Lock()
		delete(c.timeouts, t)
		t.timer.Stop()
		c.mu.Unlock()
		t.end(context.Canceled)
	}
}

// clockTimeout is the context of withTimeout. Its own Done channel makes contexts derived from it take its Err.
type clockTimeout struct {
	context.Context
	at    time.Duration
	timer *time.Timer // guarded by the clock's mu
	done  chan struct{}
	mu    sync.Mutex
	err   error
}

func (t *clockTimeout) Deadline() (time.Time, bool) { return t.Context.Deadline() }
func (t *clockTimeout) Done() <-chan struct{}       { return t.done }

func (t *clockTimeout) Err() error {
	if err := t.Context.Err(); err != nil {
		t.end(err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *clockTimeout) expire() { t.end(context.DeadlineExceeded) }

func (t *clockTimeout) end(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = err
		close(t.done)
	}
}
