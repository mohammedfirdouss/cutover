package web

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"cutover/run"
)

const token = "0123456789abcdef"

func site(t *testing.T) (*httptest.Server, Remote) {
	t.Helper()
	log, err := run.Open(filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(t.Context(), log, token, false)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(func() { srv.Close(); log.Close() })
	return srv, Remote{Site: srv.URL, Token: token}
}

func do(t *testing.T, method, url, body, lastID string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

func TestOnlyTheRunnerReachesTheRunnerRoutes(t *testing.T) {
	srv, _ := site(t)
	for _, bad := range []string{"", "wrong", token + "x"} {
		if _, err := (Remote{Site: srv.URL, Token: bad}).Waiting(t.Context()); err == nil || !strings.Contains(err.Error(), "401") {
			t.Errorf("token %q: %v", bad, err)
		}
	}
}

func TestVisitorLimits(t *testing.T) {
	srv, runner := site(t)
	submit := func(body string) int { code, _ := do(t, "POST", srv.URL+"/api/runs", body, ""); return code }
	const good = `{"case":"foreign-key"}`
	if got := submit(good); got != http.StatusServiceUnavailable {
		t.Errorf("runner offline: got %d", got)
	}
	if _, err := runner.Waiting(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"case":"DROP TABLE"}`, `nonsense`, ``, `{"case":"` + strings.Repeat("x", 5000) + `"}`} {
		if got := submit(bad); got != http.StatusBadRequest {
			t.Errorf("bad body: got %d", got)
		}
	}
	for i := range 3 {
		if got := submit(good); got != http.StatusOK {
			t.Fatalf("run %d: got %d", i, got)
		}
		id, err := runner.Waiting(t.Context())
		if err != nil || id == "" {
			t.Fatal(id, err)
		}
		if err := runner.Append(t.Context(), id, 1, run.Finished{Outcome: run.Outcome{Result: run.NotSolved}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := submit(good); got != http.StatusTooManyRequests {
		t.Errorf("fourth run this hour: got %d", got)
	}
}

func TestReconnectingBrowserMissesNothing(t *testing.T) {
	srv, runner := site(t)
	ctx := context.Background()
	_, _ = runner.Waiting(ctx)
	do(t, "POST", srv.URL+"/api/runs", `{"case":"foreign-key"}`, "")
	id, err := runner.Waiting(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Append(ctx, id, 1, run.StepStarted{Step: "one"}, run.StepStarted{Step: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := runner.Append(ctx, id, 2, run.StepStarted{Step: "late"}); !errors.Is(err, run.ErrConflict) {
		t.Errorf("a second writer got %v", err)
	}
	if err := runner.Append(ctx, id, 3, run.Finished{Outcome: run.Outcome{Result: run.Passed}}); err != nil {
		t.Fatal(err)
	}
	events := srv.URL + "/api/runs/" + id + "/events"
	if _, all := do(t, "GET", events, "", ""); strings.Count(all, "\nid: ")+1 != 4 || !strings.Contains(all, "event: end") {
		t.Errorf("full stream:\n%s", all)
	}
	if _, rest := do(t, "GET", events+"?after=2", "", ""); strings.Contains(rest, "one") || !strings.Contains(rest, "two") {
		t.Errorf("stream reopened by the page:\n%s", rest)
	}
	if _, rest := do(t, "GET", events+"?after=4", "", ""); strings.Contains(rest, "id: ") || !strings.Contains(rest, "event: end") {
		t.Errorf("stream reopened after the last event:\n%s", rest)
	}
	if _, rest := do(t, "GET", events, "", "2"); strings.Contains(rest, "one") || !strings.Contains(rest, "two") || !strings.Contains(rest, "event: end") {
		t.Errorf("resumed stream:\n%s", rest)
	}
}

func TestKillIsDeliveredOnce(t *testing.T) {
	srv, runner := site(t)
	if code, _ := do(t, "POST", srv.URL+"/api/kill", "", ""); code != http.StatusConflict {
		t.Errorf("nothing to kill: got %d", code)
	}
	_, _ = runner.Waiting(t.Context())
	do(t, "POST", srv.URL+"/api/runs", `{"case":"foreign-key"}`, "")
	if code, _ := do(t, "POST", srv.URL+"/api/kill", "", ""); code != http.StatusAccepted {
		t.Errorf("kill: got %d", code)
	}
	for _, want := range []bool{true, false} {
		if got, err := runner.KillRequested(t.Context()); err != nil || got != want {
			t.Errorf("kill requested: got %v %v, want %v", got, err, want)
		}
	}
}

func TestVisitorsArrivingTogetherCannotOverfillTheQueue(t *testing.T) {
	log, err := run.Open(filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	s, err := New(t.Context(), log, token, true)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	if _, err := (Remote{Site: srv.URL, Token: token}).Waiting(t.Context()); err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var all sync.WaitGroup
	for i := range 30 {
		all.Go(func() {
			req, _ := http.NewRequest("POST", srv.URL+"/api/runs", strings.NewReader(`{"case":"foreign-key"}`))
			req.Header.Set("CF-Connecting-IP", "10.0.0."+strings.Repeat("1", i%3+1)+string(rune('0'+i/3)))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				accepted.Add(1)
			}
		})
	}
	all.Wait()
	if n := accepted.Load(); n != maxWaiting {
		t.Errorf("%d runs accepted, want %d", n, maxWaiting)
	}
}

func TestStreamLimits(t *testing.T) {
	srv, runner := site(t)
	if code, _ := do(t, "GET", srv.URL+"/api/runs/nope/events", "", ""); code != http.StatusNotFound {
		t.Errorf("unknown run: got %d", code)
	}
	_, _ = runner.Waiting(t.Context())
	do(t, "POST", srv.URL+"/api/runs", `{"case":"foreign-key"}`, "")
	id, err := runner.Waiting(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, hangUp := context.WithCancel(t.Context())
	open := func() int {
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/runs/"+id+"/events", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			_, _ = bufio.NewReader(resp.Body).ReadString('\n')
		}
		return resp.StatusCode
	}
	for i := range perWatcher {
		if got := open(); got != http.StatusOK {
			t.Fatalf("stream %d: got %d", i, got)
		}
	}
	if got := open(); got != http.StatusTooManyRequests {
		t.Errorf("one stream too many: got %d", got)
	}
	hangUp()
	ctx = t.Context()
	got := 0
	for range 50 {
		if got = open(); got == http.StatusOK {
			return
		}
	}
	t.Errorf("closed streams still count: got %d", got)
}

func TestVisitorAddress(t *testing.T) {
	for _, c := range []struct {
		proxy            bool
		cloudflare, want string
	}{
		{true, "203.0.113.7", "203.0.113.7"},
		{true, "2001:db8:1:2:aaaa::1", "2001:db8:1:2::/64"},
		{true, "2001:db8:1:2:bbbb::9", "2001:db8:1:2::/64"},
		{false, "203.0.113.7", "192.0.2.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("CF-Connecting-IP", c.cloudflare)
		r.Header.Set("X-Forwarded-For", "198.51.100.1")
		if got := (&Site{proxy: c.proxy}).visitor(r); got != c.want {
			t.Errorf("proxy %v, %s: got %s, want %s", c.proxy, c.cloudflare, got, c.want)
		}
	}
}
