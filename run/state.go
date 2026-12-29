package run

import (
	"fmt"

	"cutover/agent"
	"cutover/lab"
	"cutover/plan"
)

type Strategy string

const (
	Cutover   Strategy = "cutover"   // plan, attack, repair
	OneCall   Strategy = "one_call"  // one plan, no list of dangers
	Checklist Strategy = "checklist" // one plan, with the fixed dangers spelled out
)

// policy is all that differs between strategies. Every strategy's plan sits the same exam.
type policy struct {
	plans   int
	dangers bool
}

var policies = map[Strategy]policy{
	Cutover:   {plans: 5},
	OneCall:   {plans: 1},
	Checklist: {plans: 1, dangers: true},
}

const (
	maxTries = 3
	quiet    = 2 // rounds the Attacker must fail before a plan is trusted
)

// State is only ever built by Fold. It has no phase field: position follows from which results exist.
type State struct {
	Case     string    `json:"case"`
	Strategy Strategy  `json:"strategy"`
	Attempts []Attempt `json:"attempts"` // 0 is the original migration
	Outcome  *Outcome  `json:"outcome,omitempty"`
	USD      float64   `json:"usd"`
	Calls    int       `json:"model_calls"`
	Tries    int       `json:"tries"` // starts since the last result
	Failure  string    `json:"failure,omitempty"`
}

func (s *State) last() *Attempt { return &s.Attempts[len(s.Attempts)-1] }

func (s *State) advance() error { s.Tries, s.Failure = 0, ""; return nil }

func Fold(entries []Entry) (State, error) {
	var s State
	for i, e := range entries {
		if e.Seq != i+1 {
			return s, fmt.Errorf("event %d is missing", i+1)
		}
		if _, first := e.Event.(Queued); first != (i == 0) {
			return s, fmt.Errorf("event %d: %w", e.Seq, errIllegal)
		}
		if err := e.Event.apply(&s); err != nil {
			return s, fmt.Errorf("event %d (%s): %w", e.Seq, Kind(e.Event), err)
		}
	}
	return s, nil
}

// Step is a closed set. Each carries what its performer needs beyond the case itself.
type Step interface{ label() string }

type (
	Rehearse struct {
		Plan     plan.Plan
		Original bool
		Attack   lab.Attack
	}
	CheckFair   struct{ Attack lab.Attack }
	AskPlanner  struct{ Brief agent.PlannerBrief }
	AskAttacker struct{ Brief agent.AttackerBrief }
	Finish      struct{ Outcome Outcome }
)

func (r Rehearse) label() string  { return "rehearse: " + r.Attack.Name }
func (c CheckFair) label() string { return "check fairness: " + c.Attack.Name }
func (AskPlanner) label() string  { return "ask planner" }
func (AskAttacker) label() string { return "ask attacker" }
func (Finish) label() string      { return "finish" }

// Next is the whole workflow. It is pure, so routing can be tested from a saved log.
func Next(s State, c lab.Case) Step {
	pol := policies[s.Strategy]
	n := len(s.Attempts) - 1
	cur := s.Attempts[n]
	if s.Tries >= maxTries {
		reason := s.Failure
		if reason == "" {
			reason = "the worker kept dying during the same step"
		}
		return Finish{Outcome{Infrastructure, n, reason}}
	}
	if cur.broken() != nil {
		if n >= pol.plans {
			return Finish{Outcome{NotSolved, n, fmt.Sprintf("no plan survived after %d tries", n)}}
		}
		return AskPlanner{agent.PlannerBrief{Failed: failures(s, c), Dangers: pol.dangers}}
	}
	if t := cur.open(); t != nil {
		if t.First != nil && !t.Fair {
			return CheckFair{t.Attack}
		}
		return Rehearse{cur.Plan, cur.Original, t.Attack}
	}
	if a, ok := unseen(s, c); ok {
		return Rehearse{cur.Plan, cur.Original, a}
	}
	if cur.Rounds < quiet && !cur.Original {
		return AskAttacker{agent.AttackerBrief{Plan: cur.Plan, Tried: tried(s)}}
	}
	return Finish{Outcome{Result: Passed, Attempt: n}}
}

// unseen is the next attack every plan must face: the fixed ones, then each that beat an earlier plan.
func unseen(s State, c lab.Case) (lab.Attack, bool) {
	exam := lab.Checklist(c)
	for _, a := range s.Attempts {
		for _, t := range a.Trials {
			if t.Agent && t.Won() {
				exam = append(exam, t.Attack)
			}
		}
	}
	faced := 0
	for _, t := range s.Attempts[len(s.Attempts)-1].Trials {
		if !t.Agent {
			faced++
		}
	}
	if faced < len(exam) {
		return exam[faced], true
	}
	return lab.Attack{}, false
}

func failures(s State, c lab.Case) (out []agent.Failure) {
	for _, a := range s.Attempts {
		f := agent.Failure{Plan: a.Plan, Refused: a.Refused}
		if a.Original {
			f.Plan = plan.Original(c.Change)
		}
		if t := a.broken(); a.Refused == "" && t != nil {
			f.Around, f.Report = agent.Around(t.Attack), t.First
		}
		out = append(out, f)
	}
	return out
}

func tried(s State) (out []agent.Tried) {
	for i, a := range s.Attempts {
		for _, t := range a.Trials {
			if !t.Agent {
				continue
			}
			o := "this plan survived"
			switch {
			case t.Void != "":
				o = "did not count: " + t.Void
			case t.Won():
				o = "broke it, and it was repaired since"
			case i < len(s.Attempts)-1:
				o = "an earlier plan survived"
			}
			out = append(out, agent.Tried{Attack: t.Attack, Outcome: o})
		}
	}
	return out
}
