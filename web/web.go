// Package web serves the page, streams runs to it, and lets a runner on another machine do the work.
package web

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"cutover/lab"
	"cutover/run"
)

//go:embed index.html app.js plain.js style.css icon.svg inter-tight.woff2
var page embed.FS

//go:embed all:recordings
var recordings embed.FS

const (
	maxWaiting   = 3
	perVisitor   = 3 // runs an hour
	runnerSilent = 15 * time.Second
	maxBody      = 4 << 20
	pageSize     = 100 // events held in memory for each open stream
	maxStreams   = 100
	perWatcher   = 10 // open streams a visitor
	recorded     = "recorded-"
)

type Site struct {
	log   *run.Log
	cases map[string]lab.Case
	token string
	proxy bool // trust CF-Connecting-IP, which Cloudflare sets in front of our host and visitors cannot

	mu       sync.Mutex
	seen     time.Time // the runner's last request
	kill     bool
	visitors map[string][]time.Time
	watching map[string]int
	streams  int

	queueing sync.Mutex // counting the queue and joining it are one step
}

func New(ctx context.Context, log *run.Log, token string, behindProxy bool) (*Site, error) {
	if len(token) < 16 {
		return nil, errors.New("CUTOVER_TOKEN must be at least 16 characters")
	}
	cases, err := lab.Cases()
	if err != nil {
		return nil, err
	}
	s := &Site{log: log, cases: cases, token: token, proxy: behindProxy, visitors: map[string][]time.Time{}, watching: map[string]int{}}
	return s, s.loadRecordings(ctx)
}

func (s *Site) loadRecordings(ctx context.Context) error {
	files, err := fs.Glob(recordings, "recordings/*.jsonl")
	if err != nil {
		return err
	}
	for _, name := range files {
		data, err := recordings.ReadFile(name)
		if err != nil {
			return err
		}
		id := recorded + strings.TrimSuffix(strings.TrimPrefix(name, "recordings/"), ".jsonl")
		var entries []run.Entry
		lines := bufio.NewScanner(bytes.NewReader(data))
		lines.Buffer(nil, maxBody)
		for lines.Scan() {
			var e run.Entry
			if err := json.Unmarshal(lines.Bytes(), &e); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			entries = append(entries, e)
		}
		if err := errors.Join(lines.Err(), s.log.Import(ctx, id, entries)); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
}

func (s *Site) Handler() http.Handler {
	m := http.NewServeMux()
	m.Handle("GET /", http.FileServerFS(page))
	m.HandleFunc("GET /api/state", s.state)
	m.HandleFunc("POST /api/runs", s.submit)
	m.HandleFunc("GET /api/runs/{id}/events", s.follow)
	m.HandleFunc("POST /api/kill", s.requestKill)
	m.HandleFunc("GET /runner/waiting", s.runner(func(w http.ResponseWriter, r *http.Request) error {
		id, err := s.log.Waiting(r.Context())
		return reply(w, id, err)
	}))
	m.HandleFunc("GET /runner/runs/{id}", s.runner(func(w http.ResponseWriter, r *http.Request) error {
		after, err := strconv.Atoi(r.FormValue("after"))
		if err != nil {
			return err
		}
		entries, err := s.log.Read(r.Context(), r.PathValue("id"), after)
		return reply(w, entries, err)
	}))
	m.HandleFunc("POST /runner/runs/{id}", s.runner(func(w http.ResponseWriter, r *http.Request) error {
		var entries []run.Entry
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&entries); err != nil {
			return err
		}
		after, err := strconv.Atoi(r.FormValue("after"))
		if err != nil {
			return err
		}
		events := make([]run.Event, len(entries))
		for i, e := range entries {
			events[i] = e.Event
		}
		return reply(w, "ok", s.log.Append(r.Context(), r.PathValue("id"), after, events...))
	}))
	m.HandleFunc("GET /runner/kill", s.runner(func(w http.ResponseWriter, r *http.Request) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		k := s.kill
		s.kill = false
		return reply(w, k, nil)
	}))
	return headers(m)
}

func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, v any, err error) error {
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

func (s *Site) runner(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) != 1 {
			http.Error(w, "not the runner", http.StatusUnauthorized)
			return
		}
		s.mu.Lock()
		s.seen = time.Now()
		s.mu.Unlock()
		if err := h(w, r); errors.Is(err, run.ErrConflict) {
			http.Error(w, err.Error(), http.StatusConflict)
		} else if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	}
}

func (s *Site) online() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.seen) < runnerSilent
}

type caseView struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Change string `json:"change"`
}

func (s *Site) state(w http.ResponseWriter, r *http.Request) {
	runs, err := s.log.Runs(r.Context(), 30)
	if err != nil {
		http.Error(w, "could not read the runs", http.StatusInternalServerError)
		return
	}
	var cases []caseView
	for _, name := range []string{"rename-unique", "type-change", "foreign-key"} {
		c := s.cases[name]
		cases = append(cases, caseView{c.Name, c.Title, c.Change})
	}
	_ = reply(w, map[string]any{"online": s.online(), "cases": cases, "runs": runs}, nil)
}

