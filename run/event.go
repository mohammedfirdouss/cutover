// Package run owns the append-only event log, the state folded from it, the
// function that picks the next step, and the worker that performs steps.
package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"cutover/agent"
	"cutover/lab"
	"cutover/plan"
)

// Entry is one stored event. Seq counts from 1 with no gaps, and is also the page's stream position.
type Entry struct {
	Run   string    `json:"run"`
	Seq   int       `json:"seq"`
	At    time.Time `json:"at"`
	Event Event     `json:"-"`
}

// Event is a closed set. Each carries its own rule for changing the state, and refuses to apply where it makes no sense.
type Event interface{ apply(*State) error }

type (
	Queued struct {
		Case     string   `json:"case"`
		Strategy Strategy `json:"strategy"`
	}
	// StepStarted is written before the work, so a step that keeps killing the process is still counted.
	StepStarted struct {
		Step string `json:"step"`
	}
	StepFailed struct {
		Reason string `json:"reason"`
	}
	ModelCalled struct {
		Call agent.Call `json:"call"`
	}
	PlanProposed struct {
		Proposal agent.Proposal `json:"proposal"`
	}
	PlanRefused struct {
		Reason string `json:"reason"`
	}
	AttacksProposed struct {
		Attacks []lab.Attack `json:"attacks"`
	}
	AttacksRefused struct {
		Reason string `json:"reason"`
	}
	Measured struct { // for the page only
		Bucket lab.Bucket `json:"bucket"`
	}
	Rehearsed struct {
		Attack lab.Attack `json:"attack"`
		Report lab.Report `json:"report"`
	}
	AttackVoid struct { // the attack proved nothing about the plan
		Reason string `json:"reason"`
	}
	AttackFair struct{}
	Finished   struct {
		Outcome Outcome `json:"outcome"`
	}
)

type Result string

const (
	Passed         Result = "passed"
	NotSolved      Result = "not_solved"
	Infrastructure Result = "infrastructure_failure"
)

type Outcome struct {
	Result  Result `json:"result"`
	Attempt int    `json:"attempt"` // 0 is the original migration
	Reason  string `json:"reason,omitempty"`
}

var catalog = []Event{Queued{}, StepStarted{}, StepFailed{}, ModelCalled{}, PlanProposed{}, PlanRefused{}, AttacksProposed{},
	AttacksRefused{}, Measured{}, Rehearsed{}, AttackVoid{}, AttackFair{}, Finished{}}

var kinds = func() map[string]reflect.Type {
	m := map[string]reflect.Type{}
	for _, e := range catalog {
		m[Kind(e)] = reflect.TypeOf(e)
	}
	return m
}()

func Kind(e Event) string { return reflect.TypeOf(e).Name() }

type wire struct {
	Run  string          `json:"run"`
	Seq  int             `json:"seq"`
	At   time.Time       `json:"at"`
	Kind string          `json:"kind"`
	Body json.RawMessage `json:"body"`
}

func (e Entry) MarshalJSON() ([]byte, error) {
	body, err := json.Marshal(e.Event)
	if err != nil {
		return nil, err
	}
	return json.Marshal(wire{e.Run, e.Seq, e.At, Kind(e.Event), body})
}

func (e *Entry) UnmarshalJSON(data []byte) error {
	var w wire
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	ev, err := decode(w.Kind, w.Body)
	*e = Entry{w.Run, w.Seq, w.At, ev}
	return err
}

func decode(kind string, body []byte) (Event, error) {
	t, ok := kinds[kind]
	if !ok {
		return nil, fmt.Errorf("unknown event %q", kind)
	}
	v := reflect.New(t)
	if err := json.Unmarshal(body, v.Interface()); err != nil {
		return nil, err
	}
	return v.Elem().Interface().(Event), nil
}

var errIllegal = errors.New("event does not fit the state")

func (e Queued) apply(s *State) error {
	if s.Case != "" {
		return errIllegal
	}
	if _, ok := policies[e.Strategy]; !ok {
		return fmt.Errorf("unknown strategy %q", e.Strategy)
	}
	s.Case, s.Strategy = e.Case, e.Strategy
	s.Attempts = []Attempt{{Original: true}}
	return nil
}

