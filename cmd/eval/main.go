// Command eval runs the same cases on several workflow templates of a running server and compares
// how often each gets them right, and what that takes.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/nvcnvn/agent-loop/core"
)

// testCase is one entry of the cases file.
type testCase struct {
	Name  string            `json:"name"`
	Input map[string]string `json:"input"`
	// Check is a command that gets the ended run as JSON on its standard input and exits with 0 if the run did what it should.
	Check []string `json:"check"`
}

type run struct {
	ID            core.RunID     `json:"run_id"`
	SessionID     core.SessionID `json:"session_id"`
	Status        core.RunStatus `json:"status"`
	FailureReason string         `json:"failure_reason,omitempty"`
	Usage         core.Usage     `json:"usage"`
}

// result is how one run of a case on a template went.
type result struct {
	run
	body  []byte // as the server returned it
	wrong string // why it does not count as right
}

type evaluation struct {
	server, key string
	templates   []string
	cases       []testCase
	times       int
	timeout     time.Duration
	poll        time.Duration
	mu          sync.Mutex
	results     [][][]result // per template and case, the runs that are over
}

func main() {
	server := flag.String("server", "http://localhost:8080", "the server to run the cases on")
	templates := flag.String("templates", "", "workflow templates to compare, separated by commas; make one of them a single agent")
	times := flag.Int("n", 5, "how often to run each case on each template")
	parallel := flag.Int("parallel", 4, "how many runs to have going at once")
	timeout := flag.Duration("timeout", 10*time.Minute, "how long a run may take before it is canceled")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: eval -templates team,single [flags] cases.json\nThe API key is read from AGENT_LOOP_API_KEY.\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *templates == "" || flag.NArg() != 1 || *times < 1 || *parallel < 1 {
		flag.Usage()
		os.Exit(2)
	}
	e := &evaluation{
		server: strings.TrimSuffix(*server, "/"), key: os.Getenv("AGENT_LOOP_API_KEY"),
		templates: strings.FieldsFunc(*templates, func(r rune) bool { return r == ',' || r == ' ' }), times: *times, timeout: *timeout, poll: time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // so that a second signal ends this process at once
	err := e.load(flag.Arg(0))
	if err == nil {
		err = e.run(ctx, *parallel)
		e.report(os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "eval:", err)
		os.Exit(1)
	}
}

func (e *evaluation) load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := jsonv2.Unmarshal(data, &e.cases, jsonv2.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for i, c := range e.cases {
		if c.Name == "" || len(c.Check) == 0 {
			return fmt.Errorf("%s: case %d needs a name and a check", path, i+1)
		}
		if _, err := exec.LookPath(c.Check[0]); err != nil {
			return fmt.Errorf("%s: case %s: check: %w", path, c.Name, err)
		}
	}
	if len(e.cases) == 0 {
		return fmt.Errorf("%s: no cases", path)
	}
	return nil
}

// run runs every case, the templates taking turns so that a slow hour hits all alike. An error ends it
// early, with the results there are.
func (e *evaluation) run(ctx context.Context, parallel int) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	e.results = make([][][]result, len(e.templates))
	for t := range e.templates {
		e.results[t] = make([][]result, len(e.cases))
	}
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for range e.times {
		for c := range e.cases {
			for t := range e.templates {
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
				}
				if ctx.Err() != nil {
					break
				}
				wg.Go(func() {
					defer func() { <-slots }()
					r, err := e.try(ctx, e.templates[t], e.cases[c])
					if err != nil {
						cancel(fmt.Errorf("case %s on %s: %w", e.cases[c].Name, e.templates[t], err))
						return
					}
					e.mu.Lock()
					defer e.mu.Unlock()
					e.results[t][c] = append(e.results[t][c], r)
				})
			}
		}
	}
	wg.Wait()
	return context.Cause(ctx)
}

// try runs a case once. An error means that it could not be tried, not that it went wrong.
func (e *evaluation) try(ctx context.Context, template string, c testCase) (result, error) {
	starting, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	var session, r result
	if err := e.persist(starting, http.MethodPost, "/v1/sessions", map[string]string{"title": "eval " + template + ": " + c.Name}, &session); err != nil {
		return result{}, err
	}
	start := map[string]any{"session_id": session.SessionID, "template": template, "input": c.Input, "idempotency_key": "eval-" + core.NewID()}
	if err := e.persist(starting, http.MethodPost, "/v1/runs", start, &r); err != nil {
		return result{}, err
	}
	if err := e.wait(ctx, &r); err != nil || r.wrong != "" {
		return r, err
	}
	if r.Status != core.RunSucceeded {
		r.wrong = string(r.Status) + ": " + r.FailureReason
		return r, nil
	}
	checking, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	check := exec.CommandContext(checking, c.Check[0], c.Check[1:]...)
	check.Stdin, check.WaitDelay = bytes.NewReader(r.body), time.Second
	out, err := check.CombinedOutput()
	switch exit := (*exec.ExitError)(nil); {
	case ctx.Err() != nil:
		return r, ctx.Err()
	case checking.Err() != nil:
		r.wrong = "check: took longer than " + e.timeout.String()
	case errors.As(err, &exit):
		r.wrong = "check: " + cmp.Or(strings.TrimSpace(string(out)), exit.Error())
	case err != nil && !errors.Is(err, exec.ErrWaitDelay): // that is a check which left something running
		return r, err
	}
	return r, nil
}

