package lab

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"cutover/plan"
)

const (
	overlapAtLeast   = 2 * time.Second
	settle           = time.Second
	planLimit        = 150 * time.Second
	retryPause       = 300 * time.Millisecond
	sessionHeadStart = 3 * time.Second
	role             = "cutover_app" // not a superuser; its password never leaves the local server
	lockID           = 7203311
)

var (
	// ErrNoisy means the app was already struggling before the migration began, so nothing can be concluded.
	ErrNoisy = errors.New("the host is too busy to measure")
	// ErrBadAttack means the attack itself cannot run on this schema.
	ErrBadAttack = errors.New("the attack cannot run")
)

// Lab rehearses one case on one Postgres server. A Go error from it means "could not measure"; a bad plan is a Report.
type Lab struct {
	Case   Case
	Before string // schema before the migration
	Target string // schema after it, taken from a quiet copy

	admin *pgx.Conn
	base  *url.URL
}

// Open takes the server for itself, clears what a killed process left, and prepares the case's seed database.
func Open(ctx context.Context, adminURL string, c Case) (*Lab, error) {
	base, err := url.Parse(adminURL)
	if err != nil {
		return nil, errors.New("the database URL is not valid")
	}
	l := &Lab{Case: c, base: base}
	if l.admin, err = pgx.Connect(ctx, adminURL); err != nil {
		return nil, err
	}
	if err := l.prepare(ctx); err != nil {
		l.Close()
		return nil, fmt.Errorf("prepare %s: %w", c.Name, err)
	}
	return l, nil
}

func (l *Lab) Close() { _ = l.admin.Close(context.Background()) }