func (e StepStarted) apply(s *State) error { s.Tries++; return nil }
func (e StepFailed) apply(s *State) error  { s.Failure = e.Reason; return nil }
func (e ModelCalled) apply(s *State) error { s.USD += e.Call.USD; s.Calls++; return nil }
func (e Measured) apply(*State) error      { return nil }

func (e PlanProposed) apply(s *State) error {
	if s.Attempts[len(s.Attempts)-1].broken() == nil {
		return errIllegal
	}
	s.Attempts = append(s.Attempts, Attempt{Plan: e.Proposal.Plan, Rationale: e.Proposal.Rationale})
	return s.advance()
}

func (e PlanRefused) apply(s *State) error {
	if s.Attempts[len(s.Attempts)-1].broken() == nil {
		return errIllegal
	}
	s.Attempts = append(s.Attempts, Attempt{Refused: e.Reason})
	return s.advance()
}

func (e AttacksProposed) apply(s *State) error {
	a := s.last()
	if a.open() != nil || a.broken() != nil {
		return errIllegal
	}
	a.Rounds++
	for _, atk := range e.Attacks {
		a.Trials = append(a.Trials, Trial{Attack: atk, Agent: true})
	}
	return s.advance()
}

func (e AttacksRefused) apply(s *State) error { s.last().Rounds++; return s.advance() }

func (e Rehearsed) apply(s *State) error {
	a := s.last()
	t := a.open()
	switch {
	case t == nil: // the next fixed attack
		a.Trials = append(a.Trials, Trial{Attack: e.Attack, First: &e.Report})
	case t.First == nil:
		t.First = &e.Report
	case t.Fair && t.Second == nil:
		t.Second = &e.Report
	default:
		return errIllegal
	}
	return s.advance()
}

func (e AttackVoid) apply(s *State) error {
	t := s.last().open()
	if t == nil {
		return errIllegal
	}
	t.Void = e.Reason
	return s.advance()
}

func (e AttackFair) apply(s *State) error {
	t := s.last().open()
	if t == nil || t.First == nil || t.Fair {
		return errIllegal
	}
	t.Fair = true
	return s.advance()
}

func (e Finished) apply(s *State) error { s.Outcome = &e.Outcome; return nil }

// Trial is one attack against one plan.
type Trial struct {
	Attack lab.Attack  `json:"attack"`
	Agent  bool        `json:"from_attacker"`
	First  *lab.Report `json:"first,omitempty"`
	Fair   bool        `json:"fair,omitempty"`
	Second *lab.Report `json:"second,omitempty"` // an Attacker's win must repeat
	Void   string      `json:"void,omitempty"`
}

// Won reports whether the attack beat the plan.
func (t *Trial) Won() bool {
	if t.Void != "" || t.First == nil || t.First.Pass {
		return false
	}
	return !t.Agent || t.Second != nil && !t.Second.Pass
}

func (t *Trial) settled() bool {
	return t.Void != "" || t.First != nil && (t.First.Pass || !t.Agent) || t.Second != nil
}

type Attempt struct {
	Original  bool      `json:"original,omitempty"`
	Plan      plan.Plan `json:"plan"`
	Rationale string    `json:"rationale,omitempty"`
	Refused   string    `json:"refused,omitempty"`
	Trials    []Trial   `json:"trials"`
	Rounds    int       `json:"attacker_rounds"`
}

// open is the first trial still waiting for something.
func (a *Attempt) open() *Trial {
	for i := range a.Trials {
		if !a.Trials[i].settled() {
			return &a.Trials[i]
		}
	}
	return nil
}

// broken is the attack that beat this attempt; a refused plan counts as broken too.
func (a *Attempt) broken() *Trial {
	if a.Refused != "" {
		return &Trial{}
	}
	for i := range a.Trials {
		if a.Trials[i].Won() {
			return &a.Trials[i]
		}
	}
	return nil
}