// wait returns once the run has ended, and cancels it when it takes too long, stops for a person or is not wanted anymore.
func (e *evaluation) wait(ctx context.Context, r *result) error {
	waiting, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	path := "/v1/runs/" + string(r.ID)
	var err error
	for {
		if err = e.persist(waiting, http.MethodGet, path, nil, r); err != nil {
			break
		}
		if r.Status.Terminal() {
			return nil
		}
		if r.Status == core.RunPaused || r.Status == core.RunAwaitingApproval {
			r.wrong = string(r.Status) + ", and nobody is there to go on: " + r.FailureReason
			break
		}
		select {
		case <-waiting.Done():
		case <-time.After(e.poll):
		}
	}
	if ctx.Err() == nil && waiting.Err() != nil {
		err, r.wrong = nil, "took longer than "+e.timeout.String()
	}
	if _, lost := e.call(ctx, http.MethodPost, path+"/cancel", map[string]string{"reason": "eval"}); lost != nil {
		r.wrong += "; it may still be going: " + lost.Error()
	}
	return err
}

// refused is an answer that asking again does not change.
type refused struct{ error }

// persist asks until the server answers, as one that is busy or restarting does again, and reads the answer into out.
func (e *evaluation) persist(ctx context.Context, method, path string, in any, out *result) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		body, err := e.call(ctx, method, path, in)
		if err == nil {
			out.body = body
			return json.Unmarshal(body, &out.run)
		}
		if errors.As(err, new(refused)) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), err)
		case <-time.After(e.poll):
		}
	}
}

// call asks the server once. It hears the answer out even when ctx ends, for a started run needs to be canceled.
func (e *evaluation) call(ctx context.Context, method, path string, in any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	body, err := json.Marshal(in)
	if err != nil {
		return nil, refused{err}
	}
	req, err := http.NewRequestWithContext(ctx, method, e.server+path, bytes.NewReader(body))
	if err != nil {
		return nil, refused{err}
	}
	req.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode < 300 {
		return answer, err
	}
	err = fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(answer[:min(len(answer), 1000)]))
	if resp.StatusCode < 500 {
		err = refused{err}
	}
	return nil, err
}

func (e *evaluation) report(to io.Writer) {
	w := tabwriter.NewWriter(to, 0, 0, 3, ' ', 0)
	row := func(name string, cell func(t int) string) {
		fmt.Fprint(w, name)
		for t := range e.templates {
			fmt.Fprint(w, "\t", cell(t))
		}
		fmt.Fprintln(w)
	}
	right := func(runs []result) string {
		n := 0
		for _, r := range runs {
			if r.wrong == "" {
				n++
			}
		}
		return fmt.Sprintf("%d/%d", n, len(runs))
	}
	all := func(t int) []result {
		var out []result
		for _, runs := range e.results[t] {
			out = append(out, runs...)
		}
		return out
	}
	mean := func(t int, of func(core.Usage) int64) int64 {
		var sum int64
		for _, r := range all(t) {
			sum += of(r.Usage)
		}
		return sum / int64(max(1, len(all(t))))
	}
	row("", func(t int) string { return e.templates[t] })
	row("right", func(t int) string { return right(all(t)) })
	for c := range e.cases {
		row("  "+e.cases[c].Name, func(t int) string { return right(e.results[t][c]) })
	}
	row("tokens per run", func(t int) string { return fmt.Sprint(mean(t, func(u core.Usage) int64 { return u.TotalTokens })) })
	row("cost units per run", func(t int) string { return fmt.Sprint(mean(t, func(u core.Usage) int64 { return u.CostUnits })) })
	row("time per run", func(t int) string {
		return time.Duration(mean(t, func(u core.Usage) int64 { return int64(u.Runtime) })).Round(100 * time.Millisecond).String()
	})
	_ = w.Flush()
	for t := range e.templates {
		for c := range e.cases {
			for _, r := range e.results[t][c] {
				if r.wrong != "" {
					fmt.Fprintf(to, "\n%s on %s, run %s: %s\n", e.cases[c].Name, e.templates[t], r.ID, r.wrong)
				}
			}
		}
	}
}
