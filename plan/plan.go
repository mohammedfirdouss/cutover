package plan

import (
	"errors"
	"fmt"
	"strings"
)

const (
	SQL      = "sql"
	Sync     = "sync_columns"
	Backfill = "backfill"

	MaxTries = 100
	maxOps   = 30
)

// Op is flat rather than a union because structured output handles that shape reliably.
type Op struct {
	Kind          string   `json:"kind" jsonschema:"enum=sql,enum=sync_columns,enum=backfill"`
	Statements    []string `json:"statements"`
	DropSyncOn    string   `json:"drop_sync_on"`
	LockTimeoutMs int      `json:"lock_timeout_ms"`
	MaxTries      int      `json:"max_tries"`
	Table         string   `json:"table"`
	ColumnA       string   `json:"column_a"`
	ColumnB       string   `json:"column_b"`
	SetSQL        string   `json:"set_sql"`
	WhereSQL      string   `json:"where_sql"`
	BatchSize     int      `json:"batch_size"`
}

// Plan always has all three stages, so it cannot leave out the time when both app versions run.
type Plan struct {
	Expand   []Op `json:"expand"`
	Overlap  []Op `json:"overlap"`
	Contract []Op `json:"contract"`
}

// Original is the requested migration run as written: one step, no lock timeout.
func Original(change string) Plan {
	return Plan{Expand: []Op{{Kind: SQL, Statements: []string{change}}}}
}

func (p Plan) Stage(name string) []Op {
	return map[string][]Op{"expand": p.Expand, "overlap": p.Overlap, "contract": p.Contract}[name]
}

// Check returns the plan with every statement re-printed, or every problem found.
func (p Plan) Check() (Plan, error) {
	var out Plan
	var problems []error
	for _, s := range []struct {
		name string
		from []Op
		to   *[]Op
	}{{"expand", p.Expand, &out.Expand}, {"overlap", p.Overlap, &out.Overlap}, {"contract", p.Contract, &out.Contract}} {
		for i, o := range s.from {
			clean, err := o.check()
			if err != nil {
				problems = append(problems, fmt.Errorf("%s[%d]: %w", s.name, i, err))
			}
			*s.to = append(*s.to, clean)
		}
	}
	if n := len(p.Expand) + len(p.Overlap) + len(p.Contract); n == 0 || n > maxOps {
		problems = append(problems, fmt.Errorf("a plan needs 1 to %d operations, got %d", maxOps, n))
	}
	return out, errors.Join(problems...)
}

func (o Op) check() (Op, error) {
	if o.LockTimeoutMs < 0 || o.LockTimeoutMs > 60000 {
		return o, errors.New("lock_timeout_ms must be 0 to 60000")
	}
	o.MaxTries = min(max(o.MaxTries, 1), MaxTries)
	switch o.Kind {
	case SQL:
		if o.DropSyncOn != "" && !ident.MatchString(o.DropSyncOn) {
			return o, fmt.Errorf("bad table name %q", o.DropSyncOn)
		}
		if len(o.Statements) == 0 && o.DropSyncOn == "" {
			return o, errors.New("sql needs statements")
		}
		clean := make([]string, len(o.Statements))
		for i, s := range o.Statements {
			c, err := Migration(s)
			if err != nil {
				return o, err
			}
			if strings.Contains(c, " CONCURRENTLY ") && (len(o.Statements) > 1 || o.DropSyncOn != "") {
				return o, errors.New("a CONCURRENTLY statement must be an operation of its own")
			}
			clean[i] = c
		}
		o.Statements = clean
	case Sync:
		if !ident.MatchString(o.Table) || !ident.MatchString(o.ColumnA) || !ident.MatchString(o.ColumnB) {
			return o, errors.New("sync_columns needs table, column_a and column_b")
		}
	case Backfill:
		if !ident.MatchString(o.Table) || o.BatchSize < 1 {
			return o, errors.New("backfill needs table, set_sql and a positive batch_size")
		}
		if _, err := Migration(o.BackfillSQL("1", "2")); err != nil {
			return o, err
		}
	default:
		return o, fmt.Errorf("unknown kind %q", o.Kind)
	}
	return o, nil
}

// BackfillSQL updates ids from first to last, both included.
func (o Op) BackfillSQL(first, last string) string {
	where := o.WhereSQL
	if where == "" {
		where = "true"
	}
	return fmt.Sprintf(`UPDATE %s SET %s WHERE id >= %s AND id <= %s AND (%s)`, o.Table, o.SetSQL, first, last, where)
}

// SyncSQL installs a trigger that keeps two columns equal in both directions. The model supplies only names.
func (o Op) SyncSQL() string {
	return strings.NewReplacer("{t}", o.Table, "{a}", o.ColumnA, "{b}", o.ColumnB).Replace(syncTemplate)
}

func DropSyncSQL(table string) string {
	return fmt.Sprintf(`DROP TRIGGER IF EXISTS sync_%[1]s ON %[1]s; DROP FUNCTION IF EXISTS sync_%[1]s()`, table)
}

func (o Op) String() string {
	switch o.Kind {
	case Sync:
		return fmt.Sprintf("keep %s.%s and %s.%s equal", o.Table, o.ColumnA, o.Table, o.ColumnB)
	case Backfill:
		return fmt.Sprintf("backfill %s: %s, %d ids at a time", o.Table, o.SetSQL, o.BatchSize)
	}
	s := strings.Join(o.Statements, "; ")
	if o.DropSyncOn != "" {
		s = strings.TrimSuffix("stop syncing "+o.DropSyncOn+"; "+s, "; ")
	}
	return s
}

const syncTemplate = `CREATE OR REPLACE FUNCTION sync_{t}() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	IF TG_OP = 'INSERT' THEN
		NEW.{a} := coalesce(NEW.{a}, NEW.{b});
		NEW.{b} := coalesce(NEW.{b}, NEW.{a});
	ELSIF NEW.{b} IS DISTINCT FROM OLD.{b} THEN NEW.{a} := NEW.{b};
	ELSE NEW.{b} := NEW.{a};
	END IF;
	RETURN NEW; END $$;
CREATE OR REPLACE TRIGGER sync_{t} BEFORE INSERT OR UPDATE ON {t} FOR EACH ROW EXECUTE FUNCTION sync_{t}()`
