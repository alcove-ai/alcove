// Copyright 2026 Brian Bouterse
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtime

// K8s MCP readiness integration tests (PR 797 blocker 1).
//
// These tests run against a real Kubernetes cluster (k3s in CI) and prove that
// the MCP sidecar's readinessProbe gates progression to the Skiff container:
// with a delayed MCP server, Skiff must not start until the MCP sidecar is
// ready; with a never-ready MCP server, Skiff must never start.
//
// They are gated on ALCOVE_K8S_MCP_IT=1 and skip everywhere else, including
// the PR check job, which has no cluster. The functional-tests-k8s CI job
// builds the test MCP image (build/Containerfile.mcp-test), imports it into
// k3s alongside the real Gate image, and runs these tests via `go test`.

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	k8sMCPItEnv        = "ALCOVE_K8S_MCP_IT"
	k8sMCPItTestImage  = "MCP_TEST_IMAGE" // busybox-based MCP stand-in (build/Containerfile.mcp-test)
	k8sMCPItGateImage  = "GATE_IMAGE"     // real Gate image built and imported by the CI job
	k8sMCPItMCPDelay   = 25 * time.Second // how long the delayed MCP server waits before listening
	k8sMCPItPollPeriod = 2 * time.Second
)

// requireK8sMCPIt skips unless the integration test is explicitly enabled with
// all required images configured.
func requireK8sMCPIt(t *testing.T) (string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping k8s MCP integration test in short mode")
	}
	if v := os.Getenv(k8sMCPItEnv); v != "1" {
		t.Skipf("skipping k8s MCP integration test: %s != 1", k8sMCPItEnv)
	}
	testImage := os.Getenv(k8sMCPItTestImage)
	gateImage := os.Getenv(k8sMCPItGateImage)
	if testImage == "" || gateImage == "" {
		t.Fatalf("%s and %s must be set with the images imported into the cluster", k8sMCPItTestImage, k8sMCPItGateImage)
	}
	return testImage, gateImage
}

// getPodForTask returns the pod created for the given task ID.
func getPodForTask(ctx context.Context, k *KubernetesRuntime, taskID string) (*corev1.Pod, error) {
	pods, err := k.clientset.CoreV1().Pods(k.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("alcove.dev/task-id=%s", taskID),
	})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, nil
	}
	return &pods.Items[0], nil
}

// skiffStarted reports whether the Skiff (main) container has actually been
// started by the kubelet. Status entries can exist for containers that have
// not started yet (state Waiting, e.g. PodInitializing or ContainerCreating),
// so presence of an entry is not proof of start: only a Running or Terminated
// state is.
func skiffStarted(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != "skiff" {
			continue
		}
		return cs.State.Running != nil || cs.State.Terminated != nil
	}
	return false
}

// mcpContainerStatus returns the init container status entry named "mcp".
func mcpContainerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	if pod == nil {
		return nil
	}
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == "mcp" {
			return &pod.Status.InitContainerStatuses[i]
		}
	}
	return nil
}

