package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/agent-loop/core"
	"github.com/nvcnvn/agent-loop/model"
	"github.com/nvcnvn/agent-loop/runtime"
	"github.com/nvcnvn/agent-loop/store"
	"github.com/nvcnvn/agent-loop/tool"
)

// dyingStore is the store as a process sees it that dies after left commits: nothing it writes later arrives.
// With once, only the next commit is lost.
type dyingStore struct {
	store.Store
	once  bool
	mu    sync.Mutex
	left  int
	stall bool   // renews no lease
	last  string // it dies after storing an event with this text
}

// claimOnceFree claims the run when the lease of the process executing it has passed.
func claimOnceFree(ctx context.Context, t *testing.T, s store.Store, run core.RunID, lease time.Duration) store.Claim {
	t.Helper()
	for {
		claim, err := s.ClaimRun(ctx, core.DefaultTenant, run, "test", lease)
		if err == nil {
			return claim
		}
		if time.Sleep(time.Millisecond); ctx.Err() != nil {
			t.Fatal(err)
		}
	}
}

// leaseOn is short for a process that dies, as others wait for it to pass; one that lives must be able to renew it.
func leaseOn(s store.Store) time.Duration {
	if _, dies := s.(*dyingStore); dies {
		return 15 * time.Millisecond
	}
	return time.Second
}

var errDied = errors.New("the process died")

// stoppedHere reports whether err is Wait's for a run its process stopped before the end;
// a Wait that starts after that is no longer told why.
func stoppedHere(err error) bool {
	return errors.Is(err, errDied) || errors.Is(err, core.ErrNotFound) || errors.Is(err, store.ErrClaimLost)
}

func (d *dyingStore) Commit(ctx context.Context, c store.Change) ([]core.Event, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.left--
	if d.left == -1 || d.left < 0 && !d.once {
		return nil, errDied
	}
	if d.last != "" && slices.ContainsFunc(c.Events, func(ev core.Event) bool { return strings.Contains(string(ev.Payload), d.last) }) {
		d.left = 0
	}
	return d.Store.Commit(ctx, c)
}

func (d *dyingStore) RenewClaim(ctx context.Context, id core.RunID, token int64, lease time.Duration) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.left <= 0 && !d.once {
		return false, errDied
	}
	if d.stall {
		return false, nil
	}
	return d.Store.RenewClaim(ctx, id, token, lease)
}

func (d *dyingStore) dead() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.left < 0 && !d.once {
		return errDied
	}
	return nil
}

func (d *dyingStore) GetRun(ctx context.Context, tenant core.TenantID, id core.RunID) (store.Run, error) {
	if err := d.dead(); err != nil {
		return store.Run{}, err
	}
	return d.Store.GetRun(ctx, tenant, id)
}

func (d *dyingStore) NextRun(ctx context.Context, w store.Worker) (store.Claim, error) {
	if err := d.dead(); err != nil {
		return store.Claim{}, err
	}
	return d.Store.NextRun(ctx, w)
}

// replyFunc is a model whose reply depends only on the conversation, so asking it again after a restart gives the same one.
type replyFunc func(model.ChatRequest) model.ChatResponse

func (replyFunc) Name() string { return "reply-func" }
func (replyFunc) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{ToolCalling: true}, nil
}
func (f replyFunc) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	return f(req), ctx.Err()
}

func callTools(calls ...string) model.ChatResponse {
	r := model.ChatResponse{Message: model.Message{Role: model.RoleAssistant}}
	for i, c := range calls {
		name, input, _ := strings.Cut(c, " ")
		r.ToolCalls = append(r.ToolCalls, model.ToolCall{ID: fmt.Sprint("call-", i), Name: name, Input: json.RawMessage(input)})
	}
	r.Message.ToolCalls = r.ToolCalls
	return r
}

func answer(text string) model.ChatResponse {
	return model.ChatResponse{Message: model.Message{Role: model.RoleAssistant, Content: text}}
}

func toolAnswers(req model.ChatRequest) []model.Message {
	return slices.DeleteFunc(slices.Clone(req.Messages), func(m model.Message) bool { return m.Role != model.RoleTool })
}

