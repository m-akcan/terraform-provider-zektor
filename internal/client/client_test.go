package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func server(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	c := New(s.URL, "tok", "test")
	c.PollInterval = time.Millisecond
	return c
}

func TestErrorMessages(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
		body        string
		want        string
	}{
		{"plain text", 409, "text/plain", "Promote or delete the cluster branches first.", "Promote or delete the cluster branches first."},
		{"json message", 400, "application/json", `{"message":"Storage can only grow."}`, "Storage can only grow."},
		{"problem details", 400, "application/problem+json", `{"title":"One or more validation errors occurred.","errors":{"Name":["Role name must start with a letter."]}}`, "Role name must start with a letter."},
		{"proxy page", 502, "text/html", "<html>Bad gateway</html>", "not responding right now (HTTP 502)"},
		{"bad token", 401, "", "", "token was rejected"},
		{"missing scope", 403, "", "", "Settings → Access tokens"},
		{"pinned token", 404, "application/problem+json", `{"title":"Not Found","status":404,"detail":"Not found.","message":"Not found.","error":"Not found."}`, "If the token is pinned"},
		{"feature off", 404, "application/json; charset=utf-8", `{"error":"Not found.","message":"Not found."}`, "isn't available"},
		{"no such route", 404, "application/problem+json", `{"title":"Not Found","status":404,"detail":"Not found.","message":"Not found.","error":"Not found."}`, "Not found on this account"},
		{"problem not found", 404, "application/problem+json", `{"title":"Not Found","status":404,"detail":"Instance not found","traceId":"00-1"}`, "Instance not found"},
		{"empty", 500, "", "", "The request failed (HTTP 500)."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
				if c.contentType != "" {
					w.Header().Set("Content-Type", c.contentType)
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			})
			_, err := cl.GetInstance(context.Background(), "1")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want it to contain %q", err, c.want)
			}
			if IsNotFound(err) != (c.status == 404) {
				t.Fatalf("IsNotFound = %v for %d", IsNotFound(err), c.status)
			}
		})
	}
}

func TestRetriesShortRateLimit(t *testing.T) {
	var calls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("no bearer token")
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		_, _ = w.Write([]byte(`{"id":5,"name":"x"}`))
	})
	inst, err := cl.GetInstance(context.Background(), "5")
	if err != nil || inst.ID != 5 || calls.Load() != 2 {
		t.Fatalf("got %v, %v after %d calls", inst, err, calls.Load())
	}
}

func TestLongRateLimitIsAnError(t *testing.T) {
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "3000")
		w.WriteHeader(429)
	})
	_, err := cl.ScaleInstance(context.Background(), "5", 2, true)
	if err == nil || !strings.Contains(err.Error(), "try again in 51 minute(s)") {
		t.Fatalf("got %v", err)
	}
}

func TestWaitForAction(t *testing.T) {
	var polls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/actions/1": // running twice, then done
			if polls.Add(1) < 3 {
				_, _ = w.Write([]byte(`{"id":1,"status":0}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":1,"status":1}`))
		case "/api/actions/2":
			_, _ = w.Write([]byte(`{"id":2,"status":2,"errorMessage":"No server has room in fsn1."}`))
		case "/api/actions/3":
			_, _ = w.Write([]byte(`{"id":3,"status":"Failure","errorMessage":""}`))
		}
	})
	ctx := context.Background()
	if err := cl.WaitForAction(ctx, 1, "Creating"); err != nil || polls.Load() != 3 {
		t.Fatalf("got %v after %d polls", err, polls.Load())
	}
	if err := cl.WaitForAction(ctx, 2, "Creating"); err == nil || err.Error() != "Creating failed: No server has room in fsn1." {
		t.Fatalf("got %v", err)
	}
	if err := cl.WaitForAction(ctx, 3, "Growing"); err == nil || !strings.Contains(err.Error(), "gave no reason") {
		t.Fatalf("got %v", err)
	}
}

