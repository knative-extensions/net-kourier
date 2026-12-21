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
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gotest.tools/v3/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/networking/test"
	"knative.dev/networking/test/conformance/ingress"
	ping "knative.dev/networking/test/test_images/grpc-ping/proto"
)

const (
	kourierGatewayNamespace = "kourier-system"
	kourierGatewayLabel     = "app=3scale-kourier-gateway"
)

func TestGracefulShutdown(t *testing.T) {
	gatewayNs := gatewayNamespace()
	drainTime, maxDrainTime := drainDurations(t)

	clients := test.Setup(t)
	ctx := context.Background()
	waitForReadyGatewayPod(ctx, t, clients, gatewayNs)

	// Create HTTP timeout service and ingress.
	httpName, httpPort, _ := ingress.CreateTimeoutService(ctx, t, clients)
	_, httpClient, _ := createSimpleIngress(ctx, t, clients, httpName, httpPort)

	tests := []struct {
		name            string
		requestDuration time.Duration
		wantStatusCode  int
	}{
		{
			name:            fmt.Sprintf("HTTP request shorter than drain time (%s)", drainTime),
			requestDuration: drainTime - 3*time.Second,
			wantStatusCode:  http.StatusOK,
		},
		{
			name:            fmt.Sprintf("HTTP request longer than max drain time (%s)", maxDrainTime),
			requestDuration: maxDrainTime + 5*time.Second,
			wantStatusCode:  0,
		},
	}

	var (
		wsConn     *websocket.Conn
		grpcConn   *grpc.ClientConn
		grpcStream ping.PingService_PingStreamClient
		grpcCancel context.CancelFunc
	)
	const streamSuffix = "- pong"
	extendedDrain := maxDrainTime >= drainTime+10*time.Second
	if extendedDrain {
		holdDuration := drainTime + 5*time.Second
		tests = append(tests, struct {
			name            string
			requestDuration time.Duration
			wantStatusCode  int
		}{
			name:            fmt.Sprintf("HTTP request between drain time (%s) and max drain time (%s)", drainTime, maxDrainTime),
			requestDuration: holdDuration,
			wantStatusCode:  http.StatusOK,
		})

		wsConn = dialWebSocket(ctx, t, clients, streamSuffix)
		defer wsConn.Close()
		if err := echoWebSocket(wsConn, "before-delete", streamSuffix); err != nil {
			t.Fatal("Initial WebSocket echo failed:", err)
		}

		grpcConn, grpcStream, grpcCancel = dialGRPCStream(ctx, t, clients, streamSuffix, maxDrainTime+30*time.Second)
		defer grpcCancel()
		defer grpcConn.Close()
		if err := echoGRPC(grpcStream, "before-delete", streamSuffix); err != nil {
			t.Fatal("Initial gRPC echo failed:", err)
		}
	}

	g := new(errgroup.Group)
	var statusCodes sync.Map

	for _, tc := range tests {
		g.Go(func() error {
			statusCode, err := sendRequest(httpClient, httpName, tc.requestDuration)
			statusCodes.Store(tc.name, statusCode)
			return err
		})
	}

	if extendedDrain {
		holdDuration := drainTime + 5*time.Second
		g.Go(func() error {
			defer wsConn.Close()
			start := time.Now()
			for i := 0; time.Since(start) < holdDuration; i++ {
				time.Sleep(time.Second)
				if err := echoWebSocket(wsConn, fmt.Sprintf("ws-%d", i), streamSuffix); err != nil {
					return fmt.Errorf("WebSocket failed after %v: %w", time.Since(start), err)
				}
			}
			t.Logf("WebSocket survived %v past gateway deletion (DRAIN_TIME_SECONDS=%v)", time.Since(start).Round(time.Millisecond), drainTime)
			return nil
		})
		g.Go(func() error {
			defer grpcConn.Close()
			start := time.Now()
			for i := 0; time.Since(start) < holdDuration; i++ {
				time.Sleep(time.Second)
				if err := echoGRPC(grpcStream, fmt.Sprintf("grpc-%d", i), streamSuffix); err != nil {
					return fmt.Errorf("gRPC stream failed after %v: %w", time.Since(start), err)
				}
			}
			_ = grpcStream.CloseSend()
			t.Logf("gRPC bidirectional stream survived %v past gateway deletion (DRAIN_TIME_SECONDS=%v)", time.Since(start).Round(time.Millisecond), drainTime)
			return nil
		})
	}

	// Ensure the HTTP requests are in-flight before terminating gateway pods.
	time.Sleep(time.Second)
	deleteActiveGatewayPods(ctx, t, clients, gatewayNs)

	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range tests {
		statusCode, _ := statusCodes.Load(tc.name)
		assert.Equal(t, statusCode.(int), tc.wantStatusCode, fmt.Sprintf("%s has failed: expected %d, got %v",
			tc.name, tc.wantStatusCode, statusCode))
	}
}