// effects is what tools did in the outside world, which outlives every process.
type effects struct {
	mu      sync.Mutex
	refunds map[string]int // calls per idempotency key
	emails  int
}

func (e *effects) registry(t *testing.T) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	for _, d := range []struct {
		def core.ToolDefinition
		run func(tool.Call)
	}{
		{core.ToolDefinition{Name: "refund", Idempotency: core.IdemConditionalIdempotent, SideEffect: core.SideWriteExternal}, func(c tool.Call) { e.refunds[c.IdempotencyKey]++ }},
		{core.ToolDefinition{Name: "email", Idempotency: core.IdemNonIdempotent, SideEffect: core.SideWriteExternal}, func(tool.Call) { e.emails++ }},
		{core.ToolDefinition{Name: "lookup", SideEffect: core.SideReadExternal, Concurrency: core.ConcurrencyParallelRead}, func(tool.Call) {}},
	} {
		d.def.ID = core.ToolID(d.def.Name)
		if err := reg.Register(d.def, tool.ExecutorFunc(func(_ context.Context, c tool.Call) (tool.Result, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			d.run(c)
			return tool.Result{Output: json.RawMessage(`{"z":1,"ok":true}`), Artifacts: []tool.Artifact{{Name: d.def.Name, Content: []byte("x")}}}, nil
		})); err != nil {
			t.Fatal(err)
		}
	}
	return reg
}

func supportDesk(t *testing.T, s store.Store, owner string, e *effects) *runtime.Orchestrator {
	t.Helper()
	lead := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		switch len(toolAnswers(req)) {
		case 0:
			return callTools(`refund {"order":7}`, `email {"to":"a@example.com"}`, `delegate {"agent":"helper","task":"check stock"}`)
		case 3:
			return callTools(`lookup {"order":7}`)
		default:
			return answer("refunded")
		}
	})
	helper := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if len(toolAnswers(req)) == 0 {
			return callTools(`lookup {"item":1}`)
		}
		return answer("in stock")
	})
	writer := replyFunc(func(req model.ChatRequest) model.ChatResponse { return answer("note") })
	o := runtime.NewOrchestrator(s, e.registry(t), []runtime.Agent{
		{Name: "lead", Model: "m", Provider: lead, Tools: []string{"refund", "email", "lookup"}, Children: []string{"helper"}},
		{Name: "helper", Model: "m", Provider: helper, Tools: []string{"lookup"}},
		{Name: "writer", Model: "m", Provider: writer},
	})
	o.Owner, o.Lease, o.IdleWarnAfter = owner, leaseOn(s), 0
	return o
}

var deskWorkflow = runtime.Workflow{Name: "desk", Stages: []runtime.Stage{
	{Name: "handle", Agents: []runtime.AgentStep{{Name: "lead", Prompt: "refund order 7"}}},
	{Name: "notes", Kind: runtime.StageParallel, Agents: []runtime.AgentStep{{Name: "writer", Prompt: "for the customer: {{stage.handle}}"}, {Name: "writer", Prompt: "for us: {{stage.handle}}"}}},
}}

