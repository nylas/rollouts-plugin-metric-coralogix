package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRateLimitedQuery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statuses   []int
		retryAfter string
		wantErr    bool
	}{
		{"recovers", []int{429, 429, 200}, "0", false},
		{"rate limit exhausted", []int{429, 429, 429}, "0", true},
		{"too long to wait", []int{429}, "300", true},
		{"forbidden", []int{403}, "", true},
		{"server error", []int{503}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := int(calls.Add(1)) - 1
				if attempt >= len(tc.statuses) {
					t.Error("unexpected retry")
					w.WriteHeader(500)
					return
				}
				b, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(b), "source logs") || r.Header.Get("Authorization") != "Bearer test" || r.Method != http.MethodPost {
					t.Error("invalid query replay")
				}
				w.Header().Set("Retry-After", tc.retryAfter)
				w.WriteHeader(tc.statuses[attempt])
				if tc.statuses[attempt] == 200 {
					fmt.Fprint(w, "{}\n"+`{"result":{"results":[{"userData":"{\"ratio\":7}"}]}}`)
				}
			}))
			defer server.Close()
			c := CoralogixClient{baseUrl: server.URL, apiKey: "test"}
			got, err := c.executeQuery(context.Background(), "source logs")
			if (err != nil) != tc.wantErr || int(calls.Load()) != len(tc.statuses) {
				t.Fatalf("calls=%d, err=%v", calls.Load(), err)
			}
			if !tc.wantErr && !reflect.DeepEqual(got, []interface{}{map[string]interface{}{"ratio": float64(7)}}) {
				t.Fatalf("query result lost: %v", got)
			}
		})
	}
}

func TestRateLimitDelay(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{{"2", 2 * time.Second}, {now.Add(3 * time.Second).Format(http.TimeFormat), 3 * time.Second}, {now.Add(-time.Second).Format(http.TimeFormat), 0}} {
		if d := rateLimitDelay(tc.header, now, 1); d != tc.want {
			t.Fatalf("header %q: got %v, want %v", tc.header, d, tc.want)
		}
	}
	for _, header := range []string{"", "invalid"} {
		for attempt := 1; attempt <= 2; attempt++ {
			max := time.Second << (attempt - 1)
			if d := rateLimitDelay(header, now, attempt); d < max/2 || d >= max {
				t.Fatalf("backoff outside jitter window: %v", d)
			}
		}
	}
}

func TestCancellationWhileRateLimited(t *testing.T) {
	var calls atomic.Int32
	seen := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			defer close(seen)
		}
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(429)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&CoralogixClient{baseUrl: server.URL}).executeQuery(ctx, "source logs")
		done <- err
	}()
	<-seen
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || calls.Load() != 1 {
			t.Fatalf("calls=%d, err=%v", calls.Load(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop query promptly")
	}
}

func TestRetryAfterBeyondDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(429)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := (&CoralogixClient{baseUrl: server.URL}).executeQuery(ctx, "source logs")
	if err == nil || !strings.Contains(err.Error(), "status 429") || calls.Load() != 1 {
		t.Fatalf("calls=%d err=%v", calls.Load(), err)
	}
}
