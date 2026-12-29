// Cutover finds out whether a Postgres migration is safe by attacking it, and repairs the plan until it holds.
//
//	cutover try <case> [strategy]   one run in the terminal
//	cutover serve                   the website
//	cutover work                    do the website's runs on this machine
//	cutover bench <cases> <results> compare strategies on every case in a folder
//	cutover export <run>            print a finished run as a recording
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"cutover/agent"
	"cutover/lab"
	"cutover/run"
	"cutover/web"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "cutover:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string) error {
	name := ""
	if len(args) > 0 {
		name = args[0]
	}
	log, err := run.Open(env("CUTOVER_LOG", "cutover.db"))
	if err != nil {
		return err
	}
	defer log.Close()
	switch name {
	case "try":
		if len(args) < 2 {
			return errors.New("usage: cutover try <case> [cutover|one_call|checklist]")
		}
		strategy := run.Cutover
		if len(args) > 2 {
			strategy = run.Strategy(args[2])
		}
		return try(ctx, log, args[1], strategy)
	case "work":
		return supervise(ctx, web.Remote{Site: os.Getenv("CUTOVER_SITE"), Token: os.Getenv("CUTOVER_TOKEN")})
	case "work-child":
		w, err := newWorker(web.Remote{Site: os.Getenv("CUTOVER_SITE"), Token: os.Getenv("CUTOVER_TOKEN")})
		if err != nil {
			return err
		}
		return w.Work(ctx)
	case "serve":
		return serve(ctx, log)
	case "bench":
		if len(args) < 3 {
			return errors.New("usage: cutover bench <case folder> <results folder>")
		}
		return bench(ctx, log, args[1], args[2])
	case "export":
		if len(args) < 2 {
			return errors.New("usage: cutover export <run>")
		}
		entries, err := log.Read(ctx, args[1], 0)
		if err != nil {
			return err
		}
		out := json.NewEncoder(os.Stdout)
		for _, e := range entries {
			if err := out.Encode(e); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New("usage: cutover try <case> [strategy] | serve | work | bench <cases> <results> | export <run>")
}

func env(key, otherwise string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return otherwise
}

type openLab struct{ *lab.Lab }

func (l openLab) Problem() agent.Problem {
	return agent.Problem{Before: l.Before, Target: l.Target, Change: l.Case.Change, Rows: l.Case.Rows, Old: l.Case.Old, New: l.Case.New}
}

func opener(url string) func(context.Context, lab.Case) (run.Lab, func(), error) {
	return func(ctx context.Context, c lab.Case) (run.Lab, func(), error) {
		l, err := lab.Open(ctx, url, c)
		if err != nil {
			return nil, nil, err
		}
		return openLab{l}, l.Close, nil
	}
}

func newWorker(store run.Store) (*run.Worker, error) {
	cases, err := lab.Cases()
	if err != nil {
		return nil, err
	}
	budget, err := strconv.ParseFloat(env("CUTOVER_BUDGET_USD", "2"), 64)
	if err != nil {
		return nil, fmt.Errorf("CUTOVER_BUDGET_USD: %w", err)
	}
	spending := &meter{Client: agent.New(), book: spendBook, budget: budget}
	return &run.Worker{
		Store:  store,
		Cases:  cases,
		Agents: spending,
		Open:   opener(os.Getenv("DATABASE_URL")),
		Budget: budget,
		Afford: func(context.Context) (bool, error) { return spending.reserve() },
	}, nil
}

// meter keeps the cost of every model call in a file on the runner, so clearing the website cannot reset the budget.
type meter struct {
	*agent.Client
	*book
	budget float64
}

// book is shared by every worker in this process, so parallel runs cannot pass the budget together.
type book struct {
	path string
	mu   sync.Mutex
	held int
	free *sync.Cond
}

var spendBook = func() *book {
	b := &book{path: env("CUTOVER_SPEND", "spend.log")}
	b.free = sync.NewCond(&b.mu)
	return b
}()

// reserve holds the worst cost of one agent step. It waits while other steps hold money that they may give back.
func (m *meter) reserve() (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		spent, err := m.total()
		if err != nil {
			return false, err
		}
		if spent+float64(m.held+1)*agent.WorstCall <= m.budget {
			m.held++
			return true, nil
		}
		if m.held == 0 {
			return false, nil
		}
		m.free.Wait()
	}
}

func (m *meter) release() {
	m.mu.Lock()
	m.held--
	m.mu.Unlock()
	m.free.Broadcast()
}

