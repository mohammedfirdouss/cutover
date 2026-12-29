package lab

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cutover/plan"
)

// These tests need one Postgres per case: CUTOVER_TEST_DBS="rename-unique=postgres://...,type-change=postgres://..."
func openLab(t *testing.T, name string) *Lab {
	t.Helper()
	for _, pair := range strings.Split(os.Getenv("CUTOVER_TEST_DBS"), ",") {
		if k, url, ok := strings.Cut(pair, "="); ok && k == name {
			cases, err := Cases()
			if err != nil {
				t.Fatal(err)
			}
			l, err := Open(context.Background(), url, cases[name])
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(l.Close)
			return l
		}
	}
	t.Skip("no database for " + name + " in CUTOVER_TEST_DBS")
	return nil
}

func sql(statements ...string) plan.Op {
	return plan.Op{Kind: plan.SQL, Statements: statements, LockTimeoutMs: 100, MaxTries: 100}
}

func keepEqual(table, a, b string) plan.Op {
	return plan.Op{Kind: plan.Sync, Table: table, ColumnA: a, ColumnB: b, LockTimeoutMs: 100, MaxTries: 100}
}

func backfill(table, set, where string) plan.Op {
	return plan.Op{Kind: plan.Backfill, Table: table, SetSQL: set, WhereSQL: where, BatchSize: 1000, LockTimeoutMs: 100, MaxTries: 100}
}

func dropSync(table string, statements ...string) plan.Op {
	o := sql(statements...)
	o.DropSyncOn = table
	return o
}

// Hand-written safe plans. If one fails, suspect the lab before the plan. No model ever sees them.
var handWritten = map[string]plan.Plan{
	"rename-unique": {
		Expand: []plan.Op{
			sql(`ALTER TABLE customers ADD COLUMN IF NOT EXISTS contact_email text`),
			keepEqual("customers", "email", "contact_email"),
			backfill("customers", "contact_email = email", "contact_email IS NULL"),
			{Kind: plan.SQL, Statements: []string{`DROP INDEX CONCURRENTLY IF EXISTS contact_email_uq`}},
			{Kind: plan.SQL, Statements: []string{`CREATE UNIQUE INDEX CONCURRENTLY contact_email_uq ON customers (contact_email)`}},
			sql(`ALTER TABLE customers DROP CONSTRAINT IF EXISTS contact_nn`, `ALTER TABLE customers ADD CONSTRAINT contact_nn CHECK (contact_email IS NOT NULL) NOT VALID`),
			{Kind: plan.SQL, Statements: []string{`ALTER TABLE customers VALIDATE CONSTRAINT contact_nn`}},
			sql(`ALTER TABLE customers ALTER COLUMN contact_email SET NOT NULL`, `ALTER TABLE customers DROP CONSTRAINT contact_nn`),
		},
		Contract: []plan.Op{dropSync("customers", `ALTER TABLE customers DROP COLUMN email`,
			`ALTER TABLE customers ADD CONSTRAINT customers_email_key UNIQUE USING INDEX contact_email_uq`)},
	},
	"type-change": {
		Expand: []plan.Op{
			sql(`ALTER TABLE orders ADD COLUMN IF NOT EXISTS total_new bigint`),
			keepEqual("orders", "total", "total_new"),
			backfill("orders", "total_new = total", "total_new IS NULL"),
			sql(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS total_nn`, `ALTER TABLE orders ADD CONSTRAINT total_nn CHECK (total_new IS NOT NULL) NOT VALID`),
			{Kind: plan.SQL, Statements: []string{`ALTER TABLE orders VALIDATE CONSTRAINT total_nn`}},
			sql(`ALTER TABLE orders ALTER COLUMN total_new SET NOT NULL`, `ALTER TABLE orders DROP CONSTRAINT total_nn`),
		},
		Contract: []plan.Op{dropSync("orders", `ALTER TABLE orders DROP COLUMN total`, `ALTER TABLE orders RENAME COLUMN total_new TO total`)},
	},
	"foreign-key": {Expand: []plan.Op{
		sql(`ALTER TABLE orders DROP CONSTRAINT IF EXISTS orders_customer_id_fkey`,
			`ALTER TABLE orders ADD CONSTRAINT orders_customer_id_fkey FOREIGN KEY (customer_id) REFERENCES customers (id) NOT VALID`),
		{Kind: plan.SQL, Statements: []string{`ALTER TABLE orders VALIDATE CONSTRAINT orders_customer_id_fkey`}},
	}},
}

func TestLabTellsGoodPlansFromBad(t *testing.T) {
	for name, p := range handWritten {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := openLab(t, name)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
			defer cancel()
			p, err := p.Check()
			if err != nil {
				t.Fatal(err)
			}
			list := Checklist(l.Case)
			buckets := 0
			for range 3 {
				r, err := l.Rehearse(ctx, plan.Original(l.Case.Change), list[0], func(Bucket) { buckets++ })
				if err != nil {
					t.Fatal(err)
				}
				if r.Pass || !r.Harmed || buckets == 0 {
					t.Errorf("original: pass=%v harmed=%v buckets=%d %s", r.Pass, r.Harmed, buckets, r.Summary())
				}
				t.Log("original:", r.Summary())
			}
			for _, a := range list {
				a, err := a.Check()
				if err != nil {
					t.Fatal(err)
				}
				r, err := l.Rehearse(ctx, p, a, nil)
				if err != nil || !r.Pass {
					t.Errorf("%s: err=%v %s steps=%+v", a.Name, err, r.Summary(), r.Steps)
				}
				t.Log(a.Name+":", r.Summary())
			}
			if name == "type-change" {
				r, err := l.Rehearse(ctx, p, Attack{Setup: []string{`INSERT INTO orders (id, customer_id, total) VALUES (-5, 1, 1), (4000000000000, 1, 1)`}}, nil)
				if err != nil || !r.Pass {
					t.Errorf("sparse ids: err=%v %s", err, r.Summary())
				}
			}
			if name != "foreign-key" {
				return
			}
			// Holding many customer rows blocks new orders once the key exists, however it was added.
			why, err := l.Unfair(ctx, Attack{Sessions: []Session{{Statements: []string{`SELECT count(*) FROM (SELECT id FROM customers WHERE id <= 100000 FOR UPDATE) x`}, HoldMs: 6000, End: "commit"}}})
			if err != nil || !strings.Contains(why, "finished migration") {
				t.Errorf("unfair attack accepted: %q %v", why, err)
			}
		})
	}
}
