package runtime

import (
	"context"
	"testing"
	"time"
)

func TestInterruptedAsksTheRunsContext(t *testing.T) {
	base, stop := context.WithCancelCause(context.Background())
	var c clock
	c.enter()
	run, _ := c.withTimeout(base, time.Minute)
	st := &runState{ctx: run}
	part, end := context.WithCancel(run)
	if end(); st.interrupted(part) {
		t.Fatal("a part of the run that was stopped counts as an interruption")
	}
	if stop(errShutdown); !st.interrupted(part) {
		t.Fatal("a part that another one stopped before the shutdown reached it does not count as interrupted")
	}
	late, _ := c.withTimeout(context.Background(), 0)
	<-late.Done()
	if st.interrupted(late) {
		t.Fatal("a part that ran out of time counts as interrupted")
	}
}