// takeOver recovers the run with o once the lease of the process that died has passed, and waits for its end.
func takeOver(ctx context.Context, t *testing.T, o *runtime.Orchestrator, run core.RunID) runtime.Result {
	t.Helper()
	for {
		n, err := o.Recover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// A process that lost only one write goes on with the run itself.
		if r, err := o.Store.GetRun(ctx, core.DefaultTenant, run); n == 1 || err == nil && r.Status.Terminal() {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the run was never taken over")
		case <-time.After(2 * time.Millisecond):
		}
	}
	res, err := o.Wait(ctx, core.DefaultTenant, run)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Acceptance: §Session and Run Lifecycle #4 – wherever a process dies, the next one finishes the run without losing or repeating work.
func TestRunSurvivesDeathAtEveryStep(t *testing.T) {
	start := func(t *testing.T, left int, once bool) (died bool, run core.RunID, sid core.SessionID, s *store.MemStore, e *effects) {
		ctx, cancel := waitCtx()
		defer cancel()
		s = store.NewMemStore()
		sid, _ = s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
		e = &effects{refunds: map[string]int{}}
		a := supportDesk(t, &dyingStore{Store: s, left: left, once: once}, "a", e)
		run, err := a.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: deskWorkflow})
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.Wait(ctx, core.DefaultTenant, run)
		if err != nil && !stoppedHere(err) {
			t.Fatalf("a run whose write failed ended with %v", err)
		}
		return err != nil, run, sid, s, e
	}
	steps := 1
	for ; ; steps++ {
		if died, _, _, _, _ := start(t, steps, false); !died {
			break
		}
	}
	if steps < 20 {
		t.Fatalf("the run takes %d writes; the sweep expects more to die between", steps)
	}
	for i := range 2 * (steps - 1) {
		left, once := i/2+1, i%2 == 1
		t.Run(fmt.Sprintf("after %d writes, once=%t", left, once), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := waitCtx()
			defer cancel()
			_, run, sid, s, e := start(t, left, once)
			b := supportDesk(t, s, "b", e)
			res := takeOver(ctx, t, b, run)
			if res.Status != core.RunSucceeded || res.Outputs["handle"] != "refunded" || res.Outputs["notes"] != "writer=note\nwriter=note" {
				t.Fatalf("result %+v", res)
			}
			if len(e.refunds) != 1 {
				t.Errorf("the payment service saw %d idempotency keys for one refund: %v", len(e.refunds), e.refunds)
			}
			if e.emails > 1 {
				t.Errorf("%d emails sent", e.emails)
			}
			tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run)
			for _, task := range tasks {
				if task.Status != core.TaskCompleted {
					t.Errorf("task of %s is %s: %s", task.AgentName, task.Status, task.Error)
				}
			}
			if len(tasks) != 4 || res.Usage.SubAgents != 4 || res.Usage.ToolCalls != 5 {
				t.Errorf("%d tasks, usage %+v; want 4 tasks and 5 tool calls", len(tasks), res.Usage)
			}
			messages, _ := s.ListMessages(ctx, core.DefaultTenant, sid)
			if len(messages) != 4 {
				t.Errorf("%d messages, want one per task", len(messages))
			}
			artifacts, _ := s.ListRunArtifacts(ctx, core.DefaultTenant, run)
			events, _ := s.ListRunEvents(ctx, core.DefaultTenant, run, 0, 0)
			completed := map[core.StepID]int{}
			replies := 0
			for _, ev := range events {
				if ev.Type == core.EvModelCompleted {
					replies++
				}
				if ev.Type == core.EvToolCompleted {
					completed[ev.StepID]++
				}
			}
			if replies != 7 {
				t.Errorf("%d model replies, want 7: a stored reply is not asked for again", replies)
			}
			unknown := 0
			for _, ev := range events {
				if ev.Type == core.EvToolCompleted && strings.Contains(string(ev.Payload), "may or may not have taken effect") {
					unknown++
				}
			}
			if len(completed) != 5 || len(artifacts) != 4-unknown {
				t.Errorf("%d tool calls with a result and %d artifacts, %d outcomes unknown", len(completed), len(artifacts), unknown)
			}
			for step, n := range completed {
				if n != 1 {
					t.Errorf("tool call %s has %d results", step, n)
				}
			}
			if _, err := runtime.Replay(ctx, s, core.DefaultTenant, run); err != nil {
				t.Errorf("replay: %v", err)
			}
			if again, err := b.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil || again.Outputs["handle"] != "refunded" {
				t.Errorf("re-execution %+v: %v", again, err)
			}
		})
	}
}

// oneAgent is a process running a one-stage workflow of an agent, whose claims last lease.
func oneAgent(t *testing.T, s store.Store, owner string, reply replyFunc, e *effects) *runtime.Orchestrator {
	t.Helper()
	o := runtime.NewOrchestrator(s, e.registry(t), []runtime.Agent{{Name: "a", Model: "m", Provider: reply, Tools: []string{"email", "lookup"}}})
	o.Owner, o.Lease, o.IdleWarnAfter = owner, leaseOn(s), 0
	return o
}

