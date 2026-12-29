package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"cutover/plan"
)

const guide = `A plan has three stages of operations:
  expand    the old app version is serving
  overlap   the new version has started and both serve
  contract  the old version has stopped, only the new one serves

Operations (fill unused fields with "", 0 or []):
  sql           statements: ALTER TABLE (columns, defaults, constraints, types), renames of columns, constraints and indexes, CREATE INDEX, DROP INDEX, UPDATE. DO blocks, functions, triggers, SET and DROP TABLE are refused. Several statements run in one transaction; a single statement runs on its own, as CONCURRENTLY requires. drop_sync_on: optional table whose sync trigger is removed first, in the same transaction.
  sync_columns  table, column_a, column_b: install a trigger that keeps both columns equal on every INSERT and UPDATE from then on. Existing rows are not touched.
  backfill      table, set_sql, where_sql, batch_size: UPDATE table SET set_sql WHERE where_sql, in committed batches of batch_size ids.
All three take lock_timeout_ms (0 means none) and max_tries (up to 100, retried 300 ms after a lock timeout; for backfill, per batch).
The whole plan must finish within 150 seconds.`

const rules = `The plan passes only if, under live traffic:
  no query from either app version fails or takes over 1 second while that version serves;
  reads never stall, and writes never stall, for more than 500 ms;
  no acknowledged write is lost;
  the final schema is exactly the target schema, names included.`

const dangers = `

The plan must also survive:
  other transactions that read the tables and stay open for up to 20 seconds, with only 1 second between them;
  another transaction that keeps a row locked for 20 seconds;
  the migration process being killed at any moment: the runner then restarts the current stage from its first operation, so every operation must be safe to repeat after it fully or partly ran (sync_columns and drop_sync_on already are).`

func (p Problem) describe() string {
	return fmt.Sprintf("Current schema (%d rows in %s, more arriving all the time):\n%s\n\nRequested migration:\n%s\n\nTarget schema:\n%s\n\nThe old app version reads, inserts and updates %s.%s. The new version does the same with %s.%s.",
		p.Rows, p.Old.Table, p.Before, p.Change, p.Target, p.Old.Table, p.Old.Column, p.New.Table, p.New.Column)
}

func plannerPrompt(b PlannerBrief) string {
	var s strings.Builder
	fmt.Fprintf(&s, "You plan Postgres 16 migrations for a live application.\n\n%s\n\n%s", guide, rules)
	if b.Dangers {
		s.WriteString(dangers)
	}
	fmt.Fprintf(&s, "\n\n%s\n\nKeep the rationale under 80 words.", b.Problem.describe())
	for i, f := range b.Failed {
		j, _ := json.Marshal(f)
		fmt.Fprintf(&s, "\n\nEarlier plan %d failed (times in seconds from the start):\n%s", i+1, j)
	}
	if len(b.Failed) > 0 {
		s.WriteString("\n\nWork out the root cause of each failure from the evidence, then write a new plan that survives all of them. After a kill the current stage restarts from its first operation.")
	}
	return s.String()
}

func attackerPrompt(b AttackerBrief) string {
	p, _ := json.MarshalIndent(b.Plan, "", " ")
	var s strings.Builder
	fmt.Fprintf(&s, `You attack Postgres 16 migration plans. Find a realistic situation in which the plan below breaks a live application, so that it can be fixed before production.

%s

%s

%s

The plan:
%s

It already survives: readers holding the tables for 20 s with 1 s gaps, one row locked for 20 s, and the process being killed once in every operation slower than 300 ms.

Propose %d different attacks, most promising first. Each may combine:
  setup     INSERT statements for rows that exist before the migration
  sessions  other transactions, run in order in a loop for the whole migration, one open at a time with 1 s between them: statements (SELECT, INSERT, UPDATE, DELETE), then hold_ms (up to 20000) before commit or rollback
  kills     kill the migration process after_ms into operation number (from 0) of a stage, if it is still running; the stage restarts from its first operation
Statements may call only these functions: %s. Use hold_ms to wait.

An attack counts only if it is fair. The same setup and sessions must cause no failed app queries, no stalls and no changed data when no migration is running, nor when the finished schema is already in place, and the requested migration must still succeed on a quiet database containing the setup rows. App traffic updates random rows with id up to %d and gives up after 1 second, so do not hold locks on many of those rows and do not change their values.
Prefer attacks that hurt the application over ones that only make the plan give up. Reason about locks, triggers, constraints, retries and data the plan's author forgot. Keep each "why" under 60 words.`,
		guide, rules, b.Problem.describe(), p, perAttack, strings.Join(plan.Functions, ", "), b.Rows)
	for _, t := range b.Tried {
		j, _ := json.Marshal(t)
		if s.Len() > 60000 {
			break
		}
		fmt.Fprintf(&s, "\n\nAlready tried: %s", j)
	}
	return s.String()
}
