package plan

import (
	"strings"
	"testing"
)

func TestMigrationGate(t *testing.T) {
	for _, sql := range []string{
		`ALTER TABLE a ADD COLUMN IF NOT EXISTS b text NOT NULL DEFAULT 'x'`,
		`ALTER TABLE a ADD CONSTRAINT c CHECK (length(b) > 0) NOT VALID`,
		`ALTER TABLE a VALIDATE CONSTRAINT c`,
		`ALTER TABLE a RENAME COLUMN b TO c`,
		`ALTER INDEX IF EXISTS i RENAME TO j`,
		`ALTER TABLE a ADD CONSTRAINT u UNIQUE USING INDEX i`,
		`ALTER TABLE a ALTER COLUMN b TYPE bigint USING b::bigint`,
		`CREATE UNIQUE INDEX CONCURRENTLY i ON a (lower(b)) WHERE b IS NOT NULL`,
		`DROP INDEX CONCURRENTLY IF EXISTS i`,
		`UPDATE a SET b = split_part(c, ' ', 1)`,
	} {
		if _, err := Migration(sql); err != nil {
			t.Errorf("refused %s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		``,
		`ALTER TABLE a ADD COLUMN b int; DROP DATABASE x`,
		`ALTER TABLE a ADD COLUMN b text DEFAULT pg_sleep(9)`,
		`ALTER TABLE a ADD COLUMN b text DEFAULT pg_catalog.pg_read_file('/etc/passwd')`,
		`ALTER TABLE a OWNER TO postgres`,
		`ALTER TABLE a DISABLE TRIGGER ALL`,
		`ALTER TABLE a SET TABLESPACE x`,
		`ALTER TABLE other.a ADD COLUMN b int`,
		`DO $$ BEGIN PERFORM 1; END $$`,
		`CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'select 1'`,
		`CREATE EXTENSION dblink`,
		`COPY a TO PROGRAM 'sh'`,
		`SET lock_timeout = 0`,
		`DROP TABLE a`,
		`TRUNCATE a`,
		`COMMIT`,
		`SELECT 1`,
	} {
		if got, err := Migration(sql); err == nil {
			t.Errorf("allowed %s as %s", sql, got)
		}
	}
}

func TestTrafficGate(t *testing.T) {
	for _, sql := range []string{
		`SELECT id FROM a WHERE id = 1 FOR UPDATE`,
		`SELECT count(*) FROM (SELECT id FROM a FOR SHARE) x`,
		`INSERT INTO a (id) SELECT g FROM generate_series(1, 10) g ON CONFLICT DO NOTHING`,
		`WITH d AS (DELETE FROM a WHERE id = 1 RETURNING id) SELECT * FROM d`,
	} {
		if _, err := Traffic(sql); err != nil {
			t.Errorf("refused %s: %v", sql, err)
		}
	}
	for _, sql := range []string{
		`SELECT pg_sleep(5)`,
		`SELECT * INTO b FROM a`,
		`SELECT * FROM pg_authid`,
		`SELECT * FROM pg_catalog.pg_class`,
		`SELECT set_config('lock_timeout', '0', false)`,
		`SELECT 1; SELECT 2`,
		`ALTER TABLE a ADD COLUMN b int`,
		`LOCK TABLE a`,
	} {
		if got, err := Traffic(sql); err == nil {
			t.Errorf("allowed %s as %s", sql, got)
		}
	}
}

func TestCheckReportsEveryProblem(t *testing.T) {
	_, err := Plan{
		Expand:   []Op{{Kind: SQL, Statements: []string{`DROP TABLE a`}}},
		Contract: []Op{{Kind: Backfill, Table: "a", SetSQL: "b = c WHERE true; DELETE FROM a; --", BatchSize: 10}, {Kind: Sync, Table: `a"b`}},
	}.Check()
	if err == nil {
		t.Fatal("bad plan accepted")
	}
	for _, want := range []string{"expand[0]", "contract[0]", "contract[1]"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s in: %v", want, err)
		}
	}
}

func TestConcurrentlyStandsAlone(t *testing.T) {
	_, err := Op{Kind: SQL, Statements: []string{`CREATE INDEX CONCURRENTLY i ON a (b)`, `ALTER TABLE a DROP COLUMN c`}}.check()
	if err == nil {
		t.Fatal("CONCURRENTLY allowed inside a transaction")
	}
}