func startAndDie(ctx context.Context, t *testing.T, s store.Store, left int, reply replyFunc, e *effects, wf runtime.Workflow) core.RunID {
	t.Helper()
	sid, err := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if err != nil {
		t.Fatal(err)
	}
	a := oneAgent(t, &dyingStore{Store: s, left: left}, "first", reply, e)
	run, err := a.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
		t.Fatalf("the first process did not die: %v", err)
	}
	return run
}

func TestCutOffCallWithUnknownOutcomeIsNotRepeated(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	var told string
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if a := toolAnswers(req); len(a) > 0 {
			told = a[0].Content
			return answer("asked the user to check")
		}
		return callTools(`email {"to":"a@example.com"}`)
	})
	// Created, running, task, model call, reply, scheduled and started are stored; the result is not.
	run := startAndDie(ctx, t, s, 7, reply, e, oneStage("a"))
	if e.emails != 1 {
		t.Fatalf("%d emails before the death, want 1", e.emails)
	}
	res := takeOver(ctx, t, oneAgent(t, s, "second", reply, e), run)
	if e.emails != 1 || res.Status != core.RunSucceeded || !strings.Contains(told, "may or may not have taken effect") {
		t.Fatalf("%d emails, model told %q, result %+v", e.emails, told, res)
	}
}

func TestRunThatKeepsKillingItsProcessFails(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	reply := replyFunc(func(model.ChatRequest) model.ChatResponse { return answer("never stored") })
	run := startAndDie(ctx, t, s, 4, reply, e, oneStage("a"))
	deaths := 1
	for ; deaths < 20; deaths++ {
		// Resuming and the model call are stored, the reply is not.
		o := oneAgent(t, &dyingStore{Store: s, left: 4}, fmt.Sprint("process ", deaths), reply, e)
		for {
			n, err := o.Recover(ctx)
			if err != nil && n == 0 { // with the run claimed, the process may die before it has looked for another
				t.Fatal(err)
			}
			if stored, _ := s.GetRun(ctx, core.DefaultTenant, run); n == 1 || stored.Status.Terminal() {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		parked(ctx, t, o)
		if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status.Terminal() {
			break
		}
	}
	stored, err := s.GetRun(ctx, core.DefaultTenant, run)
	if err != nil || stored.Status != core.RunFailed || !strings.Contains(stored.FailureReason, "stopped without storing") || deaths != 5 {
		t.Fatalf("after %d deaths: %s %q %v", deaths, stored.Status, stored.FailureReason, err)
	}
	tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run)
	if len(tasks) != 1 || tasks[0].Status != core.TaskFailed {
		t.Fatalf("tasks %+v", tasks)
	}
	// Someone who fixed the cause can still resume it.
	o := oneAgent(t, s, "fixed", reply, e)
	go o.Serve(ctx) // the last process may still claim the run and die
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.SubAgents != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestResumedRunKeepsTheAgentsItStartedWith(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	var asked []model.ChatRequest
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse { asked = append(asked, req); return answer("ok") })
	run := startAndDie(ctx, t, s, 2, reply, e, oneStage("a"))
	edited := oneAgent(t, s, "second", reply, e)
	edited.Agents["a"] = runtime.Agent{Name: "a", Model: "new-model", Instructions: "new prompt", Provider: reply}
	takeOver(ctx, t, edited, run)
	if len(asked) != 1 || asked[0].Model != "m" || len(asked[0].Tools) != 2 {
		t.Fatalf("resumed with %+v", asked)
	}
}

func TestResumeDoesNotRepeatAPartlyFailedStage(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	var mu sync.Mutex
	asked := map[string]int{}
	failing := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		mu.Lock()
		defer mu.Unlock()
		prompt := req.Messages[len(req.Messages)-1].Content
		asked[prompt]++
		if prompt == "bad" {
			return model.ChatResponse{}
		}
		return answer("ok " + prompt)
	})
	wf := runtime.Workflow{Stages: []runtime.Stage{
		{Name: "vote", Kind: runtime.StageParallel, FailurePolicy: runtime.BestEffort, Agents: []runtime.AgentStep{{Name: "a", Prompt: "good"}, {Name: "a", Prompt: "bad"}}},
		{Name: "sum", Agents: []runtime.AgentStep{{Name: "a", Prompt: "sum {{stage.vote}}"}}},
	}}
	in := func(o *runtime.Orchestrator) *runtime.Orchestrator {
		a := o.Agents["a"]
		a.MaxToolLoops = 1
		o.Agents["a"] = a
		return o
	}
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	d := &dyingStore{Store: s, left: 1000}
	first := in(oneAgent(t, d, "first", replyFunc(func(req model.ChatRequest) model.ChatResponse {
		if strings.HasPrefix(req.Messages[len(req.Messages)-1].Content, "sum") {
			d.mu.Lock()
			d.left = 0
			d.mu.Unlock()
		}
		return failing(req)
	}), e))
	run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Wait(ctx, core.DefaultTenant, run); !stoppedHere(err) {
		t.Fatalf("the first process did not die: %v", err)
	}
	before := maps.Clone(asked)
	res := takeOver(ctx, t, in(oneAgent(t, s, "second", failing, e)), run)
	if res.Status != core.RunSucceeded || asked["good"] != before["good"] || asked["bad"] != before["bad"] {
		t.Fatalf("result %+v; asked %v before the death and %v in all", res, before, asked)
	}
}