func (m *book) total() (usd float64, err error) {
	data, err := os.ReadFile(m.path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	for _, line := range strings.Fields(string(data)) {
		v, bad := strconv.ParseFloat(line, 64)
		if bad != nil {
			return 0, bad
		}
		usd += v
	}
	return usd, err
}

func (m *meter) record(on func(agent.Call)) func(agent.Call) {
	return func(c agent.Call) {
		f, err := os.OpenFile(m.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = fmt.Fprintf(f, "%.6f\n", c.USD)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "could not record spend:", err)
		}
		on(c)
	}
}

func (m *meter) Plan(ctx context.Context, b agent.PlannerBrief, on func(agent.Call)) (agent.Proposal, error) {
	defer m.release()
	return m.Client.Plan(ctx, b, m.record(on))
}

func (m *meter) Attack(ctx context.Context, b agent.AttackerBrief, on func(agent.Call)) ([]lab.Attack, error) {
	defer m.release()
	return m.Client.Attack(ctx, b, m.record(on))
}

func serve(ctx context.Context, log *run.Log) error {
	site, err := web.New(ctx, log, os.Getenv("CUTOVER_TOKEN"), os.Getenv("CUTOVER_BEHIND_PROXY") != "")
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: env("CUTOVER_ADDR", "127.0.0.1") + ":" + env("PORT", "8080"), Handler: site.Handler(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	fmt.Println("listening on", srv.Addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// supervise keeps one worker process alive. "Kill the worker" on the page is a real SIGKILL, with no warning to the worker.
func supervise(ctx context.Context, site web.Remote) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		child := exec.CommandContext(ctx, self, "work-child")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			return err
		}
		fmt.Println("worker started, process", child.Process.Pid)
		gone := make(chan error, 1)
		go func() { gone <- child.Wait() }()
		for running := true; running; {
			select {
			case err := <-gone:
				fmt.Println("worker stopped:", err)
				running = false
			case <-time.After(500 * time.Millisecond):
				if kill, err := site.KillRequested(ctx); err == nil && kill {
					fmt.Println("killing the worker")
					_ = child.Process.Kill()
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	return nil
}

// printing shows each event as it is stored.
type printing struct{ run.Store }

func (p printing) Append(ctx context.Context, id string, after int, events ...run.Event) error {
	if err := p.Store.Append(ctx, id, after, events...); err != nil {
		return err
	}
	for _, e := range events {
		if s := describe(e); s != "" {
			fmt.Println(s)
		}
	}
	return nil
}

func describe(e run.Event) string {
	switch e := e.(type) {
	case run.StepStarted:
		return "> " + e.Step
	case run.StepFailed:
		return "  could not measure: " + e.Reason
	case run.ModelCalled:
		return fmt.Sprintf("  %s: %s, %d in, %d out, $%.3f, %.0f s %s", e.Call.Agent, e.Call.Model, e.Call.InputTokens, e.Call.OutputTokens, e.Call.USD, e.Call.Seconds, e.Call.Error)
	case run.PlanProposed:
		s := "  plan: " + e.Proposal.Rationale
		for _, stage := range []string{"expand", "overlap", "contract"} {
			for i, o := range e.Proposal.Plan.Stage(stage) {
				s += fmt.Sprintf("\n    %s[%d] %s (lock timeout %d ms, %d tries)", stage, i, o, o.LockTimeoutMs, o.MaxTries)
			}
		}
		return s
	case run.PlanRefused:
		return "  plan refused: " + e.Reason
	case run.AttacksProposed:
		s := "  attacks:"
		for _, a := range e.Attacks {
			s += fmt.Sprintf("\n    %s: %s", a.Name, a.Why)
		}
		return s
	case run.AttacksRefused:
		return "  attacks refused: " + e.Reason
	case run.Rehearsed:
		return "  " + e.Report.Summary()
	case run.AttackVoid:
		return "  does not count: " + e.Reason
	case run.AttackFair:
		return "  fair; repeating it to be sure"
	case run.Finished:
		return fmt.Sprintf("= %s at plan %d %s", e.Outcome.Result, e.Outcome.Attempt, e.Outcome.Reason)
	}
	return ""
}

func try(ctx context.Context, log *run.Log, name string, s run.Strategy) error {
	w, err := newWorker(printing{log})
	if err != nil {
		return err
	}
	if _, ok := w.Cases[name]; !ok {
		return fmt.Errorf("unknown case %q", name)
	}
	id, err := log.Submit(ctx, run.Queued{Case: name, Strategy: s})
	if err != nil {
		return err
	}
	fmt.Println("run", id)
	st, err := w.Drive(ctx, id)
	fmt.Printf("%d model calls, $%.3f\n", st.Calls, st.USD)
	return err
}