func TestWaitStopsWithContext(t *testing.T) {
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":1,"status":0}`)) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := cl.WaitForAction(ctx, 1, "Scaling"); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("got %v", err)
	}
}

// A gateway error, a dropped connection or a rate limit while polling is not the
// action's outcome: the wait goes on.
func TestWaitRetriesTransientErrors(t *testing.T) {
	var polls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
		switch polls.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html>Bad gateway</html>"))
		case 2:
			w.WriteHeader(503)
		case 3:
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
		case 4:
			w.Header().Set("Retry-After", "3000")
			w.WriteHeader(429)
		case 5:
			_, _ = w.Write([]byte(`{"id":1,"status":0}`))
		default:
			_, _ = w.Write([]byte(`{"id":1,"status":1}`))
		}
	})
	if err := cl.WaitForAction(context.Background(), 1, "Creating"); err != nil || polls.Load() != 6 {
		t.Fatalf("got %v after %d polls", err, polls.Load())
	}
}

// Only a reported failure is the action failing; anything else leaves its outcome open.
func TestWaitTellsFailureFromUnknown(t *testing.T) {
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/actions/2" {
			_, _ = w.Write([]byte(`{"id":2,"status":2,"errorMessage":"No server has room."}`))
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(403)
		_, _ = w.Write([]byte(`{"status":403,"detail":"This token doesn't have the 'instances:read' scope."}`))
	})
	var failed *ActionFailedError
	var calls atomic.Int32
	counted := cl.HTTP.Transport
	if counted == nil {
		counted = http.DefaultTransport
	}
	cl.HTTP.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return counted.RoundTrip(r)
	})
	if err := cl.WaitForAction(context.Background(), 2, "Creating"); !errors.As(err, &failed) {
		t.Fatalf("a reported failure: got %v", err)
	}
	err := cl.WaitForAction(context.Background(), 1, "Creating")
	if err == nil || errors.As(err, &failed) || !strings.Contains(err.Error(), "couldn't be read") || calls.Load() != 2 {
		t.Fatalf("an unreadable action, asked once: got %v after %d calls", err, calls.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cl.WaitForAction(ctx, 2, "Creating"); err == nil || errors.As(err, &failed) {
		t.Fatalf("a stopped wait: got %v", err)
	}
}

// A poll that hangs past the client's own timeout is tried again too.
func TestWaitRetriesHungPoll(t *testing.T) {
	var polls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, r *http.Request) {
		if polls.Add(1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"status":1}`))
	})
	cl.HTTP.Timeout = 50 * time.Millisecond
	if err := cl.WaitForAction(context.Background(), 1, "Creating"); err != nil || polls.Load() != 2 {
		t.Fatalf("got %v after %d polls", err, polls.Load())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An answer cut off midway is transient like no answer at all.
func TestWaitRetriesBrokenBody(t *testing.T) {
	var polls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) == 1 {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"id":1,`))
			conn, _, _ := w.(http.Hijacker).Hijack()
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"status":1}`))
	})
	if err := cl.WaitForAction(context.Background(), 1, "Creating"); err != nil || polls.Load() != 2 {
		t.Fatalf("got %v after %d polls", err, polls.Load())
	}
}

// Transient errors are tried a bounded number of times, then reported.
func TestRetryGivesUp(t *testing.T) {
	var polls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		w.WriteHeader(502)
	})
	err := cl.WaitForAction(context.Background(), 1, "Creating")
	if err == nil || !strings.Contains(err.Error(), "couldn't be read") || polls.Load() != maxTries {
		t.Fatalf("got %v after %d polls", err, polls.Load())
	}
}

// A short rate limit is waited out a bounded number of times, then reported.
func TestRateLimitWaitGivesUp(t *testing.T) {
	var calls atomic.Int32
	cl := server(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
	})
	cl.MaxRetryWait = 2 * time.Second
	_, err := cl.GetInstance(context.Background(), "5")
	if err == nil || !IsTransient(err) || calls.Load() != maxTries {
		t.Fatalf("got %v after %d calls", err, calls.Load())
	}
}
