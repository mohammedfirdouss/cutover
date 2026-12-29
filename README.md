# Cutover

AI can write a database migration that passes the usual safety tests. Cutover sends a second AI to break it, on a real Postgres, before production does.

**Live demo: https://cutover-73j8.onrender.com** (the free host sleeps, so the first load can take a minute). Recorded runs always play; live runs need the runner to be online.

You pick a risky schema change. A **Planner** agent writes a phased, zero-downtime plan for it. An **Attacker** agent studies that plan and designs a situation meant to break it: a long report, a crash halfway through, an import with odd IDs. Code runs each situation against a live database while an app sends it queries, and code alone decides who won. When a plan breaks, the Planner gets the evidence and tries again, up to five times.

A plan passes when it survives every fixed attack and two rounds from the Attacker.

## Results

The question: can an Attacker agent find failures that a fixed set of safety tests misses?

On eight new migrations, locked by fingerprint before any model saw them, we compared one AI call, one AI call told the dangers, and Cutover. The money ran out after four of the eight.

- **All 11 first plans passed all four fixed tests**: busy reports, a crash and restart, a long transaction, and a locked row.
- **The Attacker finished with 10 of those 11 and broke all 10.** Every break was checked as fair and repeated.
- **All 10 stopped safely.** The migration failed, and the app was not hurt.

**Automatic repair is not proven.** No plan from any approach survived the whole exam.

| Migration | One call | One call told the dangers | Cutover |
|---|---|---|---|
| Unique index, 3,000,000 orders | broken | broken | broken, all 5 plans |
| Make a column required, 3,000,000 orders | broken | broken | 4 plans broken, then out of budget |
| `int` to `numeric`, 1,000,000 orders | broken | broken | plan 1 broken, then out of budget |
| Rename a checked column, 500,000 orders | broken | out of budget before the Attacker | out of budget before a plan |
| The other four | not run | not run | not run |

Repair can also make things worse. On the unique index, plan 1 failed without touching data. Plans 2 and 3 added a clean-up step that altered up to 299,924 rows it should not have and lost acknowledged writes. The Attacker caught both in rehearsal. On the required column, plan 3 stalled writes for 586 ms.

How far to trust this:

- Each combination ran once. This is a pattern, not a success rate.
- We wrote the migrations ourselves, knowing how Cutover works.
- The exam is harsh. A plan that gives up safely because a transaction outlasted it counts as broken.
- Cutover got up to five plans per migration and the single calls got one, so the approaches did not cost the same: $3.06, against $1.14 and $1.10.
- The split between "hurt the app" and "stopped safely" was added to this page after the benchmark started. The generated table is unchanged.

Raw data: [table](bench/results/results.md), [every plan and attack](bench/results/runs.json), [migrations](bench/cases), [fingerprints](bench/LOCK). The code that ran is tagged `benchmark`; run `git checkout benchmark` before checking the fingerprints, because we fixed bugs afterwards.

## Try it

You need Go 1.27, Docker and an [Anthropic API key](https://platform.claude.com/). Our one complete Cutover run cost $1.68, and two that the budget cut short had cost $1.73 and $1.03.

```sh
docker run -d --rm --name cutover-pg --cpus 1 --memory 2g \
  -e POSTGRES_PASSWORD=cutover -p 127.0.0.1:5432:5432 postgres:16
cp .env.example .env        # add your key and a random CUTOVER_TOKEN
set -a; . ./.env; set +a

go run . try foreign-key    # one run, in the terminal
```

The runner never spends more than `CUTOVER_BUDGET_USD`. Before each agent step it sets aside $0.88, the most that step could cost, so it stops that much early. Spending is added up across runs in `spend.log`; delete the file to start again from zero. A call that is cut off by "Kill the worker" is billed but not counted.

For the web page, start the site and a runner in two terminals (load `.env` in both), then open http://127.0.0.1:8080.

```sh
go run . serve
go run . work
```

Use a throwaway database server. Cutover creates and drops databases named `cutover_*` on it.

## How it works

See [ARCHITECTURE.md](ARCHITECTURE.md) for the design, the failure handling and the limits.

## Tests

```sh
go test ./...                                   # no database or key needed
CUTOVER_TEST_DBS=foreign-key=$DATABASE_URL go test ./lab    # against real Postgres
CUTOVER_BENCH_DBS=$DATABASE_URL go test ./lab -run Benchmark -timeout 40m
```

To run the whole benchmark again, give it one or more database servers and a new results folder. All eight migrations will probably cost more than $15.

```sh
CUTOVER_BENCH_DBS=$DATABASE_URL CUTOVER_BUDGET_USD=20 CUTOVER_LOG=bench.db \
  go run . bench bench/cases my-results
```

## Built with

Go, [pgx](https://github.com/jackc/pgx), [go-pgquery](https://github.com/wasilibs/go-pgquery) (Postgres's own parser), [modernc SQLite](https://gitlab.com/cznic/sqlite), the [Anthropic Go SDK](https://github.com/anthropics/anthropic-sdk-go) with Claude Opus 5.6, and Postgres 16. Built in December 2026 for the Zyrelyx Global AI Hackathon, with Claude Code as a coding assistant.
