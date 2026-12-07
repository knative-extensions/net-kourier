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
	"encoding/json"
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

			err := drain(context.Background(), server.Client(), server.URL+"/drain_listeners?graceful")
			if (err != nil) != (tc.status != http.StatusOK) {
				t.Errorf("drain() error = %v, response status = %d", err, tc.status)
			}
		})
	}
}

func TestRunExitsPromptlyWhenNoActiveUpgrades(t *testing.T) {
	var statsCalls atomic.Int32
	server := newMockEnvoyAdmin(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		statsCalls.Add(1)
		writeStatsJSON(t, w, map[string]uint64{upgradeActiveStatName: 0})
	})
	defer server.Close()

	start := time.Now()
	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    50 * time.Millisecond,
		maxDrainTime: 500 * time.Millisecond,
		pollInterval: 10 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
	if elapsed < 45*time.Millisecond || elapsed > 250*time.Millisecond {
		t.Fatalf("elapsed = %v, expected ~50ms (well under 500ms max)", elapsed)
	}
	if statsCalls.Load() != 1 {
		t.Fatalf("statsCalls = %d, want 1", statsCalls.Load())
	}
}

func TestRunWaitsForActiveUpgradesToFinish(t *testing.T) {
	var active atomic.Uint64
	active.Store(2)

	server := newMockEnvoyAdmin(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		writeStatsJSON(t, w, map[string]uint64{upgradeActiveStatName: active.Load()})
	})
	defer server.Close()

	go func() {
		time.Sleep(150 * time.Millisecond)
		active.Store(0)
	}()

	start := time.Now()
	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    50 * time.Millisecond,
		maxDrainTime: time.Second,
		pollInterval: 15 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
	if elapsed < 140*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("elapsed = %v, expected ~150ms", elapsed)
	}
}

func TestRunStopsAtMaxDrainTimeWhenUpgradesNeverClose(t *testing.T) {
	server := newMockEnvoyAdmin(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		writeStatsJSON(t, w, map[string]uint64{upgradeActiveStatName: 1})
	})
	defer server.Close()

	start := time.Now()
	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    50 * time.Millisecond,
		maxDrainTime: 180 * time.Millisecond,
		pollInterval: 15 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
	if elapsed < 170*time.Millisecond || elapsed > 450*time.Millisecond {
		t.Fatalf("elapsed = %v, expected ~180ms", elapsed)
	}
}

func TestRunTransientStatsErrorDoesNotExitEarly(t *testing.T) {
	var statsCalls atomic.Int32
	server := newMockEnvoyAdmin(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		n := statsCalls.Add(1)
		if n <= 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		writeStatsJSON(t, w, map[string]uint64{upgradeActiveStatName: 0})
	})
	defer server.Close()

	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    40 * time.Millisecond,
		maxDrainTime: time.Second,
		pollInterval: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
	if statsCalls.Load() != 4 {
		t.Fatalf("statsCalls = %d, want 4", statsCalls.Load())
	}
}

func TestRunMissingStatDoesNotHang(t *testing.T) {
	server := newMockEnvoyAdmin(t, http.StatusOK, func(w http.ResponseWriter, r *http.Request) {
		writeStatsJSON(t, w, map[string]uint64{})
	})
	defer server.Close()

	start := time.Now()
	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    40 * time.Millisecond,
		maxDrainTime: 500 * time.Millisecond,
		pollInterval: 10 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
	if elapsed > 250*time.Millisecond {
		t.Fatalf("elapsed = %v, expected quick exit after drainTime", elapsed)
	}
}

func TestRunDrainErrorStillWaitsDrainTime(t *testing.T) {
	var statsCalls atomic.Int32
	server := newMockEnvoyAdmin(t, http.StatusInternalServerError, func(w http.ResponseWriter, r *http.Request) {
		statsCalls.Add(1)
	})
	defer server.Close()

	start := time.Now()
	err := run(context.Background(), server.Client(), config{
		adminURL:     server.URL,
		drainTime:    60 * time.Millisecond,
		maxDrainTime: 500 * time.Millisecond,
		pollInterval: 10 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error from drain failure, got nil")
	}
	if elapsed < 55*time.Millisecond || elapsed > 250*time.Millisecond {
		t.Fatalf("elapsed = %v, expected ~60ms", elapsed)
	}
	if statsCalls.Load() != 0 {
		t.Fatalf("statsCalls = %d, want 0 when drain failed", statsCalls.Load())
	}
}

func newMockEnvoyAdmin(t *testing.T, drainStatus int, statsHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/drain_listeners":
			if r.Method != http.MethodPost || !r.URL.Query().Has("graceful") {
				t.Errorf("unexpected drain request: %s %s", r.Method, r.URL)
			}
			w.WriteHeader(drainStatus)
		case "/stats":
			if r.Method != http.MethodGet || r.URL.Query().Get("format") != "json" || r.URL.Query().Get("filter") != upgradeActiveStatRegex {
				t.Errorf("unexpected stats request: %s %s", r.Method, r.URL)
			}
			statsHandler(w, r)
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func writeStatsJSON(t *testing.T, w http.ResponseWriter, values map[string]uint64) {
	t.Helper()
	type entry struct {
		Name  string `json:"name"`
		Value uint64 `json:"value"`
	}
	stats := make([]entry, 0, len(values))
	for k, v := range values {
		stats = append(stats, entry{Name: k, Value: v})
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"stats": stats}); err != nil {
		t.Fatalf("encode stats: %v", err)
	}
}
