# Cutover

**Cutover attacks a database migration before production does.**

**[Live demo](https://cutover-73j8.onrender.com)**: watch a recorded run. The first load can take a minute, because the free host sleeps.

[![Watch the Cutover film](docs/demo.jpg)](https://youtu.be/Xt4KP_KS0Hc)

**[Watch the film](https://youtu.be/Xt4KP_KS0Hc)** (2 minutes): a real run, from the first freeze to the attack that breaks the plan.

## Why

Changing a live database can freeze an app or lose data. AI now writes these changes. They look safe and pass the usual tests, yet still fail when something unexpected happens.

A real example from our benchmark:

1. **The change:** add a unique index to 3 million orders.
2. **The AI's plan:** `CREATE UNIQUE INDEX CONCURRENTLY`, the standard safe answer. It passed all four of our fixed tests.
3. **The attack:** an import retries and saves the same order twice, then removes the copy seconds later.
4. **The result:** the index build sees both rows and the migration fails.

Our four fixed tests missed it. The Attacker found it.

## How it works

```mermaid
flowchart LR
  P[Planner AI<br>writes a plan] --> R[Rehearsal<br>on real Postgres]
  A[Attacker AI<br>designs bad moments] --> R
  R --> J{Code checks<br>what happened}
  J -->|plan broke| P
  J -->|plan held| A
```

- **The Planner** turns one risky change into small steps.
- **The rehearsal** runs them on a real Postgres while a test app reads and writes.
- **The Attacker** reads the plan and designs a situation to break it.
- **Code decides who won**, never an AI. A plan loses if a query fails, the app stalls for over half a second, data is lost, or the migration fails.

When a plan loses, the Planner sees the evidence and writes another, up to five plans in all. [ARCHITECTURE.md](ARCHITECTURE.md) has the full design.

## Results

We tested the first plans written by three approaches: one AI call, one AI call told the dangers, and Cutover's Planner.

| | First plans |
|---|---|
| Passed our four fixed tests | **11 of 11** |
| Then broken by the Attacker | **10 of 10** it finished testing |

- **Finding failures works.** Every break was checked as fair and repeated. In all 10, the migration stopped without hurting the app.
- **Fixing them automatically is not proven.** No plan survived the whole exam, including ours. Two repairs damaged data in rehearsal, and the Attacker caught both.
- **This is a small test.** We wrote the migrations ourselves, ran each approach once, and our budget covered four of the eight.

[Full results, limits and raw data](bench/README.md)

## Run it

You need Go 1.27, Docker and an [Anthropic API key](https://platform.claude.com/). A run has cost us between $1 and $2.

**1. Start a throwaway Postgres.** Cutover creates and drops databases on it.

```sh
docker run -d --rm --name cutover-pg --cpus 1 --memory 2g \
  -e POSTGRES_PASSWORD=cutover -p 127.0.0.1:5432:5432 postgres:16
```

**2. Add your settings.** Put your API key and a random `CUTOVER_TOKEN` in `.env`.

```sh
cp .env.example .env
```

**3. Attack a migration.**

```sh
set -a; . ./.env; set +a
go run . try foreign-key
```

**To use the web page instead**, load `.env` in two terminals, run one command in each, then open http://127.0.0.1:8080.

```sh
go run . serve    # the website
go run . work     # the runner, which does the work
```

Spending stops at `CUTOVER_BUDGET_USD`, which is $5 in the example file. [`.env.example`](.env.example) explains each setting.

## Test it

```sh
go test ./...     # no database or API key needed
```

## Built with

Go, Postgres 16, Claude Opus 5.6 through the [Anthropic Go SDK](https://github.com/anthropics/anthropic-sdk-go), [pgx](https://github.com/jackc/pgx), [go-pgquery](https://github.com/wasilibs/go-pgquery) and [modernc SQLite](https://gitlab.com/cznic/sqlite). Built in December 2026 for the Zyrelyx Global AI Hackathon, with Claude Code as a coding assistant. The film uses [Remotion](https://www.remotion.dev) and [Three.js](https://threejs.org), with an AI voice from YarnGPT.
