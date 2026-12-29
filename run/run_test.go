package run

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"cutover/agent"
	"cutover/lab"
	"cutover/plan"
)

// fakeLab: a plan survives an attack if its rationale-free SQL mentions the attack's number, e.g. "fix2".
type fakeLab struct{ noisy int }

func (f *fakeLab) Problem() agent.Problem { return agent.Problem{Change: "x"} }

func (f *fakeLab) Rehearse(_ context.Context, p plan.Plan, a lab.Attack, live func(lab.Bucket)) (lab.Report, error) {
	if f.noisy > 0 {
		f.noisy--
		return lab.Report{}, lab.ErrNoisy
	}
	live(lab.Bucket{OK: 1})
	if a.Name == "impossible" {
		return lab.Report{}, lab.ErrBadAttack
	}
	body, _ := json.Marshal(p)
	ok := strings.Contains(string(body), "safe")
	if strings.HasPrefix(a.Name, "win") {
		ok = strings.Contains(string(body), "fix"+a.Name[3:])
	}
	return lab.Report{Pass: ok, Findings: []string{a.Name}}, nil
}

func (f *fakeLab) Unfair(_ context.Context, a lab.Attack) (string, error) {
	if a.Name == "unfair" {
		return "hurts anyway", nil
	}
	return "", nil
}

// fakeAgents answers from its brief alone, so a repeated call gives the same answer.
type fakeAgents struct{ hopeless bool }

func (f fakeAgents) Plan(_ context.Context, b agent.PlannerBrief, on func(agent.Call)) (agent.Proposal, error) {
	on(agent.Call{Agent: "planner", USD: 0.1})
	if f.hopeless {
		return agent.Proposal{}, agent.ErrInvalid
	}
	s := "safe"
	for _, x := range b.Failed {
		if x.Report != nil && strings.HasPrefix(x.Report.Findings[0], "win") {
			s += " fix" + x.Report.Findings[0][3:]
		}
	}
	return agent.Proposal{Rationale: "secret reasoning", Plan: plan.Plan{Expand: []plan.Op{{Kind: plan.SQL, Statements: []string{s}}}}}, nil
}

func (f fakeAgents) Attack(_ context.Context, b agent.AttackerBrief, on func(agent.Call)) ([]lab.Attack, error) {
	on(agent.Call{Agent: "attacker", USD: 0.1})
	won := 0
	for _, t := range b.Tried {
		if strings.HasPrefix(t.Attack.Name, "win") {
			won++
		}
	}
	names := []string{"unfair", "impossible"}
	if won < 2 {
		names = append(names, "win"+string(rune('1'+won)))
	}
	var out []lab.Attack
	for _, n := range names {
		out = append(out, lab.Attack{Name: n, Why: "attacker reasoning"})
	}
	return out, nil
}

func testWorker(t *testing.T, store Store, l Lab, a Agents) *Worker {
	t.Helper()
	failPause = 0
	cases, err := lab.Cases()
	if err != nil {
		t.Fatal(err)
	}
	return &Worker{Store: store, Cases: cases, Agents: a,
		Open:   func(context.Context, lab.Case) (Lab, func(), error) { return l, func() {}, nil },
		Afford: func(context.Context) (bool, error) { return true, nil }}
}

func openLog(t *testing.T) *Log {
	t.Helper()
	l, err := Open(filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func submit(t *testing.T, l *Log, s Strategy) string {
	t.Helper()
	id, err := l.Submit(context.Background(), Queued{Case: "type-change", Strategy: s})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAttackAndRepairUntilTheAttackerGivesUp(t *testing.T) {
	log := openLog(t)
	s, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), submit(t, log, Cutover))
	if err != nil {
		t.Fatal(err)
	}
	if s.Outcome.Result != Passed || s.Outcome.Attempt != 3 {
		t.Fatalf("outcome %+v", s.Outcome)
	}
	final := s.Attempts[3]
	if final.Rounds != quiet {
		t.Errorf("final plan faced %d rounds, want %d", final.Rounds, quiet)
	}
	var fixed []string
	for _, tr := range final.Trials {
		if !tr.Agent {
			fixed = append(fixed, tr.Attack.Name)
		}
	}
	if got := strings.Join(fixed[len(fixed)-2:], ","); got != "win1,win2" {
		t.Errorf("earlier wins were not replayed on the final plan: %v", fixed)
	}
	if math.Abs(s.USD-0.7) > 1e-9 {
		t.Errorf("recorded cost %v", s.USD)
	}
}

func TestOnePlanStrategiesStopAfterOnePlan(t *testing.T) {
	for _, st := range []Strategy{OneCall, Checklist} {
		log := openLog(t)
		s, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), submit(t, log, st))
		if err != nil || s.Outcome.Result != NotSolved || s.Outcome.Attempt != 1 {
			t.Errorf("%s: %+v %v", st, s.Outcome, err)
		}
	}
}

func TestRefusedPlansEndAsNotSolved(t *testing.T) {
	log := openLog(t)
	s, err := testWorker(t, log, &fakeLab{}, fakeAgents{hopeless: true}).Drive(context.Background(), submit(t, log, Cutover))
	if err != nil || s.Outcome.Result != NotSolved || s.Outcome.Attempt != 5 {
		t.Fatalf("%+v %v", s.Outcome, err)
	}
}

