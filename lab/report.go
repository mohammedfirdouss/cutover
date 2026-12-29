package lab

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

const stallAtMost = 500 * time.Millisecond // reads and writes are judged separately

type StepLog struct {
	Stage     string  `json:"stage"`
	Operation int     `json:"operation"`
	What      string  `json:"what"`
	StartS    float64 `json:"start_s"`
	EndS      float64 `json:"end_s"`
	Retries   int     `json:"lock_timeouts_retried,omitempty"`
	Killed    bool    `json:"killed,omitempty"`
	Error     string  `json:"error,omitempty"`
}

type Stall struct {
	Kind  string  `json:"kind"`
	FromS float64 `json:"from_s"`
	Ms    int     `json:"ms"`
}

// Report is what one rehearsal measured. Every number comes from the database or the app, never from a model.
type Report struct {
	Pass        bool           `json:"pass"`
	Harmed      bool           `json:"harmed"` // the app or its data suffered; false with Pass false means the plan gave up safely
	Findings    []string       `json:"findings"`
	Steps       []StepLog      `json:"steps"`
	Stalls      []Stall        `json:"stalls_over_limit"`
	QueryErrors map[string]int `json:"app_query_errors"`
	Locks       []string       `json:"lock_waits"`
	OK          int            `json:"app_queries_ok"`
	Failed      int            `json:"app_queries_failed"`
	WorstRead   int            `json:"worst_read_stall_ms"`
	WorstWrite  int            `json:"worst_write_stall_ms"`
	Seconds     float64        `json:"seconds"`
}

func (r *Report) harm(format string, args ...any) {
	r.Harmed = true
	r.Findings = append(r.Findings, fmt.Sprintf(format, args...))
}

func (r Report) Summary() string {
	if r.Pass {
		return fmt.Sprintf("passed: %d queries, none failed, worst stall %d ms", r.OK, max(r.WorstRead, r.WorstWrite))
	}
	return strings.Join(r.Findings, "; ")
}

// judgeTraffic counts failed queries and finds the longest gaps between successful ones.
func judgeTraffic(r *Report, samples []sample, from, to time.Time) {
	sort.Slice(samples, func(i, j int) bool { return samples[i].at.Before(samples[j].at) })
	r.QueryErrors = map[string]int{}
	name := map[bool]string{false: "reads", true: "writes"}
	worst := map[bool]int{}
	last := map[bool]time.Time{false: from, true: from}
	gap := func(write bool, at time.Time) {
		d := at.Sub(last[write])
		worst[write] = max(worst[write], int(d.Milliseconds()))
		if d > stallAtMost {
			r.Stalls = append(r.Stalls, Stall{name[write], last[write].Sub(from).Seconds(), int(d.Milliseconds())})
		}
		last[write] = at
	}
	for _, s := range samples {
		if s.at.Before(from) || s.at.After(to) {
			continue
		}
		if s.err != nil {
			r.Failed++
			r.QueryErrors[errorText(s.err)]++
			continue
		}
		r.OK++
		gap(s.write, s.at)
	}
	gap(false, to)
	gap(true, to)
	r.WorstRead, r.WorstWrite = worst[false], worst[true]
	if r.Failed > 0 {
		r.harm("%d app queries failed", r.Failed)
	}
	if len(r.Stalls) > 0 {
		r.harm("traffic stalled: reads up to %d ms, writes up to %d ms", r.WorstRead, r.WorstWrite)
	}
}

func diffLines(want, got string) string {
	missing := func(from, in string) (out []string) {
		have := map[string]bool{}
		for _, s := range strings.Split(in, "\n") {
			have[s] = true
		}
		for _, s := range strings.Split(from, "\n") {
			if !have[s] {
				out = append(out, s)
			}
		}
		return out
	}
	var out []string
	for _, s := range missing(want, got) {
		out = append(out, "  missing: "+s)
	}
	for _, s := range missing(got, want) {
		out = append(out, "  extra:   "+s)
	}
	return strings.Join(out, "\n")
}
