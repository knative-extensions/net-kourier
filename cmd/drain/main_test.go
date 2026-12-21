/*
Copyright 2026 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDrain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "success", status: http.StatusOK},
		{name: "admin error", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/drain_listeners" || !r.URL.Query().Has("graceful") {
					t.Errorf("unexpected drain request: %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			err := drain(context.Background(), server.URL+"/drain_listeners?graceful")
			if (err != nil) != (tc.status != http.StatusOK) {
				t.Errorf("drain() error = %v, response status = %d", err, tc.status)
			}
		})
	}
}

func TestActiveRequests(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		want    uint64
		wantErr bool
	}{
		{
			name:   "active requests present",
			status: http.StatusOK,
			body:   `{"stats":[{"name":"http.ingress_http.downstream_rq_active","value":3}]}`,
			want:   3,
		},
		{
			name:   "zero active requests",
			status: http.StatusOK,
			body:   `{"stats":[{"name":"http.ingress_http.downstream_rq_active","value":0}]}`,
			want:   0,
		},
		{
			name:   "missing stat treated as zero",
			status: http.StatusOK,
			body:   `{"stats":[]}`,
			want:   0,
		},
		{
			name:    "non-200 response",
			status:  http.StatusServiceUnavailable,
			wantErr: true,
		},
		{
			name:    "invalid JSON",
			status:  http.StatusOK,
			body:    `not-json`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/stats" ||
					r.URL.Query().Get("format") != "json" ||
					r.URL.Query().Get("filter") != activeReqStatRegex {
					t.Errorf("unexpected stats request: %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			got, err := activeRequests(context.Background(), server.URL)
			if (err != nil) != tc.wantErr {
				t.Fatalf("activeRequests() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("activeRequests() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWaitForActiveRequests(t *testing.T) {
	type reply struct {
		status int
		body   string
	}
	ok := func(body string) reply { return reply{status: http.StatusOK, body: body} }
	statZero := ok(`{"stats":[{"name":"http.ingress_http.downstream_rq_active","value":0}]}`)
	statOne := ok(`{"stats":[{"name":"http.ingress_http.downstream_rq_active","value":1}]}`)
	statTwo := ok(`{"stats":[{"name":"http.ingress_http.downstream_rq_active","value":2}]}`)
	statErr := reply{status: http.StatusServiceUnavailable}

	for _, tc := range []struct {
		name        string
		replies     []reply
		timeout     time.Duration
		wantCalls   int32
		wantTimeout bool
	}{
		{
			name:      "exits immediately when zero",
			replies:   []reply{statZero},
			timeout:   time.Second,
			wantCalls: 1,
		},
		{
			name:      "retries across active counts and transient errors until zero",
			replies:   []reply{statTwo, statErr, statOne, statZero},
			timeout:   time.Second,
			wantCalls: 4,
		},
		{
			name:        "stops at deadline when requests never drain",
			replies:     []reply{statOne},
			timeout:     25 * time.Millisecond,
			wantTimeout: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				idx := int(calls.Add(1)) - 1
				if idx >= len(tc.replies) {
					idx = len(tc.replies) - 1
				}
				w.WriteHeader(tc.replies[idx].status)
				_, _ = w.Write([]byte(tc.replies[idx].body))
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()

			waitForActiveRequests(ctx, server.URL, time.Millisecond)

			if tc.wantTimeout {
				if ctx.Err() == nil {
					t.Fatal("expected waitForActiveRequests to wait until context deadline")
				}
				return
			}
			if ctx.Err() != nil {
				t.Fatalf("waitForActiveRequests hit context deadline: %v", ctx.Err())
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("stats calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestParseNonNegativeEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "default when unset", value: "", want: 15},
		{name: "zero", value: "0", want: 0},
		{name: "positive", value: "60", want: 60},
		{name: "negative", value: "-1", wantErr: true},
		{name: "invalid", value: "abc", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_DRAIN_SECONDS", tc.value)
			got, err := parseNonNegativeEnv("TEST_DRAIN_SECONDS", 15)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseNonNegativeEnv() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("parseNonNegativeEnv() = %d, want %d", got, tc.want)
			}
		})
	}
}
