# Benchmark

**Question:** can an Attacker AI find failures that a fixed set of safety tests misses?

**Method:** we wrote eight new migrations and locked them by fingerprint before any model saw them. We then compared one AI call, one AI call told the dangers, and Cutover. The budget ran out after four of the eight.

## Results

| Migration | One call | One call told the dangers | Cutover |
|---|---|---|---|
| Unique index, 3,000,000 orders | broken | broken | all 5 plans broken |
| Make a column required, 3,000,000 orders | broken | broken | 4 plans broken, then out of budget |
| `int` to `numeric`, 1,000,000 orders | broken | broken | plan 1 broken, then out of budget |
| Rename a checked column, 500,000 orders | broken | out of budget before the Attacker | out of budget before a plan |
| The other four | not run | not run | not run |
| **Cost** | **$1.14** | **$1.10** | **$3.06** |

- All 11 first plans passed the four fixed tests: busy reports, a crash and restart, a long transaction, and a locked row.
- The Attacker finished with 10 of those 11 and broke all 10. The migration failed each time, and the app was not hurt.

**Repairs can make things worse.** On the unique index, plans 2 and 3 added a clean-up step that altered up to 299,924 rows it should not have and lost saved writes. The Attacker caught both. On the required column, plan 3 stalled writes for 586 ms, and a fixed test caught it.

## Limits

- Each combination ran once. This is a pattern, not a success rate.
- We wrote the migrations ourselves, knowing how Cutover works.
- The exam is harsh. A plan that gives up safely because a transaction outlasted it counts as broken.
- The costs are not equal. Cutover got up to five plans per migration, and the single calls got one.
- We added the split between "hurt the app" and "stopped safely" after the benchmark started. The generated table is unchanged.

## Data

- [Generated table](results/results.md)
- [Every plan and attack](results/runs.json)
- [Migrations](cases) and their [fingerprints](LOCK)

The code that ran is tagged `benchmark`. We fixed bugs afterwards, so run `git checkout benchmark` before checking the fingerprints.

## Run it again

All eight migrations will probably cost more than $15. Start Postgres and load `.env` as in the [main README](../README.md#run-it), then use a new results folder:

```sh
CUTOVER_BENCH_DBS=$DATABASE_URL CUTOVER_BUDGET_USD=20 CUTOVER_LOG=bench.db \
  go run . bench bench/cases my-results
```

Tests against a real Postgres, with no API key:

```sh
CUTOVER_TEST_DBS=foreign-key=$DATABASE_URL go test ./lab
CUTOVER_BENCH_DBS=$DATABASE_URL go test ./lab -run Benchmark -timeout 40m
```
