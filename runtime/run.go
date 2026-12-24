package runtime

import (
	"context"
	"iter"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/store"
)

// Ask is the run of one agent on one prompt; its answer is the output "answer".
func Ask(agent, prompt string) StartRunInput {
	return StartRunInput{
		Workflow: Workflow{Name: agent, Stages: []Stage{{Name: "answer", Agents: []AgentStep{{Name: agent, Prompt: "{{input.prompt}}"}}}}},
		Input:    map[string]string{"prompt": prompt},
	}
}

// Run starts a run, in a new session unless in names one, and yields its events until it ends or is
// paused, and then the error if it did not succeed. The run goes on when the caller leaves the loop.
func (o *Orchestrator) Run(ctx context.Context, in StartRunInput) iter.Seq2[core.Event, error] {
	return func(yield func(core.Event, error) bool) {
		run, tenant, err := o.startNew(ctx, in)
		if err != nil {
			yield(core.Event{}, err)
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		news, stop := o.Store.Subscribe(ctx, run, 0)
		defer stop()
		ended := make(chan error, 1)
		go func() {
			_, err := o.Wait(ctx, tenant, run)
			ended <- err
		}()
		var end error
		for seq, done := int64(0), false; !done; {
			select {
			case ev, ok := <-news:
				if !ok {
					news = nil
				}
				if ev.Sequence <= seq {
					continue
				}
			case end = <-ended:
				done = true
			}
			// read from the store, as a subscription drops what its reader is too slow for
			events, err := o.Store.ListRunEvents(ctx, tenant, run, seq, 0)
			if err != nil {
				yield(core.Event{}, err)
				return
			}
			for _, ev := range events {
				if seq = ev.Sequence; !yield(ev, nil) {
					return
				}
			}
		}
		if end != nil {
			yield(core.Event{}, end)
		}
	}
}

func (o *Orchestrator) startNew(ctx context.Context, in StartRunInput) (core.RunID, core.TenantID, error) {
	if in.TenantID == "" {
		in.TenantID = core.DefaultTenant
	}
	if in.PrincipalID == "" {
		in.PrincipalID = core.DefaultPrincipal
	}
	if in.SessionID == "" {
		var err error
		if in.SessionID, err = o.Store.CreateSession(ctx, store.Session{TenantID: in.TenantID, CreatedBy: in.PrincipalID}); err != nil {
			return "", "", err
		}
	}
	run, err := o.StartRun(ctx, in)
	return run, in.TenantID, err
}
