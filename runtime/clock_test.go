package runtime

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestClockStopsWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c clock
		c.enter()
		ctx, cancel := c.withTimeout(t.Context(), 10*time.Second)
		defer cancel()
		child, stop := context.WithCancel(ctx)
		defer stop()
		time.Sleep(4 * time.Second)
		c.waiting(func() { time.Sleep(time.Hour) })
		if ctx.Err() != nil || c.now() != 4*time.Second {
			t.Fatalf("after waiting an hour: %v at %s", ctx.Err(), c.now())
		}
		c.enter() // a second goroutine works while this one waits
		c.waiting(func() { time.Sleep(5 * time.Second) })
		c.leave()
		if ctx.Err() != nil || c.now() != 9*time.Second {
			t.Fatalf("while half of the run works: %v at %s", ctx.Err(), c.now())
		}
		<-child.Done()
		if c.now() != 10*time.Second || !errors.Is(child.Err(), context.DeadlineExceeded) || !errors.Is(context.Cause(child), context.DeadlineExceeded) {
			t.Fatalf("ended at %s with %v, cause %v", c.now(), child.Err(), context.Cause(child))
		}
	})
}

func TestClockTimeoutFollowsItsParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c clock
		why := errors.New("why")
		parent, cancel := context.WithCancelCause(t.Context())
		ctx, stop := c.withTimeout(parent, time.Second)
		defer stop()
		child, stopChild := context.WithCancel(ctx)
		defer stopChild()
		cancel(why)
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("not ended together with its parent")
		}
		<-child.Done()
		if !errors.Is(child.Err(), context.Canceled) || context.Cause(ctx) != why || context.Cause(child) != why {
			t.Fatalf("%v, causes %v and %v", child.Err(), context.Cause(ctx), context.Cause(child))
		}
	})
}