func (s *Site) submit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Case string `json:"case"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1000)).Decode(&in); err != nil {
		http.Error(w, "send a case name", http.StatusBadRequest)
		return
	}
	if _, ok := s.cases[in.Case]; !ok {
		http.Error(w, "unknown migration", http.StatusBadRequest)
		return
	}
	if !s.online() {
		http.Error(w, "The live runner is offline. Recorded runs still play.", http.StatusServiceUnavailable)
		return
	}
	s.queueing.Lock()
	defer s.queueing.Unlock()
	n, err := s.log.Unfinished(r.Context())
	if err != nil {
		http.Error(w, "could not read the queue", http.StatusInternalServerError)
		return
	}
	if n >= maxWaiting {
		http.Error(w, "The queue is full. Try again in a few minutes.", http.StatusTooManyRequests)
		return
	}
	if !s.allow(s.visitor(r)) {
		http.Error(w, "That is three runs this hour. Recorded runs still play.", http.StatusTooManyRequests)
		return
	}
	id, err := s.log.Submit(r.Context(), run.Queued{Case: in.Case, Strategy: run.Cutover})
	if err != nil {
		http.Error(w, "could not queue the run", http.StatusInternalServerError)
		return
	}
	_ = reply(w, map[string]string{"id": id}, nil)
}

func (s *Site) visitor(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if s.proxy {
		host = r.Header.Get("CF-Connecting-IP")
	}
	// One home or phone usually holds a whole IPv6 /64, so count it as one visitor.
	if ip, err := netip.ParseAddr(host); err == nil && ip.Is6() && !ip.Is4In6() {
		if block, err := ip.Prefix(64); err == nil {
			return block.String()
		}
	}
	return host
}

func (s *Site) allow(who string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	hourAgo := time.Now().Add(-time.Hour)
	for v, times := range s.visitors {
		for len(times) > 0 && times[0].Before(hourAgo) {
			times = times[1:]
		}
		if s.visitors[v] = times; len(times) == 0 {
			delete(s.visitors, v)
		}
	}
	if len(s.visitors[who]) >= perVisitor {
		return false
	}
	s.visitors[who] = append(s.visitors[who], time.Now())
	return true
}

func (s *Site) requestKill(w http.ResponseWriter, r *http.Request) {
	id, err := s.log.Waiting(r.Context())
	if err != nil || id == "" || !s.online() {
		http.Error(w, "No live run to interrupt.", http.StatusConflict)
		return
	}
	s.mu.Lock()
	s.kill = true
	s.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
}

func (s *Site) watch(who string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.streams >= maxStreams || s.watching[who] >= perWatcher {
		return false
	}
	s.streams++
	s.watching[who]++
	return true
}

func (s *Site) unwatch(who string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams--
	if s.watching[who]--; s.watching[who] == 0 {
		delete(s.watching, who)
	}
}

// follow streams a run from any point. The sequence number is the stream ID, so a reconnecting browser misses nothing.
func (s *Site) follow(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if first, err := s.log.Page(r.Context(), id, 0, 1); err != nil || len(first) == 0 {
		http.Error(w, "no such run", http.StatusNotFound)
		return
	}
	who := s.visitor(r)
	if !s.watch(who) {
		http.Error(w, "Too many people are watching. Try again in a minute.", http.StatusTooManyRequests)
		return
	}
	defer s.unwatch(who)
	after, _ := strconv.Atoi(r.Header.Get("Last-Event-ID"))
	if after == 0 {
		after, _ = strconv.Atoi(r.FormValue("after"))
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	out := http.NewResponseController(w)
	beat := time.Now()
	at := max(after-1, 0) // reread the last event the page has: if it finished the run, the page still needs the end
	for {
		entries, err := s.log.Page(r.Context(), id, at, pageSize)
		if err != nil {
			return
		}
		_ = out.SetWriteDeadline(time.Now().Add(20 * time.Second)) // drop a browser that stops reading
		for _, e := range entries {
			data, err := json.Marshal(e)
			if err != nil {
				return
			}
			if e.Seq > after {
				fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.Seq, data)
			}
			at = e.Seq
			if _, done := e.Event.(run.Finished); done {
				fmt.Fprint(w, "event: end\ndata: {}\n\n")
				_ = out.Flush()
				return
			}
		}
		if len(entries) == 0 && time.Since(beat) > 10*time.Second {
			fmt.Fprint(w, "event: beat\ndata: {}\n\n") // lets the page notice a connection that died silently
		}
		if len(entries) > 0 || time.Since(beat) > 10*time.Second {
			beat = time.Now()
			if out.Flush() != nil {
				return
			}
		}
		if len(entries) == pageSize {
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}