func TestGracefulShutdownExitsWhenDrained(t *testing.T) {
	gatewayNs := gatewayNamespace()
	drainTime, maxDrainTime := drainDurations(t)
	if maxDrainTime < drainTime+15*time.Second {
		t.Skipf("Skipping early-exit test because MAX_DRAIN_TIME_SECONDS (%v) is not at least 15s above DRAIN_TIME_SECONDS (%v)", maxDrainTime, drainTime)
	}

	clients := test.Setup(t)
	ctx := context.Background()
	waitForReadyGatewayPod(ctx, t, clients, gatewayNs)

	const streamSuffix = "- pong"
	wsConn := dialWebSocket(ctx, t, clients, streamSuffix)
	defer wsConn.Close()
	if err := echoWebSocket(wsConn, "before-delete", streamSuffix); err != nil {
		t.Fatal("Initial WebSocket echo failed:", err)
	}

	grpcConn, grpcStream, grpcCancel := dialGRPCStream(ctx, t, clients, streamSuffix, maxDrainTime+30*time.Second)
	defer grpcCancel()
	defer grpcConn.Close()
	if err := echoGRPC(grpcStream, "before-delete", streamSuffix); err != nil {
		t.Fatal("Initial gRPC echo failed:", err)
	}

	deletedPods := deleteActiveGatewayPods(ctx, t, clients, gatewayNs)
	t.Logf("Deleted gateway pods %v; holding WebSocket and gRPC stream past DRAIN_TIME_SECONDS (%v)", deletedPods, drainTime)

	holdDuration := drainTime + 5*time.Second
	start := time.Now()
	for i := 0; time.Since(start) < holdDuration; i++ {
		time.Sleep(time.Second)
		if err := echoWebSocket(wsConn, fmt.Sprintf("ws-%d", i), streamSuffix); err != nil {
			t.Fatalf("WebSocket failed after %v: %v", time.Since(start), err)
		}
		if err := echoGRPC(grpcStream, fmt.Sprintf("grpc-%d", i), streamSuffix); err != nil {
			t.Fatalf("gRPC stream failed after %v: %v", time.Since(start), err)
		}
	}

	// Close both streams and verify the terminating gateway pod exits promptly,
	// well before MAX_DRAIN_TIME_SECONDS.
	closedAt := time.Now()
	if err := wsConn.Close(); err != nil {
		t.Fatalf("Failed to close WebSocket: %v", err)
	}
	_ = grpcStream.CloseSend()
	grpcCancel()
	if err := grpcConn.Close(); err != nil {
		t.Fatalf("Failed to close gRPC connection: %v", err)
	}

	earlyExitLimit := maxDrainTime - holdDuration - 5*time.Second
	if earlyExitLimit < 10*time.Second {
		earlyExitLimit = 10 * time.Second
	}
	for _, podName := range deletedPods {
		if err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, earlyExitLimit, true, func(ctx context.Context) (bool, error) {
			_, err := clients.KubeClient.CoreV1().Pods(gatewayNs).Get(ctx, podName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}); err != nil {
			t.Fatalf("Deleted gateway pod %s did not terminate within %v after streams closed: %v", podName, earlyExitLimit, err)
		}
		t.Logf("Gateway pod %s terminated %v after streams closed (maxDrainTime=%v)", podName, time.Since(closedAt).Round(time.Millisecond), maxDrainTime)
	}
}

func gatewayNamespace() string {
	if ns := os.Getenv("GATEWAY_NAMESPACE_OVERRIDE"); ns != "" {
		return ns
	}
	return kourierGatewayNamespace
}

