# Architecture

```
 browser ──────▶ website ◀────── runner ──────▶ Claude (Planner, Attacker)
         events  (event log)  outgoing    │
                              HTTP only   └───▶ Postgres (rehearsals)
```

The website holds the event log and streams it to the page. The runner does the work. It only makes outgoing requests, so it can sit on a laptop or inside a private network, next to the database, with the API key.

| Package | Job |
|---|---|
| `plan` | What a plan is, and the gate that decides which SQL may run |
| `lab` | Rehearses a plan on real Postgres under live traffic and measures it |
| `agent` | The two agents' briefs, prompts and structured outputs |
| `run` | The event log, the state folded from it, and the choice of next step |
| `web` | The page, the live stream and the runner's API |

## A run

1. Rehearse the original migration. If it survives everything, no plan is needed.
2. The Planner reads what failed and writes a plan in three stages: expand, overlap, contract.
3. Rehearse the plan against four fixed attacks: busy reports, a crash and restart, a long transaction, and a locked row.
4. The Attacker reads the plan and proposes three attacks. Each is rehearsed.
5. If an attack wins, code checks that it was fair and repeats it. The Planner then gets the evidence and writes the next plan, which must also survive every attack that beat an earlier one.
6. The run passes after the Attacker fails for two rounds, and gives up after five plans.

The agents never see each other's reasoning. The Planner sees only measured evidence, and the Attacker sees only the plan and what has been tried.

## How a rehearsal is judged

The database is copied from a seeded template. An app then runs a steady mix of reads and writes with a one-second timeout while the plan and the attack play out. A plan passes only if:

- no app query failed,
- neither reads nor writes stalled for more than 500 ms,
- every write the app was told had succeeded is still there,
- the final schema is exactly the one the change asked for.

An attack counts only if it does no harm without the migration, does no harm on the finished schema, and leaves the change possible on a quiet database. It must also win twice.

## When things go wrong

| Problem | What happens |
|---|---|
| A model writes dangerous SQL | Postgres's own parser reads it, and only listed statements, functions and schemas may run. The app and attack sessions use a separate database role |
| A model's answer breaks the rules | It gets one chance to correct it, with the exact reason |
| Rate limits, timeouts, refusals | The SDK retries with backoff, and refused requests go to a fallback model |
| The runner dies | State is only ever rebuilt from the append-only log. A new runner repeats the step in progress on a fresh database. "Kill the worker" on the page does this for real |
| Two runners pick up one run | Each write names the event it follows, so the second is refused |
| The machine is too noisy to trust | The rehearsal reports that it could not measure. That is never counted against a plan |
| A step fails three times | The run ends as "could not be measured", not as a failed plan |
| Costs run away | Each agent step reserves its worst-case cost from a shared budget before it starts |
| The page is abused | Three runs an hour per visitor, a queue of three, and no free-text input reaches a model |

## Limits

- Rehearsals use generated data and one Postgres 16 server with 1 CPU. Timings on your hardware will differ, so rehearse on a copy of your own.
- There are no replicas, partitions or connection poolers in the rehearsal.
- Surviving every attack is evidence, not proof.
- A plan may use only the statements the gate allows, so some valid plans are refused.
