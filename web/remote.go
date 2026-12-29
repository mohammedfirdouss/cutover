package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cutover/run"
)

// Remote is a run.Store that lives on the website. The runner only makes outgoing requests, so it needs no public address.
type Remote struct {
	Site, Token string
}

var client = &http.Client{Timeout: 30 * time.Second}

func (r Remote) call(ctx context.Context, method, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(r.Site, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		if resp.StatusCode == http.StatusConflict {
			return fmt.Errorf("%w: %s", run.ErrConflict, msg)
		}
		return fmt.Errorf("the website said %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (r Remote) Waiting(ctx context.Context) (id string, err error) {
	return id, r.call(ctx, "GET", "/runner/waiting", nil, &id)
}

func (r Remote) Read(ctx context.Context, id string, after int) (out []run.Entry, err error) {
	return out, r.call(ctx, "GET", fmt.Sprintf("/runner/runs/%s?after=%d", url.PathEscape(id), after), nil, &out)
}

// Append retries short outages. If a lost reply hid a success, the retry gets a conflict and the worker reads the run again.
func (r Remote) Append(ctx context.Context, id string, after int, events ...run.Event) (err error) {
	in := make([]run.Entry, len(events))
	for i, e := range events {
		in[i].Event = e
	}
	var ok string
	for wait := time.Second; wait <= 16*time.Second; wait *= 2 {
		err = r.call(ctx, "POST", fmt.Sprintf("/runner/runs/%s?after=%d", url.PathEscape(id), after), in, &ok)
		if err == nil || strings.Contains(err.Error(), run.ErrConflict.Error()) || strings.Contains(err.Error(), "said 4") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return err
}

// KillRequested reports, once, that a visitor pressed "Kill the worker".
func (r Remote) KillRequested(ctx context.Context) (yes bool, err error) {
	return yes, r.call(ctx, "GET", "/runner/kill", nil, &yes)
}