func drainDurations(t *testing.T) (time.Duration, time.Duration) {
	t.Helper()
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

	maxDrainTime := drainTime
	if maxSeconds := os.Getenv("MAX_DRAIN_TIME_SECONDS"); maxSeconds != "" {
		maxDrainTime, err = time.ParseDuration(maxSeconds + "s")
		if err != nil {
			t.Fatal("MAX_DRAIN_TIME_SECONDS is an invalid duration:", err)
		}
		if maxDrainTime < drainTime {
			t.Fatalf("MAX_DRAIN_TIME_SECONDS (%v) must be >= DRAIN_TIME_SECONDS (%v)", maxDrainTime, drainTime)
		}
	}
	return drainTime, maxDrainTime
}

func waitForReadyGatewayPod(ctx context.Context, t *testing.T, clients *test.Clients, gatewayNs string) {
	t.Helper()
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
}

func deleteActiveGatewayPods(ctx context.Context, t *testing.T, clients *test.Clients, gatewayNs string) []string {
	t.Helper()
	gatewayPods, err := clients.KubeClient.CoreV1().Pods(gatewayNs).List(ctx, metav1.ListOptions{
		LabelSelector: kourierGatewayLabel,
	})
	if err != nil {
		t.Fatal("Failed to get Gateway pods:", err)
	}
	deletedPods := make([]string, 0, len(gatewayPods.Items))
	for _, pod := range gatewayPods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		deletedPods = append(deletedPods, pod.Name)
		if err := clients.KubeClient.CoreV1().Pods(gatewayNs).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatalf("Failed to delete pod %s: %v", pod.Name, err)
		}
	}
	if len(deletedPods) == 0 {
		t.Fatal("No active gateway pods found to delete")
	}
	return deletedPods
}

func createSimpleIngress(ctx context.Context, t *testing.T, clients *test.Clients, name string, port int) (*v1alpha1.Ingress, *http.Client, context.CancelFunc) {
	t.Helper()
	return ingress.CreateIngressReady(ctx, t, clients, v1alpha1.IngressSpec{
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
}

func dialWebSocket(ctx context.Context, t *testing.T, clients *test.Clients, suffix string) *websocket.Conn {
	t.Helper()
	name, port, _ := ingress.CreateWebsocketService(ctx, t, clients, suffix)
	ing, _, _ := createSimpleIngress(ctx, t, clients, name, port)
	domain := name + ".example.com"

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
	return conn
}

func echoWebSocket(conn *websocket.Conn, msg, suffix string) error {
	deadline := time.Now().Add(5 * time.Second)
	_ = conn.SetWriteDeadline(deadline)
	_ = conn.SetReadDeadline(deadline)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
		return err
	}
	mt, got, err := conn.ReadMessage()
	if err != nil {
		return err
	}
	want := msg + " " + suffix
	if mt != websocket.TextMessage || string(got) != want {
		return fmt.Errorf("WebSocket echo = (%d, %q), want (%d, %q)", mt, got, websocket.TextMessage, want)
	}
	return nil
}

func dialGRPCStream(ctx context.Context, t *testing.T, clients *test.Clients, suffix string, timeout time.Duration) (*grpc.ClientConn, ping.PingService_PingStreamClient, context.CancelFunc) {
	t.Helper()
	name, port, _ := ingress.CreateGRPCService(ctx, t, clients, suffix)
	ing, _, _ := createSimpleIngress(ctx, t, clients, name, port)
	domain := name + ".example.com"
	dialCtx := ingress.CreateDialContext(ctx, t, ing, clients)

	conn, err := grpc.NewClient(
		"passthrough:///"+domain+":80",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return dialCtx(ctx, "tcp", addr)
		}),
	)
	if err != nil {
		t.Fatal("Failed to create gRPC client:", err)
	}

	streamCtx, cancel := context.WithTimeout(ctx, timeout)
	stream, err := ping.NewPingServiceClient(conn).PingStream(streamCtx)
	if err != nil {
		cancel()
		conn.Close()
		t.Fatal("PingStream() failed:", err)
	}
	return conn, stream, cancel
}

func echoGRPC(stream ping.PingService_PingStreamClient, msg, suffix string) error {
	if err := stream.Send(&ping.Request{Msg: msg}); err != nil {
		return err
	}
	resp, err := stream.Recv()
	if err != nil {
		return err
	}
	want := msg + suffix
	if resp.Msg != want {
		return fmt.Errorf("gRPC echo = %q, want %q", resp.Msg, want)
	}
	return nil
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
