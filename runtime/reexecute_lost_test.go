package runtime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// createOnly is a store that takes new runs and no other change.
type createOnly struct{ store.Store }

func (s createOnly) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	if c.Create == nil {
		return nil, errors.New("no space left on device")
	}
	return s.Store.Commit(ctx, c)
}

func TestCopyThatStoppedIsReportedToWhoWaitsLater(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s := createOnly{store.NewMemStore()}
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := recordedOutputs(nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewOrchestrator(s, tool.NewRegistry(), []Agent{{Name: "a", Model: "m"}}).replayOrchestrator(recorded)
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.StartRun(ctx, StartRunInput{SessionID: sid, Workflow: Ask("a", "x").Workflow})
	if err != nil {
		t.Fatal(err)
	}
	for stopped := false; !stopped; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		st := c.runs[id]
		c.mu.Unlock()
		if stopped = st == nil; !stopped {
			select {
			case <-st.done:
				stopped = true
			default:
			}
		}
	}
	if _, err := c.Wait(ctx, core.DefaultTenant, id); !errors.Is(err, errStore) {
		t.Fatal(err)
	}
}