// TestK8sMCPReadiness_Delayed proves the MCP readinessProbe gates Skiff startup
// on a real Kubernetes cluster: while the MCP sidecar is delayed and not ready,
// the Skiff container must not start; once the probe passes, Skiff starts.
func TestK8sMCPReadiness_Delayed(t *testing.T) {
	testImage, gateImage := requireK8sMCPIt(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	k, err := NewKubernetesRuntime()
	if err != nil {
		t.Fatalf("creating kubernetes runtime: %v", err)
	}
	taskID := "mcpit-delay-" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer func() {
		_ = k.CancelTask(ctx, TaskHandle{ID: taskID, PodName: jobName(taskID)})
	}()

	_, err = k.RunTask(ctx, TaskSpec{
		TaskID:          taskID,
		Image:           testImage, // stand-in for Skiff: start timing is what matters
		GateImage:       gateImage,
		Timeout:         300,
		MCPServerImage:  testImage,
		MCPServerName:   "mcp-test",
		MCPServerEnv:    map[string]string{"MCP_DELAY": "25"},
		MCPFailureMode:  "fail",
	})
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	// Phase 1: for the whole delay window the MCP sidecar must be present but
	// not ready, and Skiff must not have started.
	deadline := time.Now().Add(k8sMCPItMCPDelay - 5*time.Second)
	sawUnreadyMCP := false
	for time.Now().Before(deadline) {
		pod, err := getPodForTask(ctx, k, taskID)
		if err != nil {
			t.Fatalf("listing pods: %v", err)
		}
		if pod != nil {
			if cs := mcpContainerStatus(pod); cs != nil && !cs.Ready {
				sawUnreadyMCP = true
			}
			if skiffStarted(pod) {
				t.Fatalf("FAIL: Skiff container started before the MCP sidecar was ready (pod phase %s)", pod.Status.Phase)
			}
		}
		time.Sleep(k8sMCPItPollPeriod)
	}
	if !sawUnreadyMCP {
		t.Fatal("never observed the MCP sidecar in a not-ready state; the delay window passed before the first observation (increase MCP_DELAY)")
	}

	// Phase 2: after the delay the probe must pass and Skiff must start.
	mcpReadyDeadline := time.Now().Add(90 * time.Second)
	for {
		pod, err := getPodForTask(ctx, k, taskID)
		if err != nil {
			t.Fatalf("listing pods: %v", err)
		}
		if pod != nil {
			cs := mcpContainerStatus(pod)
			if cs == nil || !cs.Ready {
				if time.Now().After(mcpReadyDeadline) {
					t.Fatalf("MCP sidecar never became ready (status: %+v)", cs)
				}
				time.Sleep(k8sMCPItPollPeriod)
				continue
			}
			if !skiffStarted(pod) {
				if time.Now().After(mcpReadyDeadline) {
					t.Fatal("MCP sidecar is ready but Skiff never started")
				}
				time.Sleep(k8sMCPItPollPeriod)
				continue
			}
			t.Logf("PASS: MCP ready gated Skiff start (mcp ready=%v, skiff statuses=%d)", cs.Ready, len(pod.Status.ContainerStatuses))
			return
		}
		if time.Now().After(mcpReadyDeadline) {
			t.Fatal("pod never appeared")
		}
		time.Sleep(k8sMCPItPollPeriod)
	}
}

// TestK8sMCPReadiness_NeverReady proves that a never-ready MCP sidecar keeps
// Skiff from starting at all: over the whole observation window the pod stays
// in Init and the Skiff container never gains a status entry.
func TestK8sMCPReadiness_NeverReady(t *testing.T) {
	testImage, gateImage := requireK8sMCPIt(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	k, err := NewKubernetesRuntime()
	if err != nil {
		t.Fatalf("creating kubernetes runtime: %v", err)
	}
	taskID := "mcpit-never-" + fmt.Sprintf("%d", time.Now().UnixNano())
	defer func() {
		_ = k.CancelTask(ctx, TaskHandle{ID: taskID, PodName: jobName(taskID)})
	}()

	// Short timeout so activeDeadlineSeconds bounds the pod's life if the test
	// fails to clean up; the observation window below is much shorter.
	_, err = k.RunTask(ctx, TaskSpec{
		TaskID:          taskID,
		Image:           testImage,
		GateImage:       gateImage,
		Timeout:         90,
		MCPServerImage:  testImage,
		MCPServerName:   "mcp-test",
		MCPServerEnv:    map[string]string{"MCP_MODE": "never-ready"},
		MCPFailureMode:  "fail",
	})
	if err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	// Observe for 45 seconds: MCP must stay not ready and Skiff must never start.
	observationDeadline := time.Now().Add(45 * time.Second)
	sawMCP := false
	for time.Now().Before(observationDeadline) {
		pod, err := getPodForTask(ctx, k, taskID)
		if err != nil {
			t.Fatalf("listing pods: %v", err)
		}
		if pod != nil {
			if cs := mcpContainerStatus(pod); cs != nil {
				sawMCP = true
				if cs.Ready {
					t.Fatal("FAIL: MCP sidecar became ready in never-ready mode")
				}
			}
			if skiffStarted(pod) {
				t.Fatalf("FAIL: Skiff container started while the MCP sidecar was never ready (pod phase %s)", pod.Status.Phase)
			}
		}
		time.Sleep(k8sMCPItPollPeriod)
	}
	if !sawMCP {
		t.Fatal("never observed the MCP init container; the pod may have failed to schedule")
	}
	t.Log("PASS: never-ready MCP sidecar kept Skiff from starting for the whole observation window")
}