func TestReExecuteKeepsToolOutputExactly(t *testing.T) {
	for _, output := range []string{`{"b":1,"a":2}`, `{ "html": "<b>&</b>" }`, `not json <b>`, `"a\u0000b"`, ``} {
		t.Run(output, func(t *testing.T) {
			reg := tool.NewRegistry()
			if err := reg.Register(core.ToolDefinition{ID: "fetch", Name: "fetch"}, tool.ExecutorFunc(func(context.Context, tool.Call) (tool.Result, error) {
				return tool.Result{Output: json.RawMessage(output)}, nil
			})); err != nil {
				t.Fatal(err)
			}
			s := store.NewMemStore()
			o := runtime.NewOrchestrator(s, reg, []runtime.Agent{{Name: "a", Model: "m", Tools: []string{"fetch"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
				if len(toolAnswers(req)) == 0 {
					return callTools(`fetch {}`)
				}
				return answer("done")
			})}})
			ctx, cancel := waitCtx()
			defer cancel()
			sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
			run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := o.Wait(ctx, core.DefaultTenant, run); err != nil {
				t.Fatal(err)
			}
			if _, err := o.ReExecute(ctx, core.DefaultTenant, run, core.DefaultPrincipal); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestShutdownLeavesCallsThatHadNotBegunToTheNextProcess(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e, running := store.NewMemStore(), &effects{refunds: map[string]int{}}, make(chan struct{}, 2)
	reg := e.registry(t)
	if err := reg.Register(core.ToolDefinition{ID: "slow", Name: "slow", Idempotency: core.IdemIdempotent}, tool.ExecutorFunc(func(ctx context.Context, _ tool.Call) (tool.Result, error) {
		running <- struct{}{}
		if len(running) == 1 { // the first process is shut down during the call
			<-ctx.Done()
		}
		return tool.Result{Output: json.RawMessage(`{}`)}, ctx.Err()
	})); err != nil {
		t.Fatal(err)
	}
	process := func(owner string) *runtime.Orchestrator {
		o := runtime.NewOrchestrator(s, reg, []runtime.Agent{{Name: "a", Model: "m", Tools: []string{"slow", "email"}, Provider: replyFunc(func(req model.ChatRequest) model.ChatResponse {
			if len(toolAnswers(req)) == 0 {
				return callTools(`slow {}`, `email {}`)
			}
			return answer("done")
		})}})
		o.Owner = owner
		return o
	}
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	first := process("first")
	run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
	if err != nil {
		t.Fatal(err)
	}
	for len(running) == 0 {
		time.Sleep(time.Millisecond)
	}
	now, stop := context.WithCancel(ctx)
	stop()
	_ = first.Shutdown(now)
	if e.emails != 0 {
		t.Fatal("a call began after the shutdown")
	}
	if res := takeOver(ctx, t, process("second"), run); res.Status != core.RunSucceeded || e.emails != 1 {
		t.Fatalf("%d emails sent, want 1: %+v", e.emails, res)
	}
}

func TestResumeThatCannotBeStoredCountsNoUsage(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	reply := replyFunc(func(req model.ChatRequest) model.ChatResponse {
		r := answer("done")
		if len(toolAnswers(req)) == 0 {
			r = callTools(`lookup {}`)
		}
		r.Usage.TotalTokens = 100
		return r
	})
	run := startAndDie(ctx, t, s, 8, reply, e, oneStage("a"))
	second := oneAgent(t, &dyingStore{Store: s, once: true}, "second", reply, e)
	lost := 0
	for r := (store.Run{}); !r.Status.Terminal(); time.Sleep(2 * time.Millisecond) {
		if _, err := second.Recover(ctx); err != nil {
			lost++
		}
		if r, _ = s.GetRun(ctx, core.DefaultTenant, run); ctx.Err() != nil {
			t.Fatalf("the run is %s", r.Status)
		}
	}
	if lost != 1 {
		t.Fatalf("%d resumes were lost, want 1", lost)
	}
	if res, err := second.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.TotalTokens != 200 || res.Usage.ModelCalls != 2 {
		t.Fatalf("%+v: %v", res, err)
	}
}

func TestRunsBehindOneThatKillsItsProcessesAreNotBlamed(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e, hang, asked := store.NewMemStore(), &effects{refunds: map[string]int{}}, make(chan struct{}), make(chan struct{}, 1)
	defer close(hang)
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	const deaths = 7
	runs := make([]core.RunID, deaths+1)
	for n := range deaths {
		d := &dyingStore{Store: s, left: 1 << 30}
		o := oneAgent(t, d, fmt.Sprint("process ", n), func(model.ChatRequest) model.ChatResponse {
			asked <- struct{}{}
			<-hang
			return answer("x")
		}, e)
		o.MaxActiveRuns = 1
		var err error
		for i := range runs {
			if n == 0 && err == nil {
				runs[i], err = o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: oneStage("a")})
			}
		}
		if n > 0 {
			_, err = o.Recover(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		<-asked
		d.mu.Lock()
		d.left = 0
		d.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
	}
	for _, run := range runs {
		r, _ := s.GetRun(ctx, core.DefaultTenant, run)
		if tasks, _ := s.ListRunTasks(ctx, core.DefaultTenant, run); r.Status.Terminal() && len(tasks) == 0 {
			t.Errorf("a run that never left the queue is %s: %s", r.Status, r.FailureReason)
		}
	}
}

func TestWaitingForAPersonIsNotAStall(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, e := store.NewMemStore(), &effects{refunds: map[string]int{}}
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	wf := oneStage("a")
	wf.Stages[0].ApproveStart = true
	var run core.RunID
	for n := range 8 {
		d := &dyingStore{Store: s, left: 1 << 30}
		o := oneAgent(t, d, fmt.Sprint("process ", n), func(model.ChatRequest) model.ChatResponse { return answer("x") }, e)
		var err error
		if n == 0 {
			run, err = o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
		} else {
			_, err = o.Recover(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		if r, _ := s.GetRun(ctx, core.DefaultTenant, run); r.Status != core.RunAwaitingApproval {
			t.Fatalf("after %d deaths the run is %s: %s", n, r.Status, r.FailureReason)
		}
		d.mu.Lock()
		d.left = 0
		d.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
	}
}

// failsOrHangs fails calls prompted with "fails" and hangs in the others.
type failsOrHangs struct {
	replyFunc // for the rest of model.Provider
	failed    atomic.Int32
}

func (p *failsOrHangs) Chat(ctx context.Context, req model.ChatRequest) (model.ChatResponse, error) {
	if lastPrompt(req) == "fails" {
		p.failed.Add(1)
		return model.ChatResponse{}, errors.New("down")
	}
	<-ctx.Done()
	return model.ChatResponse{}, ctx.Err()
}

// providerFunc answers model calls that may fail or hang.
type providerFunc func(context.Context) (string, error)

func (f providerFunc) Name() string { return "func" }
func (f providerFunc) Capabilities(context.Context, string) (model.Capabilities, error) {
	return model.Capabilities{}, nil
}
func (f providerFunc) Chat(ctx context.Context, _ model.ChatRequest) (model.ChatResponse, error) {
	content, err := f(ctx)
	return answer(content), err
}

func TestAShutdownKeepsTheRetriesAPersonGave(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, asked, hangs := store.NewMemStore(), 0, make(chan struct{})
	process := func(owner string) *runtime.Orchestrator {
		o := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "a", Model: "m", Provider: providerFunc(func(ctx context.Context) (string, error) {
			switch asked++; asked {
			case 5:
				close(hangs)
				<-ctx.Done()
				return "", ctx.Err()
			case 7:
				return "ok", nil
			}
			return "", errors.New("down")
		})}})
		o.Owner = owner
		return o
	}
	first := process("first")
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	wf := oneStage("a")
	wf.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 3}
	run, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Wait(ctx, core.DefaultTenant, run); err == nil || asked != 3 {
		t.Fatalf("%v after %d attempts of 3", err, asked)
	}
	if err := first.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	<-hangs // in the second of the three new attempts
	now, stop := context.WithCancel(ctx)
	stop()
	_ = first.Shutdown(now)
	if res := takeOver(ctx, t, process("second"), run); res.Status != core.RunSucceeded || asked != 7 {
		t.Fatalf("%d model calls: %+v", asked, res)
	}
}

func TestAShutdownGivesNoRetriesBack(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	s, p := store.NewMemStore(), &failsOrHangs{}
	process := func(owner string) *runtime.Orchestrator {
		o := runtime.NewOrchestrator(s, tool.NewRegistry(), []runtime.Agent{{Name: "a", Model: "m", Provider: p}})
		o.Owner = owner
		return o
	}
	settles := func(after int32) {
		t.Helper()
		for p.failed.Load() < after {
			if time.Sleep(time.Millisecond); ctx.Err() != nil {
				t.Fatalf("%d failed calls, want %d", p.failed.Load(), after)
			}
		}
		if time.Sleep(50 * time.Millisecond); p.failed.Load() != after {
			t.Fatalf("%d failed calls, want %d", p.failed.Load(), after)
		}
	}
	first := process("first")
	sid, _ := s.CreateSession(ctx, store.Session{TenantID: core.DefaultTenant, CreatedBy: core.DefaultPrincipal})
	if _, err := first.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: runtime.Workflow{Stages: []runtime.Stage{{
		Name: "s", Kind: runtime.StageParallel, FailurePolicy: runtime.WaitAll, Retry: runtime.RetryPolicy{MaxAttempts: 2},
		Agents: []runtime.AgentStep{{Name: "a", Prompt: "fails"}, {Name: "a", Prompt: "hangs"}},
	}}}}); err != nil {
		t.Fatal(err)
	}
	settles(2)
	now, stop := context.WithCancel(ctx)
	stop()
	_ = first.Shutdown(now)
	second := process("second")
	if n, err := second.Recover(ctx); n != 1 || err != nil {
		t.Fatalf("%d runs recovered: %v", n, err)
	}
	settles(3)
	_ = second.Shutdown(now)
}

func TestResumedRunGetsItsRetriesAgain(t *testing.T) {
	ctx, cancel := waitCtx()
	defer cancel()
	down := model.MockResponse{Err: errors.New("down")}
	o, _, sid := setup(t, []runtime.Agent{{Name: "a", Model: "m", Provider: model.NewMockProvider(down, down, down, model.MockResponse{Content: "ok"})}})
	wf := oneStage("a")
	wf.Stages[0].Retry = runtime.RetryPolicy{MaxAttempts: 2}
	run, err := o.StartRun(ctx, runtime.StartRunInput{SessionID: sid, Workflow: wf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Wait(ctx, core.DefaultTenant, run); err == nil {
		t.Fatal("two failed attempts of two succeeded")
	}
	if err := o.Resume(ctx, core.DefaultTenant, run, core.DefaultPrincipal, core.Limits{}); err != nil {
		t.Fatal(err)
	}
	if res, err := o.Wait(ctx, core.DefaultTenant, run); err != nil || res.Usage.ModelCalls != 4 {
		t.Fatalf("%+v: %v", res, err)
	}
}