func TestNoiseIsNeverBlamedOnThePlan(t *testing.T) {
	log := openLog(t)
	s, err := testWorker(t, log, &fakeLab{noisy: 2}, fakeAgents{}).Drive(context.Background(), submit(t, log, Cutover))
	if err != nil || s.Outcome.Result != Passed {
		t.Fatalf("two noisy measurements: %+v %v", s.Outcome, err)
	}
	s, err = testWorker(t, log, &fakeLab{noisy: 99}, fakeAgents{}).Drive(context.Background(), submit(t, log, Cutover))
	if err != nil || s.Outcome.Result != Infrastructure || !strings.Contains(s.Outcome.Reason, "busy") {
		t.Fatalf("always noisy: %+v %v", s.Outcome, err)
	}
}

var errKilled = errors.New("killed")

// dyingStore dies at its nth write: before it lands, or just after.
type dyingStore struct {
	*Log
	left  int
	after bool
}

func (d *dyingStore) Append(ctx context.Context, id string, at int, ev ...Event) error {
	d.left--
	if d.left != 0 {
		if d.left < 0 {
			return errKilled
		}
		return d.Log.Append(ctx, id, at, ev...)
	}
	if d.after {
		if err := d.Log.Append(ctx, id, at, ev...); err != nil {
			return err
		}
	}
	return errKilled
}

// Killing the worker at any write, then starting a new one, must end with the same plans, attacks and verdict.
func TestKillAnywhereAndResume(t *testing.T) {
	log := openLog(t)
	want, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), submit(t, log, Cutover))
	if err != nil {
		t.Fatal(err)
	}
	points := 0
	for _, after := range []bool{false, true} {
		for n := 1; ; n++ {
			log := openLog(t)
			id := submit(t, log, Cutover)
			_, err := testWorker(t, &dyingStore{log, n, after}, &fakeLab{}, fakeAgents{}).Drive(context.Background(), id)
			if err == nil {
				break
			}
			if !errors.Is(err, errKilled) {
				t.Fatalf("write %d: %v", n, err)
			}
			points++
			got, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), id)
			if err != nil {
				t.Fatalf("resume after write %d: %v", n, err)
			}
			if !reflect.DeepEqual(got.Attempts, want.Attempts) || *got.Outcome != *want.Outcome {
				t.Fatalf("killed at write %d (after=%v): the run ended differently", n, after)
			}
		}
	}
	if points < 80 {
		t.Errorf("only %d kill points", points)
	}
	t.Log("kill points:", points)
}

func TestAStepThatAlwaysKillsTheWorkerEnds(t *testing.T) {
	log := openLog(t)
	id := submit(t, log, Cutover)
	for range 10 {
		_, err := testWorker(t, &dyingStore{log, 2, false}, &fakeLab{}, fakeAgents{}).Drive(context.Background(), id)
		if err == nil {
			break
		}
	}
	s, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), id)
	if err != nil || s.Outcome.Result != Infrastructure {
		t.Fatalf("%+v %v", s.Outcome, err)
	}
}

func TestTwoWorkersCannotBothWrite(t *testing.T) {
	log := openLog(t)
	id := submit(t, log, Cutover)
	ctx := context.Background()
	if err := log.Append(ctx, id, 1, StepStarted{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := log.Append(ctx, id, 1, StepStarted{"b"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v", err)
	}
}

// Neither agent may be handed the other's reasoning.
func TestAgentsNeverSeeEachOthersReasoning(t *testing.T) {
	log := openLog(t)
	id := submit(t, log, Cutover)
	if _, err := testWorker(t, log, &fakeLab{}, fakeAgents{}).Drive(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	entries, err := log.Read(context.Background(), id, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := lab.Case{Tables: []string{"orders"}}
	asked := map[string]int{}
	for n := 1; n < len(entries); n++ {
		s, err := Fold(entries[:n])
		if err != nil {
			t.Fatal(err)
		}
		switch st := Next(s, c).(type) {
		case AskPlanner:
			asked["planner"]++
			if j, _ := json.Marshal(st.Brief); strings.Contains(string(j), "attacker reasoning") {
				t.Fatal("the Planner was given the Attacker's reasoning")
			}
		case AskAttacker:
			asked["attacker"]++
			if j, _ := json.Marshal(st.Brief); strings.Contains(string(j), "secret reasoning") {
				t.Fatal("the Attacker was given the Planner's reasoning")
			}
		}
	}
	if asked["planner"] == 0 || asked["attacker"] == 0 {
		t.Fatalf("asked %v", asked)
	}
}

type noAttacks struct{ fakeAgents }

func (noAttacks) Attack(context.Context, agent.AttackerBrief, func(agent.Call)) ([]lab.Attack, error) {
	return nil, agent.ErrInvalid
}

func TestAPlanCannotPassWithoutFacingAnAttack(t *testing.T) {
	log := openLog(t)
	id := submit(t, log, Cutover)
	st, err := testWorker(t, log, &fakeLab{}, noAttacks{}).Drive(context.Background(), id)
	if err != nil || st.Outcome.Result != Infrastructure {
		t.Errorf("got %+v %v", st.Outcome, err)
	}
}