func (l *Lab) prepare(ctx context.Context) error {
	// A killed worker's connection can take a moment to go away.
	lockCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		var got bool
		if err := l.admin.QueryRow(lockCtx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&got); err != nil {
			return fmt.Errorf("another worker is using this server: %w", err)
		}
		if got {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	rows, err := l.admin.Query(ctx, `SELECT datname FROM pg_database WHERE datname LIKE 'cutover\_run\_%'`)
	if err != nil {
		return err
	}
	stale, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, db := range stale {
		if err := l.drop(ctx, db); err != nil {
			return err
		}
	}
	if _, err := l.admin.Exec(ctx, `DO $$ BEGIN CREATE ROLE `+role+` LOGIN PASSWORD '`+role+`'; EXCEPTION WHEN duplicate_object THEN NULL; END $$`); err != nil {
		return err
	}
	if err := l.seed(ctx); err != nil {
		return err
	}
	return l.withDB(ctx, "cutover_run_quiet", func(c *pgx.Conn) error {
		if l.Before, err = schemaOf(ctx, c); err != nil {
			return err
		}
		if _, err := c.Exec(ctx, l.Case.Change); err != nil {
			return fmt.Errorf("the migration does not run even on a quiet copy: %w", err)
		}
		l.Target, err = schemaOf(ctx, c)
		return err
	})
}

func (l *Lab) seedName() string { return "cutover_seed_" + l.Case.Name }

// seed builds the template once. It is renamed into place last, so a half-built one is never used.
func (l *Lab) seed(ctx context.Context) error {
	var have bool
	if err := l.admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database d WHERE datname = $1 AND shobj_description(d.oid, 'pg_database') = md5($2))`,
		l.seedName(), l.Case.Seed).Scan(&have); err != nil || have {
		return err
	}
	const building = "cutover_run_seed"
	if err := l.drop(ctx, building); err != nil {
		return err
	}
	if _, err := l.admin.Exec(ctx, `CREATE DATABASE `+building+` OWNER `+role); err != nil {
		return err
	}
	c, err := pgx.Connect(ctx, l.url(building, true))
	if err != nil {
		return err
	}
	_, err = c.Exec(ctx, l.Case.Seed)
	if err == nil {
		_, err = c.Exec(ctx, `VACUUM ANALYZE`)
	}
	_ = c.Close(ctx)
	if err != nil {
		return err
	}
	if err := l.drop(ctx, l.seedName()); err != nil {
		return err
	}
	name := pgx.Identifier{l.seedName()}.Sanitize()
	if _, err := l.admin.Exec(ctx, `ALTER DATABASE `+building+` RENAME TO `+name); err != nil {
		return err
	}
	var hash string
	if err := l.admin.QueryRow(ctx, `SELECT md5($1)`, l.Case.Seed).Scan(&hash); err != nil {
		return err
	}
	_, err = l.admin.Exec(ctx, `COMMENT ON DATABASE `+name+` IS '`+hash+`'`)
	return err
}

func (l *Lab) url(db string, asApp bool) string {
	u := *l.base
	u.Path = "/" + db
	if asApp {
		u.User = url.UserPassword(role, role)
	}
	return u.String()
}

func (l *Lab) drop(ctx context.Context, db string) error {
	_, err := l.admin.Exec(ctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{db}.Sanitize()+` WITH (FORCE)`)
	return err
}

func (l *Lab) copySeed(ctx context.Context, db string) error {
	if err := l.drop(ctx, db); err != nil {
		return err
	}
	_, err := l.admin.Exec(ctx, `CREATE DATABASE `+db+` TEMPLATE `+pgx.Identifier{l.seedName()}.Sanitize()+` OWNER `+role+` STRATEGY FILE_COPY`)
	return err
}

func (l *Lab) withDB(ctx context.Context, db string, f func(*pgx.Conn) error) error {
	if err := l.copySeed(ctx, db); err != nil {
		return err
	}
	defer func() { _ = l.drop(context.Background(), db) }()
	c, err := pgx.Connect(ctx, l.url(db, true))
	if err != nil {
		return err
	}
	defer func() { _ = c.Close(context.Background()) }()
	return f(c)
}

const schemaSQL = `SELECT string_agg(s, E'\n' ORDER BY s) FROM (
	SELECT format('column %s.%s %s%s default %s', table_name, column_name, data_type,
		CASE is_nullable WHEN 'NO' THEN ' not null' ELSE '' END, coalesce(column_default, 'none')) s
		FROM information_schema.columns WHERE table_schema = 'public'
	UNION ALL SELECT format('constraint %s on %s: %s', conname, conrelid::regclass, pg_get_constraintdef(oid))
		FROM pg_constraint WHERE connamespace = 'public'::regnamespace
	UNION ALL SELECT format('index %s%s', pg_get_indexdef(indexrelid), CASE WHEN indisvalid THEN '' ELSE ' INVALID' END)
		FROM pg_index JOIN pg_class ON oid = indexrelid WHERE relnamespace = 'public'::regnamespace
	UNION ALL SELECT format('trigger %s on %s', tgname, tgrelid::regclass) FROM pg_trigger WHERE NOT tgisinternal
	UNION ALL SELECT format('function %s', proname) FROM pg_proc WHERE pronamespace = 'public'::regnamespace) s`

func schemaOf(ctx context.Context, c *pgx.Conn) (s string, err error) {
	err = c.QueryRow(ctx, schemaSQL).Scan(&s)
	return s, err
}

// Bucket is a quarter second of live numbers for the page. Nothing is decided from it.
type Bucket struct {
	AtS    float64 `json:"at_s"`
	OK     int     `json:"ok"`
	Failed int     `json:"failed"`
	Doing  string  `json:"doing"`
}

type mode int

const (
	withPlan mode = iota
	noMigration
	finishedSchema
)

// Rehearse runs the plan under the attack, always on a fresh copy.
func (l *Lab) Rehearse(ctx context.Context, p plan.Plan, a Attack, live func(Bucket)) (Report, error) {
	return l.run(ctx, p, a, withPlan, live)
}

// Unfair says why an attack proves nothing about any plan, or "" if it is fair: it must be
// harmless with no migration, harmless once the migration is finished, and leave the migration possible.
func (l *Lab) Unfair(ctx context.Context, a Attack) (string, error) {
	reason := ""
	err := l.withDB(ctx, "cutover_run_quiet", func(c *pgx.Conn) error {
		for _, s := range append(append([]string{}, a.Setup...), l.Case.Change) {
			if _, err := c.Exec(ctx, s); err != nil {
				reason = "the migration cannot run on this data even with no traffic: " + err.Error()
				return ctx.Err()
			}
		}
		return nil
	})
	if err != nil || reason != "" {
		return reason, err
	}
	a.Kills, a.KillSlow = nil, false
	for m, when := range map[mode]string{noMigration: "with no migration running", finishedSchema: "after the finished migration, so no plan could avoid it"} {
		r, err := l.run(ctx, plan.Plan{}, a, m, nil)
		if err != nil {
			return "", err
		}
		if !r.Pass {
			return "it hurts the app " + when + ": " + r.Summary(), nil
		}
	}
	return "", nil
}

type rehearsal struct {
	*Lab
	db     string
	attack Attack
	mig    *pgx.Conn
	from   time.Time
	r      *Report
	killed map[string]bool

	mu    sync.Mutex
	doing string
}

func (h *rehearsal) at() float64 { return float64(time.Since(h.from).Milliseconds()) / 1000 }

func (l *Lab) run(ctx context.Context, p plan.Plan, a Attack, m mode, live func(Bucket)) (Report, error) {
	var r Report
	const db = "cutover_run_live"
	if err := l.copySeed(ctx, db); err != nil {
		return r, err
	}
	defer func() { _ = l.drop(context.Background(), db) }()

	cfg, err := pgxpool.ParseConfig(l.url(db, true))
	if err != nil {
		return r, err
	}
	cfg.MaxConns, cfg.MinConns = 2*workers, 2*workers
	// No cached plans: one would fail on any type change, whatever the plan did.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return r, err
	}
	defer pool.Close()
	var conns [3]*pgx.Conn
	for i, asApp := range []bool{true, true, false} {
		if conns[i], err = pgx.Connect(ctx, l.url(db, asApp)); err != nil {
			return r, err
		}
	}
	h := &rehearsal{Lab: l, db: db, attack: a, mig: conns[0], r: &r, killed: map[string]bool{}}
	other, watch := conns[1], conns[2]
	defer func() {
		for _, c := range []*pgx.Conn{h.mig, other, watch} {
			_ = c.Close(context.Background())
		}
	}()

	app, setup := l.Case.Old, a.Setup
	if m == finishedSchema {
		app, setup = l.Case.New, append(append([]string{}, a.Setup...), l.Case.Change)
	}
	for _, s := range setup {
		if _, err := h.mig.Exec(ctx, s); err != nil {
			return r, fmt.Errorf("%w: %v", ErrBadAttack, err)
		}
	}

	t := &traffic{pool: pool, c: l.Case, acked: map[int]any{}, touched: map[int]bool{}}
	oldCtx, stopOld := context.WithCancel(ctx)
	newCtx, stopNew := context.WithCancel(ctx)
	defer stopNew()
	defer stopOld()
	t.start(oldCtx, app, 0)
	time.Sleep(settle)
	for _, s := range t.since(0) {
		if s.err != nil {
			stopOld()
			t.wg.Wait()
			return r, fmt.Errorf("%w: %s", ErrNoisy, errorText(s.err))
		}
	}

	h.from = time.Now()
	bg, stopBG := context.WithCancel(ctx)
	defer stopBG()
	var side sync.WaitGroup
	inPlace := make(chan struct{})
	side.Go(func() { runSessions(bg, other, a.Sessions, inPlace) })
	locks := map[string][2]float64{}
	side.Go(func() { h.watchLocks(bg, watch, locks) })
	if live != nil {
		side.Go(func() { h.report(bg, t, live) })
	}

	// Without this, a migration could win the race to its lock and look safe by luck.
	select {
	case <-inPlace:
	case <-time.After(sessionHeadStart):
	}
	done := false
	if m != withPlan {
		time.Sleep(controlFor)
		done = true
	} else {
		done = h.migrate(ctx, p, t, newCtx, stopOld)
	}
	time.Sleep(settle)
	end := time.Now()
	stopOld()
	stopNew()
	t.wg.Wait()
	stopBG()
	side.Wait()
	if err := ctx.Err(); err != nil {
		return r, err
	}

	r.Seconds = end.Sub(h.from).Seconds()
	judgeTraffic(&r, t.samples, h.from, end)
	for k, span := range locks {
		r.Locks = append(r.Locks, fmt.Sprintf("%.1fs-%.1fs %s", span[0], span[1], k))
	}
	sort.Strings(r.Locks)
	r.Locks = r.Locks[:min(len(r.Locks), 25)]

	if done {
		check, err := pgx.Connect(ctx, l.url(db, false))
		if err != nil {
			return r, err
		}
		defer func() { _ = check.Close(context.Background()) }()
		if m == withPlan {
			app = l.Case.New
			got, err := schemaOf(ctx, check)
			if err != nil {
				return r, err
			}
			if got != l.Target {
				r.Findings = append(r.Findings, "final schema differs from the target:\n"+diffLines(l.Target, got))
				return r, nil
			}
		}
		if err := l.checkData(ctx, check, app, t, &r); err != nil {
			return r, err
		}
	}
	r.Pass = len(r.Findings) == 0
	return r, nil
}

// migrate runs the three stages and switches app versions between them.
func (h *rehearsal) migrate(ctx context.Context, p plan.Plan, t *traffic, newCtx context.Context, stopOld func()) bool {
	limited, cancel := context.WithTimeout(ctx, planLimit)
	defer cancel()
	if !h.stage(limited, "expand", p.Expand) {
		return false
	}
	t.start(newCtx, h.Case.New, workers)
	began := time.Now()
	ok := h.stage(limited, "overlap", p.Overlap)
	time.Sleep(time.Until(began.Add(overlapAtLeast)))
	stopOld()
	if !ok {
		return false
	}
	time.Sleep(queryTimeout) // let the old version's last queries drain
	return h.stage(limited, "contract", p.Contract)
}

func (h *rehearsal) stage(ctx context.Context, name string, ops []plan.Op) bool {
	for i := 0; i < len(ops); i++ {
		s := StepLog{Stage: name, Operation: i, What: ops[i].String(), StartS: h.at()}
		h.mu.Lock()
		h.doing = fmt.Sprintf("%s: %s", name, s.What)
		h.mu.Unlock()
		wasKilled := h.arm(name, i)
		var err error
		s.Retries, err = runOp(ctx, h.mig, ops[i])
		s.EndS = h.at()
		if wasKilled() {
			s.Killed = true
			h.r.Steps = append(h.r.Steps, s)
			_ = h.mig.Close(context.Background())
			if h.mig, err = pgx.Connect(ctx, h.url(h.db, true)); err != nil {
				h.r.Findings = append(h.r.Findings, "could not reconnect after the kill: "+err.Error())
				return false
			}
			i = -1
			continue
		}
		if err != nil {
			s.Error = err.Error()
			if ctx.Err() != nil {
				s.Error = fmt.Sprintf("the plan did not finish within %s", planLimit)
			}
			h.r.Findings = append(h.r.Findings, fmt.Sprintf("%s[%d] failed: %s", name, i, s.Error))
		}
		h.r.Steps = append(h.r.Steps, s)
		if err != nil {
			return false
		}
	}
	return true
}

// arm schedules this operation's kill, if the attack has one. The returned func reports whether it struck.
func (h *rehearsal) arm(stage string, op int) func() bool {
	key := fmt.Sprintf("%s[%d]", stage, op)
	after := time.Duration(0)
	if h.attack.KillSlow {
		after = slowOp
	}
	for _, k := range h.attack.Kills {
		if k.Stage == stage && k.Operation == op {
			after = time.Duration(max(k.AfterMs, 1)) * time.Millisecond
		}
	}
	if after == 0 || h.killed[key] {
		return func() bool { return false }
	}
	pid := h.mig.PgConn().PID()
	struck := make(chan struct{})
	timer := time.AfterFunc(after, func() {
		_, _ = h.admin.Exec(context.Background(), `SELECT pg_terminate_backend($1)`, int32(pid))
		close(struck)
	})
	return func() bool {
		if timer.Stop() {
			return false
		}
		<-struck
		h.killed[key] = true
		return true
	}
}

func runOp(ctx context.Context, c *pgx.Conn, o plan.Op) (retries int, err error) {
	if _, err := c.Exec(ctx, fmt.Sprintf(`SET lock_timeout = %d`, o.LockTimeoutMs)); err != nil {
		return 0, err
	}
	retry := func(f func() error) error {
		for try := 1; ; try++ {
			err := f()
			var pg *pgconn.PgError
			if err == nil || !errors.As(err, &pg) || pg.Code != "55P03" || try >= o.MaxTries {
				return err
			}
			retries++
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryPause):
			}
		}
	}
	switch {
	case o.Kind == plan.Backfill:
		// Batches follow the ids that exist, so gaps and negative ids cost nothing.
		var first, last *int64
		if err := c.QueryRow(ctx, `SELECT min(id), max(id) FROM `+o.Table).Scan(&first, &last); err != nil || first == nil {
			return 0, err
		}
		batch := fmt.Sprintf(`SELECT min(id), max(id) FROM (SELECT id FROM %s WHERE id >= $1 AND id <= $2 ORDER BY id LIMIT $3) b`, o.Table)
		for from := *first; from <= *last; {
			var lo, hi *int64
			if err := c.QueryRow(ctx, batch, from, *last, o.BatchSize).Scan(&lo, &hi); err != nil || lo == nil {
				return retries, err
			}
			if err := retry(func() error {
				_, err := c.Exec(ctx, o.BackfillSQL("$1", "$2"), *lo, *hi)
				return err
			}); err != nil {
				return retries, err
			}
			from = *hi + 1
		}
		return retries, nil
	case o.Kind == plan.SQL && len(o.Statements) == 1 && o.DropSyncOn == "":
		// Outside a transaction, because CONCURRENTLY requires it.
		return retries, retry(func() error {
			_, err := c.Exec(ctx, o.Statements[0], pgx.QueryExecModeDescribeExec)
			return err
		})
	}
	return retries, retry(func() error {
		return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
			if o.Kind == plan.Sync {
				_, err := tx.Exec(ctx, o.SyncSQL())
				return err
			}
			if o.DropSyncOn != "" {
				if _, err := tx.Exec(ctx, plan.DropSyncSQL(o.DropSyncOn)); err != nil {
					return err
				}
			}
			for _, s := range o.Statements {
				if _, err := tx.Exec(ctx, s, pgx.QueryExecModeDescribeExec); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func (h *rehearsal) watchLocks(ctx context.Context, c *pgx.Conn, locks map[string][2]float64) {
	for ctx.Err() == nil {
		at := h.at()
		rows, err := c.Query(context.Background(), `SELECT left(regexp_replace(w.query, '\s+', ' ', 'g'), 90), left(regexp_replace(b.query, '\s+', ' ', 'g'), 90), b.state
			FROM pg_stat_activity w CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) p JOIN pg_stat_activity b ON b.pid = p WHERE w.datname = $1`, h.db)
		if err == nil {
			var waiting, blocker, state string
			_, _ = pgx.ForEachRow(rows, []any{&waiting, &blocker, &state}, func() error {
				k := fmt.Sprintf("[%s] waited for [%s] (%s)", waiting, blocker, state)
				span, seen := locks[k]
				if !seen {
					span[0] = at
				}
				span[1] = at
				locks[k] = span
				return nil
			})
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (h *rehearsal) report(ctx context.Context, t *traffic, live func(Bucket)) {
	seen := len(t.since(0))
	for ctx.Err() == nil {
		time.Sleep(250 * time.Millisecond)
		h.mu.Lock()
		b := Bucket{AtS: h.at(), Doing: h.doing}
		h.mu.Unlock()
		fresh := t.since(seen)
		seen += len(fresh)
		for _, s := range fresh {
			if s.err != nil {
				b.Failed++
			} else {
				b.OK++
			}
		}
		live(b)
	}
}

// checkData compares untouched rows with their seeded values, and written rows with what the app was told was saved.
func (l *Lab) checkData(ctx context.Context, c *pgx.Conn, app App, t *traffic, r *Report) error {
	touched := make([]int, 0, len(t.touched))
	for id := range t.touched {
		touched = append(touched, id)
	}
	var kept, altered int
	if err := c.QueryRow(ctx, fmt.Sprintf(`SELECT count(*), count(*) FILTER (WHERE %[1]s::text IS DISTINCT FROM (%[2]s)::text AND id NOT IN (SELECT unnest($1::bigint[])))
		FROM %[3]s WHERE id BETWEEN 1 AND %[4]d`, app.Column, l.Case.Original, app.Table, l.Case.Rows), touched).Scan(&kept, &altered); err != nil {
		return err
	}
	rows, err := c.Query(ctx, fmt.Sprintf(`SELECT id, %s::text FROM %s WHERE id = ANY($1::bigint[])`, app.Column, app.Table), touched)
	if err != nil {
		return err
	}
	lost := 0
	var id int
	var v *string
	if _, err := pgx.ForEachRow(rows, []any{&id, &v}, func() error {
		if want, ok := t.acked[id]; ok && (v == nil || *v != fmt.Sprint(want)) {
			lost++
		}
		return nil
	}); err != nil {
		return err
	}
	if kept != l.Case.Rows || altered > 0 || lost > 0 {
		r.harm("data damaged: %d rows missing, %d untouched rows altered, %d acknowledged writes lost", l.Case.Rows-kept, altered, lost)
	}
	return nil
}
