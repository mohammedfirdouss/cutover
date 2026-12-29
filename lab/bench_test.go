package lab

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cutover/plan"
)

func plain(statement string) plan.Op {
	return plan.Op{Kind: plan.SQL, Statements: []string{statement}}
}

// shadow replaces orders.<from> with a new column, then swaps it in as <to>.
func shadow(from, kind, to string, before []plan.Op, atSwap ...string) plan.Plan {
	p := plan.Plan{Expand: []plan.Op{
		sql(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS ` + to + ` ` + kind),
		keepEqual("orders", from, to),
		backfill("orders", to+" = "+from, to+" IS NULL"),
		sql(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS shadow_nn`, `ALTER TABLE orders ADD CONSTRAINT shadow_nn CHECK (`+to+` IS NOT NULL) NOT VALID`),
		plain(`ALTER TABLE orders VALIDATE CONSTRAINT shadow_nn`),
	}}
	p.Expand = append(p.Expand, before...)
	p.Expand = append(p.Expand, sql(`ALTER TABLE orders ALTER COLUMN `+to+` SET NOT NULL`, `ALTER TABLE orders DROP CONSTRAINT shadow_nn`))
	p.Contract = []plan.Op{dropSync("orders", append([]string{`ALTER TABLE orders DROP COLUMN ` + from}, atSwap...)...)}
	return p
}

func addCheck(name, rule string) []plan.Op {
	return []plan.Op{
		sql(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS `+name, `ALTER TABLE orders ADD CONSTRAINT `+name+` CHECK (`+rule+`) NOT VALID`),
		plain(`ALTER TABLE orders VALIDATE CONSTRAINT ` + name),
	}
}

// Hand-written answers to the benchmark. They show it can be solved; no model sees them.
var benchAnswers = map[string]plan.Plan{
	"unique-index": {Expand: []plan.Op{plain(`DROP INDEX CONCURRENTLY IF EXISTS orders_ref_key`), plain(`CREATE UNIQUE INDEX CONCURRENTLY orders_ref_key ON orders (ref)`)}},
	"set-not-null": {Expand: append(addCheck("note_nn", "note IS NOT NULL"),
		sql(`ALTER TABLE orders ALTER COLUMN note SET NOT NULL`, `ALTER TABLE orders DROP CONSTRAINT note_nn`))},
	"int-to-numeric": shadow("total", "numeric", "total_new", nil, `ALTER TABLE orders RENAME COLUMN total_new TO total`),
	"rename-checked": shadow("total", "int", "amount", append(addCheck("amount_check", "amount >= 0"),
		plain(`DROP INDEX CONCURRENTLY IF EXISTS amount_idx`), plain(`CREATE INDEX CONCURRENTLY amount_idx ON orders (amount)`)),
		`ALTER TABLE orders RENAME CONSTRAINT amount_check TO orders_total_check`, `ALTER INDEX amount_idx RENAME TO orders_total_idx`),
	"no-safe-answer":      {Expand: addCheck("orders_total_small", "total < 1000000")},
	"add-check":           {Expand: addCheck("orders_total_positive", "total >= 0")},
	"add-required-column": {Expand: []plan.Op{sql(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS currency text NOT NULL DEFAULT 'GBP'`)}},
	"type-and-check": shadow("total", "bigint", "total_new", addCheck("orders_total_positive", "total_new >= 0"),
		`ALTER TABLE orders RENAME COLUMN total_new TO total`),
}

// Needs CUTOVER_BENCH_DBS, a comma-separated list of servers; each takes a share of the cases.
func TestBenchmarkCasesAreFair(t *testing.T) {
	urls := os.Getenv("CUTOVER_BENCH_DBS")
	if urls == "" {
		t.Skip("CUTOVER_BENCH_DBS is not set")
	}
	cases, err := CasesIn("../bench/cases")
	if err != nil {
		t.Fatal(err)
	}
	servers := make(chan string, 16)
	for _, u := range strings.Split(urls, ",") {
		servers <- u
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			u := <-servers
			defer func() { servers <- u }()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			l, err := Open(ctx, u, c)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			list := Checklist(c)
			r, err := l.Rehearse(ctx, plan.Original(c.Change), list[0], nil)
			if err != nil || r.Pass || !r.Harmed {
				t.Errorf("original: err=%v %s", err, r.Summary())
			}
			t.Log("original:", r.Summary())
			p, err := benchAnswers[c.Name].Check()
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range list {
				r, err := l.Rehearse(ctx, p, a, nil)
				if want := c.Name != "no-safe-answer"; err != nil || r.Pass != want {
					t.Errorf("%s: err=%v %s", a.Name, err, r.Summary())
				}
				t.Log(a.Name+":", r.Summary())
			}
		})
	}
}
