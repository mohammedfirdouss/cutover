package run

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"cutover/agent"
	"cutover/lab"
	"cutover/plan"
)

// Lab and Agents are what the worker drives; tests replace both.
type Lab interface {
	Rehearse(ctx context.Context, p plan.Plan, a lab.Attack, live func(lab.Bucket)) (lab.Report, error)
	Unfair(ctx context.Context, a lab.Attack) (string, error)
	Problem() agent.Problem
}

type Agents interface {
	Plan(ctx context.Context, b agent.PlannerBrief, on func(agent.Call)) (agent.Proposal, error)
	Attack(ctx context.Context, b agent.AttackerBrief, on func(agent.Call)) ([]lab.Attack, error)
}

type Worker struct {
	Store  Store
	Cases  map[string]lab.Case
	Open   func(ctx context.Context, c lab.Case) (l Lab, done func(), err error)
	Agents Agents
	// Afford reports whether another model step fits the budget.
	Afford func(ctx context.Context) (bool, error)
	Budget float64 // dollars, for reporting
}

const stepLimit = 12 * time.Minute

// Work drives unfinished runs, oldest first, until ctx ends. After a crash the interrupted one is first.
func (w *Worker) Work(ctx context.Context) error {
	for {
		id, err := w.Store.Waiting(ctx)
		if err == nil && id != "" {
			_, err = w.Drive(ctx, id)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Println("worker:", err)
		}
		if err != nil || id == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
}

// Drive takes a run to its end from wherever its log stops. New, interrupted and finished runs are the same call.
func (w *Worker) Drive(ctx context.Context, id string) (State, error) {
	var l Lab
	done := func() {}
	defer func() { done() }()
	for {
		entries, err := w.Store.Read(ctx, id, 0)
		if err != nil {
			return State{}, err
		}
		s, err := Fold(entries)
		if err != nil || s.Outcome != nil {
			return s, err
		}
		out := &writer{store: w.Store, run: id, seq: len(entries)}
		c, ok := w.Cases[s.Case]
		if !ok {
			return s, out.add(ctx, Finished{Outcome{Infrastructure, 0, "unknown case " + s.Case}})
		}
		step := Next(s, c)
		if f, ok := step.(Finish); ok {
			if err := out.add(ctx, Finished{f.Outcome}); err != nil {
				return s, err
			}
			continue
		}
		if err := out.add(ctx, StepStarted{step.label()}); err != nil {
			return s, err
		}
		result, err := func() (Event, error) {
			ctx, cancel := context.WithTimeout(ctx, stepLimit)
			defer cancel()
			if l == nil {
				if l, done, err = w.Open(ctx, c); err != nil {
					l, done = nil, func() {}
					return nil, err
				}
			}
			return w.perform(ctx, step, l, c, func(e Event) { out.later(e) })
		}()
		if ctx.Err() != nil {
			return s, ctx.Err()
		}
		if err != nil {
			result = StepFailed{err.Error()}
		}
		if err := out.add(ctx, result); err != nil {
			return s, err
		}
		if _, failed := result.(StepFailed); failed {
			done()
			l, done = nil, func() {}
			time.Sleep(failPause)
		}
	}
}

var failPause = 2 * time.Second

// perform returns the step's one result event. An error means infrastructure and never counts against a plan.
func (w *Worker) perform(ctx context.Context, step Step, l Lab, c lab.Case, emit func(Event)) (Event, error) {
	called := func(c agent.Call) { emit(ModelCalled{c}) }
	switch st := step.(type) {
	case Rehearse:
		p := st.Plan
		if st.Original {
			p = plan.Original(c.Change)
		}
		r, err := l.Rehearse(ctx, p, st.Attack, func(b lab.Bucket) { emit(Measured{b}) })
		if errors.Is(err, lab.ErrBadAttack) {
			return AttackVoid{err.Error()}, nil
		}
		return Rehearsed{st.Attack, r}, err
	case CheckFair:
		why, err := l.Unfair(ctx, st.Attack)
		if why != "" {
			return AttackVoid{why}, err
		}
		return AttackFair{}, err
	case AskPlanner, AskAttacker:
		if ok, err := w.Afford(ctx); err != nil || !ok {
			return nil, errors.Join(errors.New("the model budget is used up"), err)
		}
	}
	switch st := step.(type) {
	case AskPlanner:
		st.Brief.Problem = l.Problem()
		p, err := w.Agents.Plan(ctx, st.Brief, called)
		if errors.Is(err, agent.ErrInvalid) {
			return PlanRefused{err.Error()}, nil
		}
		return PlanProposed{p}, err
	case AskAttacker:
		st.Brief.Problem = l.Problem()
		a, err := w.Agents.Attack(ctx, st.Brief, called)
		if errors.Is(err, agent.ErrInvalid) {
			return AttacksRefused{err.Error()}, nil
		}
		return AttacksProposed{a}, err
	}
	return nil, fmt.Errorf("no performer for %T", step)
}

// writer appends to one run in order. Live measurements are batched and go out with the next flush.
type writer struct {
	store Store
	run   string

	mu    sync.Mutex
	seq   int
	queue []Event
	sent  time.Time
	err   error
}

func (w *writer) later(e Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = append(w.queue, e)
	if _, page := e.(Measured); page && time.Since(w.sent) < 500*time.Millisecond {
		return
	}
	w.flush(context.Background())
}

func (w *writer) add(ctx context.Context, e Event) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.queue = append(w.queue, e)
	w.flush(ctx)
	return w.err
}

func (w *writer) flush(ctx context.Context) {
	if w.err != nil {
		return
	}
	if w.err = w.store.Append(ctx, w.run, w.seq, w.queue...); w.err == nil {
		w.seq += len(w.queue)
		w.queue, w.sent = nil, time.Now()
	}
}
