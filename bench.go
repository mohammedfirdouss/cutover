package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"cutover/lab"
	"cutover/run"
)

const reservePerCase = 1.5 // a case starts only if all three strategies are likely to fit the budget

var strategies = []run.Strategy{run.OneCall, run.Checklist, run.Cutover}

// bench gives every strategy the same cases and the same attacks. Finished runs are skipped, so it can be resumed.
func bench(ctx context.Context, log *run.Log, dir, out string) error {
	cases, err := lab.CasesIn(dir)
	if err != nil {
		return err
	}
	have, err := log.Runs(ctx, 10000)
	if err != nil {
		return err
	}
	ids := map[string]string{}
	for _, r := range have {
		ids[r.Case+"/"+string(r.Strategy)] = r.ID
	}
	servers := make(chan string, 64)
	for _, u := range strings.Split(os.Getenv("CUTOVER_BENCH_DBS"), ",") {
		servers <- u
	}
	var mu sync.Mutex
	var jobs sync.WaitGroup
	states := map[string]run.State{}
	for _, c := range cases {
		for _, s := range strategies {
			key := c.Name + "/" + string(s)
			url := <-servers
			w, err := newWorker(log)
			if err != nil {
				return err
			}
			w.Cases = map[string]lab.Case{c.Name: c}
			w.Open = opener(url)
			if spent, err := w.Agents.(*meter).total(); err != nil || (s == strategies[0] && ids[key] == "" && spent+reservePerCase > w.Budget) {
				fmt.Printf("stopping before %s: $%.2f spent %v\n", c.Name, spent, err)
				jobs.Wait()
				return report(cases, states, out)
			}
			id := ids[key]
			if id == "" {
				if id, err = log.Submit(ctx, run.Queued{Case: c.Name, Strategy: s}); err != nil {
					return err
				}
			}
			jobs.Go(func() {
				defer func() { servers <- url }()
				st, err := w.Drive(ctx, id)
				if err != nil {
					fmt.Println(key, err)
					return
				}
				mu.Lock()
				states[key] = st
				mu.Unlock()
				fmt.Printf("%-22s %-10s %-22s plan %d  $%.2f  %s\n", c.Name, s, st.Outcome.Result, st.Outcome.Attempt, st.USD, beatenBy(st))
			})
		}
	}
	jobs.Wait()
	return report(cases, states, out)
}

// beatenBy names the attack that ended the last plan.
func beatenBy(s run.State) string {
	if s.Outcome.Result == run.Infrastructure {
		return s.Outcome.Reason
	}
	a := s.Attempts[len(s.Attempts)-1]
	if a.Refused != "" {
		return "refused by the SQL gate"
	}
	for _, t := range a.Trials {
		if t.Won() {
			who := "fixed attack"
			if t.Agent {
				who = "Attacker"
			}
			return fmt.Sprintf("%s: %s", who, t.Attack.Name)
		}
	}
	return ""
}

func report(cases []lab.Case, states map[string]run.State, out string) error {
	var b strings.Builder
	b.WriteString("| Migration | One call | One call with the list of dangers | Cutover |\n|---|---|---|---|\n")
	passed, ran := map[run.Strategy]int{}, map[run.Strategy]int{}
	usd := map[run.Strategy]float64{}
	for _, c := range cases {
		row := "| " + c.Title
		for _, s := range strategies {
			st, ok := states[c.Name+"/"+string(s)]
			cell := "not run"
			if ok {
				usd[s] += st.USD
				switch st.Outcome.Result {
				case run.Passed:
					ran[s]++
					passed[s]++
					cell = fmt.Sprintf("survived (plan %d)", st.Outcome.Attempt)
				case run.NotSolved:
					ran[s]++
					cell = "broken by " + beatenBy(st)
				default:
					cell = "not measured: " + st.Outcome.Reason
				}
			}
			row += " | " + strings.ReplaceAll(cell, "|", "/")
		}
		b.WriteString(row + " |\n")
	}
	b.WriteString("| **Survived**")
	for _, s := range strategies {
		fmt.Fprintf(&b, " | **%d of %d** ($%.2f)", passed[s], ran[s], usd[s])
	}
	b.WriteString(" |\n")
	fmt.Print(b.String())
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	full, err := json.MarshalIndent(states, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "runs.json"), full, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "results.md"), []byte(b.String()), 0o644)
}
