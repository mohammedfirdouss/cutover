package lab

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	workers      = 8 // per app version
	pace         = 50 * time.Millisecond
	queryTimeout = time.Second
)

type sample struct {
	at    time.Time
	write bool
	err   error
}

// traffic is the simulated app. It remembers every write the database acknowledged.
type traffic struct {
	pool *pgxpool.Pool
	c    Case
	wg   sync.WaitGroup

	mu      sync.Mutex
	samples []sample
	acked   map[int]any
	touched map[int]bool // written, whether or not acknowledged
}

func (t *traffic) start(ctx context.Context, app App, firstWorker int) {
	for w := firstWorker; w < firstWorker+workers; w++ {
		t.wg.Go(func() {
			time.Sleep(time.Duration(rand.Int63n(int64(pace))))
			tick := time.NewTicker(pace)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					t.query(app, w)
				}
			}
		})
	}
}

func (t *traffic) query(app App, w int) {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	// Each worker writes only its own ids, so its last acknowledged value must survive.
	id := 1 + w + 2*workers*rand.Intn(t.c.Rows/(2*workers)-1)
	kind := rand.Intn(10)
	var err error
	switch {
	case kind == 0:
		_, err = t.pool.Exec(ctx, app.Insert, t.c.value())
	case kind <= 3:
		v := t.c.value()
		_, err = t.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $1 WHERE id = $2`, app.Table, app.Column), v, id)
		t.mu.Lock()
		t.touched[id] = true
		if err == nil {
			t.acked[id] = v
		} else {
			delete(t.acked, id)
		}
		t.mu.Unlock()
	default:
		var v string
		err = t.pool.QueryRow(ctx, fmt.Sprintf(`SELECT %s::text FROM %s WHERE id = $1`, app.Column, app.Table), id).Scan(&v)
	}
	t.mu.Lock()
	t.samples = append(t.samples, sample{time.Now(), kind <= 3, err})
	t.mu.Unlock()
}

func (t *traffic) since(n int) []sample {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]sample(nil), t.samples[n:]...)
}

func errorText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "query took over 1 second"
	}
	return err.Error()
}
