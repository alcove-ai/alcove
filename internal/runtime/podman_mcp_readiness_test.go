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

// Podman MCP host-network readiness integration test (PR 797 blocker 3).
//
// This test runs the Bridge code on the host — the make watch topology — with
// a real Podman daemon and a real MCP container on the internal Podman
// network, and proves that the host-side readiness probe resolves and reaches
// mcp-<taskID>:3000 (via the container-IP fallback in hostAwareMCPDial, since
// podman network DNS names do not resolve from the host).
//
// It is gated on ALCOVE_PODMAN_MCP_IT=1 and skips everywhere else. The
// functional-tests-podman CI job builds the test MCP image
// (build/Containerfile.mcp-test) and runs this test on the runner host.

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	podmanMCPItEnv       = "ALCOVE_PODMAN_MCP_IT"
	podmanMCPItTestImage = "MCP_TEST_IMAGE" // busybox-based MCP stand-in (build/Containerfile.mcp-test)
	podmanMCPItGateImage = "GATE_IMAGE"     // real Gate image built by the CI job
)

func requirePodmanMCPIt(t *testing.T) (string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping podman MCP integration test in short mode")
	}
	if os.Getenv(podmanMCPItEnv) != "1" {
		t.Skipf("skipping podman MCP integration test: %s != 1", podmanMCPItEnv)
	}
	testImage := os.Getenv(podmanMCPItTestImage)
	gateImage := os.Getenv(podmanMCPItGateImage)
	if testImage == "" || gateImage == "" {
		t.Fatalf("%s and %s must be set with images the runner's podman can pull or already holds", podmanMCPItTestImage, podmanMCPItGateImage)
	}
	return testImage, gateImage
}

// TestPodmanMCPHostReadiness_Delayed proves that with Bridge running on the
// host, RunTask's MCP readiness gate passes: the host-side probe resolves and
// reaches mcp-<taskID>:3000 on the internal Podman network, and Skiff startup
// proceeds only after the probe succeeds.
func TestPodmanMCPHostReadiness_Delayed(t *testing.T) {
	testImage, gateImage := requirePodmanMCPIt(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	p := NewPodmanRuntime()
	taskID := fmt.Sprintf("mcpithost%d", time.Now().UnixNano())
	mcpName := MCPContainerName(taskID)
	defer func() {
		_ = p.CancelTask(ctx, TaskHandle{ID: taskID})
		_ = p.stopAndRemove(ctx, mcpName)
	}()

	started := time.Now()
	handle, err := p.RunTask(ctx, TaskSpec{
		TaskID:          taskID,
		Image:           testImage, // stand-in for Skiff: startup order is what matters
		GateImage:       gateImage,
		Network:         DefaultInternalNetwork,
		ExternalNet:     DefaultExternalNetwork,
		Timeout:         300,
		MCPServerImage:  testImage,
		MCPServerName:   "mcp-test",
		MCPServerEnv:    map[string]string{"MCP_DELAY": "8"},
		MCPFailureMode:  "fail",
	})
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("RunTask failed on the host-Bridge topology (the host-side MCP readiness probe did not pass): %v", err)
	}
	// The probe must have polled through the 8s delay: an earlier return
	// means the probe passed before the MCP server was listening (a
	// false-positive from the rootless port proxy accepting connections to a
	// dead backend).
	if elapsed < 8*time.Second {
		t.Fatalf("RunTask returned after only %v; the readiness gate passed before the MCP server's 8s delay elapsed", elapsed)
	}

	// Independently observe readiness from the host test process: the same
	// address the probe uses must be reachable from the host. Use the same
	// retry loop the probe uses (waitForTCPReady) — a single dial can catch
	// the instant between listener accepts when the stand-in restarts nc.
	dial := p.hostAwareMCPDial(ctx, mcpName)
	if err := waitForTCPReady(ctx, mcpName+":3000", 15*time.Second, 1*time.Second, dial); err != nil {
		t.Fatalf("host-side observation of MCP readiness failed: %v", err)
	}

	// Document which path the host actually used: the container name (works
	// only when the dialing process is itself on the podman network), the
	// published host port (host Bridge under rootless podman), or the
	// container IP (host Bridge under rootful podman).
	nameConn, nameErr := net.DialTimeout("tcp", mcpName+":3000", 5*time.Second)
	if nameConn != nil {
		nameConn.Close()
	}
	ip := p.containerIPAddr(ctx, mcpName)()
	hp := p.publishedHostPort(ctx, mcpName)()
	if nameErr == nil {
		t.Logf("PASS: host resolved the container name %s directly", mcpName)
	} else if hp != "" {
		t.Logf("PASS: host reached MCP via published port %s (container name does not resolve from the host: %v)", hp, nameErr)
	} else {
		t.Logf("PASS: host reached MCP via container IP %s (container name does not resolve from the host: %v)", ip, nameErr)
	}
	_ = handle
}

// TestPodmanMCPHostReadiness_NeverReady proves the negative case from the
// host: an MCP server that never listens makes the readiness probe time out
// and, with failure mode "fail", RunTask errors instead of starting Skiff.
func TestPodmanMCPHostReadiness_NeverReady(t *testing.T) {
	testImage, gateImage := requirePodmanMCPIt(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	p := NewPodmanRuntime()
	// Keep the readiness window short so the test is quick.
	p.mcpReadinessTimeout = 10 * time.Second
	p.mcpRetryInterval = 1 * time.Second
	taskID := fmt.Sprintf("mcpithostnr%d", time.Now().UnixNano())
	gateName := GateContainerName(taskID)
	mcpName := MCPContainerName(taskID)
	// The MCP container must still exist while the readiness probe is
	// polling: the Bridge's orphan sweep deleted live containers mid-probe
	// (2026-12-25), which made this test pass for the wrong reason — a
	// deleted container is never ready either. RunTask's own failure
	// cleanup runs only after the probe has given up, so an attempt that
	// finds the container gone means the sweep took it.
	probeSawContainer := true
	p.dialFn = func(network, addr string, timeout time.Duration) error {
		if _, ok := p.containerCreatedAt(ctx, mcpName); !ok {
			probeSawContainer = false
		}
		conn, dialErr := net.DialTimeout(network, addr, timeout)
		if conn != nil {
			conn.Close()
		}
		return dialErr
	}
	defer func() {
		_ = p.stopAndRemove(ctx, gateName)
		_ = p.stopAndRemove(ctx, mcpName)
	}()

	_, err := p.RunTask(ctx, TaskSpec{
		TaskID:          taskID,
		Image:           testImage,
		GateImage:       gateImage,
		Network:         DefaultInternalNetwork,
		ExternalNet:     DefaultExternalNetwork,
		Timeout:         300,
		MCPServerImage:  testImage,
		MCPServerName:   "mcp-test",
		MCPServerEnv:    map[string]string{"MCP_MODE": "never-ready"},
		MCPFailureMode:  "fail",
	})
	if err == nil {
		t.Fatal("RunTask succeeded although the MCP server never became ready; the host-side readiness gate did not fail the task")
	}
	if !strings.Contains(err.Error(), "MCP") {
		t.Fatalf("RunTask failed for an unexpected reason (want an MCP readiness error): %v", err)
	}
	t.Logf("PASS: never-ready MCP server failed the task from the host: %v", err)
	if !probeSawContainer {
		t.Fatalf("MCP container %s vanished while the readiness probe was still polling; the orphan sweep deleted it mid-probe", mcpName)
	}
	t.Logf("PASS: MCP container %s still existed while the readiness probe gave up", mcpName)
}
