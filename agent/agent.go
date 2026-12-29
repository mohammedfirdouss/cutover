// Package agent makes the model calls. Each agent can know only what its brief has a field for.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"cutover/lab"
	"cutover/plan"
)

const (
	Model     = "claude-opus-5-6"
	maxTokens = 16000
	perAttack = 3 // attacks per round

	usdPerInput  = 4e-6
	usdPerOutput = 20e-6

	// WorstCall is the most one agent step can cost: two requests with full output and a long prompt.
	WorstCall = 2 * (maxTokens*usdPerOutput + 30000*usdPerInput)
)

// Problem describes the migration to both agents.
type Problem struct {
	Before, Target, Change string
	Rows                   int
	Old, New               lab.App
}

// Failure is a plan that did not survive, and what was measured. It has no field for the Attacker's explanation.
type Failure struct {
	Plan    plan.Plan     `json:"plan"`
	Refused string        `json:"refused,omitempty"` // the SQL gate's reason; then nothing was run
	Around  *Surroundings `json:"what_else_was_running,omitempty"`
	Report  *lab.Report   `json:"measured,omitempty"`
}

// Surroundings is an attack without its name or reasoning.
type Surroundings struct {
	Setup    []string      `json:"rows_added_before"`
	Sessions []lab.Session `json:"sessions_in_a_loop_1s_apart"`
	Kills    []lab.Kill    `json:"process_kills"`
	KillSlow bool          `json:"every_operation_slower_than_300ms_was_killed_once"`
}

func Around(a lab.Attack) *Surroundings {
	return &Surroundings{a.Setup, a.Sessions, a.Kills, a.KillSlow}
}

type PlannerBrief struct {
	Problem
	Failed []Failure
	// Dangers lists the fixed attacks in words. Only the benchmark's checklist strategy sets it.
	Dangers bool
}

// AttackerBrief has no field for the Planner's rationale.
type AttackerBrief struct {
	Problem
	Plan  plan.Plan
	Tried []Tried
}

type Tried struct {
	Attack  lab.Attack `json:"attack"`
	Outcome string     `json:"outcome"`
}

type Proposal struct {
	Rationale string    `json:"rationale"`
	Plan      plan.Plan `json:"plan"`
}

// Call is one API request, reported as it happens so that spend is recorded even if the step later fails.
type Call struct {
	Agent        string  `json:"agent"`
	Model        string  `json:"model"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	USD          float64 `json:"usd"`
	Seconds      float64 `json:"seconds"`
	Error        string  `json:"error,omitempty"`
}

// ErrInvalid means the model answered, but not usably, even after one chance to fix it.
var ErrInvalid = errors.New("the model's answer was not usable")

type Client struct{ api anthropic.Client }

// New reads the API key from the environment. The SDK retries rate limits, overload and timeouts with backoff.
func New() *Client {
	return &Client{anthropic.NewClient(option.WithMaxRetries(4), option.WithRequestTimeout(4*time.Minute))}
}

// Plan returns a plan that passed the SQL gate, or ErrInvalid wrapping the gate's reasons.
func (c *Client) Plan(ctx context.Context, b PlannerBrief, on func(Call)) (Proposal, error) {
	return ask(ctx, c, "planner", plannerPrompt(b), on, func(p Proposal) (Proposal, error) {
		clean, err := p.Plan.Check()
		return Proposal{Rationale: p.Rationale, Plan: clean}, err
	})
}

// Attack returns up to three attacks that passed the SQL gate.
func (c *Client) Attack(ctx context.Context, b AttackerBrief, on func(Call)) ([]lab.Attack, error) {
	type answer struct {
		Attacks []lab.Attack `json:"attacks"`
	}
	got, err := ask(ctx, c, "attacker", attackerPrompt(b), on, func(a answer) (answer, error) {
		if len(a.Attacks) == 0 {
			return a, errors.New("no attacks proposed")
		}
		a.Attacks = a.Attacks[:min(len(a.Attacks), perAttack)]
		var problems []error
		for i := range a.Attacks {
			clean, err := a.Attacks[i].Check()
			if err != nil {
				problems = append(problems, fmt.Errorf("attack %d (%s): %w", i+1, a.Attacks[i].Name, err))
			}
			clean.KillSlow = false
			a.Attacks[i] = clean
		}
		return a, errors.Join(problems...)
	})
	return got.Attacks, err
}

// ask gets a schema-shaped answer and checks it. A failed check goes back to the model once.
func ask[T any](ctx context.Context, c *Client, agent, prompt string, on func(Call), check func(T) (T, error)) (T, error) {
	var zero T
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt))}
	var problem error
	for range 2 {
		began := time.Now()
		var shape T
		resp, err := c.api.Beta.Messages.New(ctx, anthropic.BetaMessageNewParams{
			Model:     Model,
			MaxTokens: maxTokens,
			Messages:  messages,
			OutputConfig: anthropic.BetaOutputConfigParam{
				Effort: "medium",
				Format: anthropic.BetaJSONOutputFormatParam{Schema: &shape},
			},
			Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
			Betas:     []anthropic.AnthropicBeta{"server-side-fallback-2026-07-01"},
		})
		call := Call{Agent: agent, Model: Model, Seconds: time.Since(began).Seconds()}
		if err != nil {
			call.Error = err.Error()
			on(call)
			return zero, err
		}
		call.Model = string(resp.Model)
		call.InputTokens, call.OutputTokens = resp.Usage.InputTokens, resp.Usage.OutputTokens
		call.USD = float64(call.InputTokens)*usdPerInput + float64(call.OutputTokens)*usdPerOutput
		var out T
		text := textOf(resp)
		if resp.StopReason != anthropic.BetaStopReasonEndTurn {
			problem = fmt.Errorf("stopped with %s", resp.StopReason)
		} else if problem = json.Unmarshal([]byte(text), &out); problem == nil {
			out, problem = check(out)
		}
		if problem != nil {
			call.Error = problem.Error()
		}
		on(call)
		if problem == nil {
			return out, nil
		}
		if text != "" && resp.StopReason == anthropic.BetaStopReasonEndTurn {
			messages = append(messages, resp.ToParam(), anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(
				"This was refused before running:\n"+problem.Error()+"\n\nAnswer again in full with these problems fixed.")))
		}
	}
	return zero, fmt.Errorf("%w: %w", ErrInvalid, problem)
}

func textOf(m *anthropic.BetaMessage) string {
	var s strings.Builder
	for _, b := range m.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			s.WriteString(t.Text)
		}
	}
	return s.String()
}
