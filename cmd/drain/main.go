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
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const (
	adminURL            = "http://127.0.0.1:9901"
	defaultDrainSeconds = 15
	pollInterval        = time.Second
	statsRequestTimeout = 2 * time.Second
	activeReqStatName   = "http.ingress_http.downstream_rq_active"
	activeReqStatRegex  = `^http\.ingress_http\.downstream_rq_active$`
)

func main() {
	drainSeconds, err := parseNonNegativeEnv("DRAIN_TIME_SECONDS", defaultDrainSeconds)
	if err != nil {
		log.Fatal(err)
	}
	if drainSeconds == 0 {
		return
	}

	maxDrainSeconds, err := parseNonNegativeEnv("MAX_DRAIN_TIME_SECONDS", drainSeconds)
	if err != nil {
		log.Fatal(err)
	}
	if maxDrainSeconds < drainSeconds {
		log.Printf("MAX_DRAIN_TIME_SECONDS (%d) is less than DRAIN_TIME_SECONDS (%d); using %d",
			maxDrainSeconds, drainSeconds, drainSeconds)
		maxDrainSeconds = drainSeconds
	}

	start := time.Now()
	drainTime := time.Duration(drainSeconds) * time.Second
	maxDrainTime := time.Duration(maxDrainSeconds) * time.Second

	minCtx, minCancel := context.WithDeadline(context.Background(), start.Add(drainTime))
	defer minCancel()

	err = drain(minCtx, adminURL+"/drain_listeners?graceful")
	if err != nil {
		log.Printf("Failed to drain Envoy: %v", err)
	}

	// Keep the gateway alive for the remainder of the drain window, even if the
	// admin request fails, while Service endpoints are updated and Envoy closes
	// its listening sockets.
	<-minCtx.Done()
	if err != nil {
		os.Exit(1)
	}
	if maxDrainTime <= drainTime {
		return
	}

	maxCtx, maxCancel := context.WithDeadline(context.Background(), start.Add(maxDrainTime))
	defer maxCancel()

	waitForActiveRequests(maxCtx, adminURL, pollInterval)
}

func parseNonNegativeEnv(name string, defaultValue int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return defaultValue, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, errors.New(name + " must be a non-negative integer")
	}
	return v, nil
}

func drain(ctx context.Context, endpoint string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected drain response: %s", response.Status)
	}
	return nil
}

func waitForActiveRequests(ctx context.Context, baseURL string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		active, err := activeRequests(ctx, baseURL)
		if err == nil && active == 0 {
			return
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("Failed to read active downstream requests: %v", err)
		}

		select {
		case <-ctx.Done():
			if err != nil {
				log.Printf("Max drain time reached (last stats error: %v)", err)
			} else {
				log.Printf("Max drain time reached with %d active downstream request(s)", active)
			}
			return
		case <-ticker.C:
		}
	}
}

func activeRequests(ctx context.Context, baseURL string) (uint64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, statsRequestTimeout)
	defer cancel()

	endpoint := baseURL + "/stats?format=json&filter=" + url.QueryEscape(activeReqStatRegex)
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("unexpected stats response: %s", response.Status)
	}

	var payload struct {
		Stats []struct {
			Name  string `json:"name"`
			Value uint64 `json:"value"`
		} `json:"stats"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return 0, err
	}

	for _, stat := range payload.Stats {
		if stat.Name == activeReqStatName {
			return stat.Value, nil
		}
	}
	// Stat absent on a healthy 200 response (e.g. LDS has not registered
	// ingress_http yet): no active downstream requests to wait for.
	return 0, nil
}
