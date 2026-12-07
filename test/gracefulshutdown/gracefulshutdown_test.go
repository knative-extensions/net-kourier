//go:build e2e
// +build e2e

/*
Copyright 2020 The Knative Authors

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

package gracefulshutdown

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sync/errgroup"
	"gotest.tools/v3/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/networking/test"
	"knative.dev/networking/test/conformance/ingress"
)

const (
	kourierGatewayNamespace = "kourier-system"
	kourierGatewayLabel     = "app=3scale-kourier-gateway"
)

func TestGracefulShutdown(t *testing.T) {
	gatewayNs := kourierGatewayNamespace
	if gatewayNsOverride := os.Getenv("GATEWAY_NAMESPACE_OVERRIDE"); gatewayNsOverride != "" {
		gatewayNs = gatewayNsOverride
	}

	// Retrieve drain time from environment
	var drainTime time.Duration
	drainTimeSeconds := os.Getenv("DRAIN_TIME_SECONDS")
	if drainTimeSeconds == "" {
		t.Fatal("DRAIN_TIME_SECONDS environment variable must be set")
	}

	drainTime, err := time.ParseDuration(drainTimeSeconds + "s")
	if err != nil {
		t.Fatal("DRAIN_TIME_SECONDS is an invalid duration:", err)
	}
	if drainTime <= 5*time.Second {
		t.Fatal("DRAIN_TIME_SECONDS must be greater than 5")
	}

	clients := test.Setup(t)
	ctx := context.Background()

	// Create a service and an ingress
	name, port, _ := ingress.CreateTimeoutService(ctx, t, clients)
	_, client, _ := ingress.CreateIngressReady(ctx, t, clients, v1alpha1.IngressSpec{
		Rules: []v1alpha1.IngressRule{{
			Hosts:      []string{name + ".example.com"},
			Visibility: v1alpha1.IngressVisibilityExternalIP,
			HTTP: &v1alpha1.HTTPIngressRuleValue{
				Paths: []v1alpha1.HTTPIngressPath{{
					Splits: []v1alpha1.IngressBackendSplit{{
						IngressBackend: v1alpha1.IngressBackend{
							ServiceName:      name,
							ServiceNamespace: test.ServingNamespace,
							ServicePort:      intstr.FromInt(port),
						},
					}},
				}},
			},
		}},
	})

	tests := []struct {
		name            string
		requestDuration time.Duration
		wantStatusCode  int
	}{
		{
			name:            fmt.Sprintf("do a request taking slightly less than the drain time: %s", drainTime),
			requestDuration: drainTime - (3 * time.Second),
			wantStatusCode:  http.StatusOK,
		},
		{
			name:            fmt.Sprintf("do a request taking slightly more than the drain time: %s", drainTime),
			requestDuration: drainTime + (3 * time.Second),
			wantStatusCode:  0,
		},
	}

	g := new(errgroup.Group)
	var statusCodes sync.Map

	// Run all requests asynchronously at the same time, and collect the results in statusCodes map
	for i := range tests {
		test := tests[i]

		g.Go(func() error {
			statusCode, err := sendRequest(client, name, test.requestDuration)
			statusCodes.Store(test.name, statusCode)
			return err
		})
	}

	// Ensures the requests sent by the goroutines above are in-flight
	time.Sleep(1 * time.Second)

	// Retrieve and delete all gateway pods
	gatewayPods, err := clients.KubeClient.CoreV1().Pods(gatewayNs).List(ctx, metav1.ListOptions{
		LabelSelector: kourierGatewayLabel,
	})
	if err != nil {
		t.Fatal("Failed to get Gateway pods:", err)
	}

	for _, gatewayPod := range gatewayPods.Items {
		if err := clients.KubeClient.CoreV1().Pods(gatewayNs).Delete(ctx, gatewayPod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("Failed to delete pod %s: %v", gatewayPod.Name, err)
		}
	}

	// Wait until we get responses from the asynchronous requests
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}

	for _, test := range tests {
		statusCode, _ := statusCodes.Load(test.name)

		assert.Equal(t, statusCode.(int), test.wantStatusCode, fmt.Sprintf("%s has failed: expected %d, got %s",
			test.name, test.wantStatusCode, statusCode))
	}
}

func sendRequest(client *http.Client, name string, requestTimeout time.Duration) (statusCode int, err error) {
	reqURL := fmt.Sprintf("http://%s.example.com?initialTimeout=%d", name, requestTimeout.Milliseconds())
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return 0, fmt.Errorf("error making GET request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		var errURL *url.Error
		// When the gateway cuts the connection (after completing the drain process), an EOF error is returned to the client
		if errors.As(err, &errURL) && errors.Is(errURL, io.EOF) {
			return 0, nil
		}

		return 0, err
	}
	defer resp.Body.Close()

	return resp.StatusCode, nil
}

func TestGracefulShutdownWebSocket(t *testing.T) {
	gatewayNs := kourierGatewayNamespace
	if gatewayNsOverride := os.Getenv("GATEWAY_NAMESPACE_OVERRIDE"); gatewayNsOverride != "" {
		gatewayNs = gatewayNsOverride
	}

	drainTimeSeconds := os.Getenv("DRAIN_TIME_SECONDS")
	if drainTimeSeconds == "" {
		t.Fatal("DRAIN_TIME_SECONDS environment variable must be set")
	}
	drainTime, err := time.ParseDuration(drainTimeSeconds + "s")
	if err != nil {
		t.Fatal("DRAIN_TIME_SECONDS is an invalid duration:", err)
	}

	clients := test.Setup(t)
	ctx := context.Background()

	// Ensure a ready, non-terminating gateway pod exists (e.g. right after TestGracefulShutdown).
	if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		pods, err := clients.KubeClient.CoreV1().Pods(gatewayNs).List(ctx, metav1.ListOptions{
			LabelSelector: kourierGatewayLabel,
		})
		if err != nil {
			return false, err
		}
		for _, p := range pods.Items {
			if p.DeletionTimestamp != nil {
				continue
			}
			for _, c := range p.Status.Conditions {
				if c.Type == "Ready" && c.Status == "True" {
					return true, nil
				}
			}
		}
		return false, nil
	}); err != nil {
		t.Fatal("Timed out waiting for ready gateway pod:", err)
	}

	const suffix = "- pong"
	name, port, _ := ingress.CreateWebsocketService(ctx, t, clients, suffix)
	domain := name + ".example.com"

	ing, _, _ := ingress.CreateIngressReady(ctx, t, clients, v1alpha1.IngressSpec{
		Rules: []v1alpha1.IngressRule{{
			Hosts:      []string{domain},
			Visibility: v1alpha1.IngressVisibilityExternalIP,
			HTTP: &v1alpha1.HTTPIngressRuleValue{
				Paths: []v1alpha1.HTTPIngressPath{{
					Splits: []v1alpha1.IngressBackendSplit{{
						IngressBackend: v1alpha1.IngressBackend{
							ServiceName:      name,
							ServiceNamespace: test.ServingNamespace,
							ServicePort:      intstr.FromInt(port),
						},
					}},
				}},
			},
		}},
	})

	dialer := websocket.Dialer{
		NetDialContext:   ingress.CreateDialContext(ctx, t, ing, clients),
		Proxy:            http.ProxyFromEnvironment,
		HandshakeTimeout: 30 * time.Second,
	}
	u := url.URL{Scheme: "ws", Host: domain, Path: "/"}
	conn, resp, err := dialer.Dial(u.String(), http.Header{"Host": {domain}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		t.Fatal("Failed to dial WebSocket:", err)
	}
	defer conn.Close()

	echo := func(msg string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		_ = conn.SetWriteDeadline(deadline)
		_ = conn.SetReadDeadline(deadline)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatalf("WebSocket write failed: %v", err)
		}
		mt, got, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("WebSocket read failed: %v", err)
		}
		want := msg + " " + suffix
		if mt != websocket.TextMessage || string(got) != want {
			t.Fatalf("WebSocket echo = (%d, %q), want (%d, %q)", mt, got, websocket.TextMessage, want)
		}
	}

	echo("before-delete")

	// Delete all current gateway pods while the WebSocket is active.
	gatewayPods, err := clients.KubeClient.CoreV1().Pods(gatewayNs).List(ctx, metav1.ListOptions{
		LabelSelector: kourierGatewayLabel,
	})
	if err != nil {
		t.Fatal("Failed to list gateway pods:", err)
	}
	deletedPods := make([]string, 0, len(gatewayPods.Items))
	for _, pod := range gatewayPods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		deletedPods = append(deletedPods, pod.Name)
		if err := clients.KubeClient.CoreV1().Pods(gatewayNs).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("Failed to delete gateway pod %s: %v", pod.Name, err)
		}
	}
	if len(deletedPods) == 0 {
		t.Fatal("No active gateway pods found to delete")
	}
	t.Logf("Deleted gateway pods %v; verifying WebSocket survives past DRAIN_TIME_SECONDS (%v)", deletedPods, drainTime)

	// Keep exchanging messages past DRAIN_TIME_SECONDS (drainTime + 10s).
	holdDuration := drainTime + 10*time.Second
	start := time.Now()
	for i := 0; time.Since(start) < holdDuration; i++ {
		time.Sleep(time.Second)
		echo(fmt.Sprintf("during-drain-%d", i))
	}
	t.Logf("WebSocket survived %v after gateway pod deletion (DRAIN_TIME_SECONDS=%v)", time.Since(start).Round(time.Millisecond), drainTime)

	// Close the WebSocket and verify the terminating gateway pod exits promptly
	// (well before MAX_DRAIN_TIME_SECONDS=60s).
	closedAt := time.Now()
	if err := conn.Close(); err != nil {
		t.Fatalf("Failed to close WebSocket: %v", err)
	}
	for _, podName := range deletedPods {
		if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := clients.KubeClient.CoreV1().Pods(gatewayNs).Get(ctx, podName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}); err != nil {
			t.Fatalf("Deleted gateway pod %s did not terminate promptly after WebSocket close: %v", podName, err)
		}
		t.Logf("Gateway pod %s terminated %v after WebSocket closed", podName, time.Since(closedAt).Round(time.Millisecond))
	}
}
