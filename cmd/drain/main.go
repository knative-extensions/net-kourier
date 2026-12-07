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

type config struct {
	adminURL     string
	drainTime    time.Duration
	maxDrainTime time.Duration
	pollInterval time.Duration
}

const (
	defaultAdminURL        = "http://127.0.0.1:9901"
	defaultDrainSeconds    = 15
	defaultPollInterval    = time.Second
	statsRequestTimeout    = 2 * time.Second
	upgradeActiveStatName  = "http.ingress_http.downstream_cx_upgrades_active"
	upgradeActiveStatRegex = `^http\.ingress_http\.downstream_cx_upgrades_active$`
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

	cfg := config{
		adminURL:     defaultAdminURL,
		drainTime:    time.Duration(drainSeconds) * time.Second,
		maxDrainTime: time.Duration(maxDrainSeconds) * time.Second,
		pollInterval: defaultPollInterval,
	}

	if err := run(context.Background(), http.DefaultClient, cfg); err != nil {
		log.Print(err)
		os.Exit(1)
	}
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

func run(ctx context.Context, client *http.Client, cfg config) error {
	start := time.Now()
	minCtx, minCancel := context.WithDeadline(ctx, start.Add(cfg.drainTime))
	defer minCancel()

	drainErr := drain(minCtx, client, cfg.adminURL+"/drain_listeners?graceful")
	if drainErr != nil {
		log.Printf("Failed to drain Envoy: %v", drainErr)
	}

	// Keep the gateway alive for the remainder of the drain window, even if the
	// admin request fails, while Service endpoints are updated and Envoy closes
	// its listening sockets.
	<-minCtx.Done()
	if drainErr != nil {
		return drainErr
	}
	if cfg.maxDrainTime <= cfg.drainTime || ctx.Err() != nil {
		return nil
	}

	maxCtx, maxCancel := context.WithDeadline(ctx, start.Add(cfg.maxDrainTime))
	defer maxCancel()

	waitForUpgrades(maxCtx, client, cfg.adminURL, cfg.pollInterval)
	return nil
}

func drain(ctx context.Context, client *http.Client, endpoint string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected drain response: %s", response.Status)
	}
	return nil
}

func waitForUpgrades(ctx context.Context, client *http.Client, adminURL string, pollInterval time.Duration) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var lastActive uint64
	for {
		active, err := activeUpgrades(ctx, client, adminURL)
		if err != nil {
			log.Printf("Failed to read active WebSocket upgrades: %v", err)
		} else {
			lastActive = active
			if active == 0 {
				return
			}
		}

		select {
		case <-ctx.Done():
			log.Printf("Max drain time reached with %d active WebSocket upgrade(s)", lastActive)
			return
		case <-ticker.C:
		}
	}
}

func activeUpgrades(ctx context.Context, client *http.Client, adminURL string) (uint64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, statsRequestTimeout)
	defer cancel()

	endpoint := adminURL + "/stats?format=json&filter=" + url.QueryEscape(upgradeActiveStatRegex)
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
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
		if stat.Name == upgradeActiveStatName {
			return stat.Value, nil
		}
	}
	// Stat absent on a healthy 200 response (e.g. LDS has not registered
	// ingress_http yet): no active WebSocket upgrades to wait for.
	return 0, nil
}
