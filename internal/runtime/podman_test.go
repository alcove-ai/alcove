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

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeExecCommand returns a function that creates exec.Cmd pointing to the
// test binary itself with a special env var, so we can control the output.
// The "args" passed to the command are recorded for later inspection.
func fakeExecCommand(t *testing.T, stdout string, exitCode int) (func(ctx context.Context, name string, args ...string) *exec.Cmd, *[][]string) {
	t.Helper()
	var calls [][]string

	fn := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))

		cs := []string{"-test.run=TestHelperProcess", "--", name}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{
			"GO_WANT_HELPER_PROCESS=1",
			fmt.Sprintf("GO_HELPER_STDOUT=%s", stdout),
			fmt.Sprintf("GO_HELPER_EXIT_CODE=%d", exitCode),
		}
		return cmd
	}
	return fn, &calls
}

// fakeExecCommandMulti returns a function that returns different outputs
// based on the call index.
func fakeExecCommandMulti(t *testing.T, responses []fakeResponse) (func(ctx context.Context, name string, args ...string) *exec.Cmd, *[][]string) {
	t.Helper()
	var calls [][]string
	callIdx := 0

	fn := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, args...))
		resp := responses[0]
		if callIdx < len(responses) {
			resp = responses[callIdx]
		}
		callIdx++

		cs := []string{"-test.run=TestHelperProcess", "--", name}
		cs = append(cs, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cs...)
		cmd.Env = []string{
			"GO_WANT_HELPER_PROCESS=1",
			fmt.Sprintf("GO_HELPER_STDOUT=%s", resp.stdout),
			fmt.Sprintf("GO_HELPER_EXIT_CODE=%d", resp.exitCode),
		}
		return cmd
	}
	return fn, &calls
}

type fakeResponse struct {
	stdout   string
	exitCode int
}

// TestHelperProcess is not a real test. It is used as a fake podman binary
// by the fakeExecCommand helper. See https://npf.io/2015/06/testing-exec-command/
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stdout, os.Getenv("GO_HELPER_STDOUT"))
	exitCode := 0
	if code := os.Getenv("GO_HELPER_EXIT_CODE"); code != "" {
		// Exit with the exact code so tests can tell podman's "not found"
		// (1) from its generic error (125).
		exitCode, _ = strconv.Atoi(code)
	}
	os.Exit(exitCode)
}

func TestContainerNaming(t *testing.T) {
	tests := []struct {
		taskID     string
		wantSkiff  string
		wantGate   string
	}{
		{"abc123", "skiff-abc123", "gate-abc123"},
		{"task-uuid-1234", "skiff-task-uuid-1234", "gate-task-uuid-1234"},
		{"", "skiff-", "gate-"},
	}

	for _, tt := range tests {
		if got := SkiffContainerName(tt.taskID); got != tt.wantSkiff {
			t.Errorf("SkiffContainerName(%q) = %q, want %q", tt.taskID, got, tt.wantSkiff)
		}
		if got := GateContainerName(tt.taskID); got != tt.wantGate {
			t.Errorf("GateContainerName(%q) = %q, want %q", tt.taskID, got, tt.wantGate)
		}
	}
}

func TestRunTask_CommandConstruction(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:      "task-1",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Env:         map[string]string{"TASK_ID": "task-1"},
		GateEnv:     map[string]string{"GATE_SCOPE": "read"},
		Network:     "test-internal",
		ExternalNet: "test-external",
	}

	handle, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}
	if handle.ID != "task-1" {
		t.Errorf("handle.ID = %q, want %q", handle.ID, "task-1")
	}
	if handle.PodName != "skiff-task-1" {
		t.Errorf("handle.PodName = %q, want %q", handle.PodName, "skiff-task-1")
	}

	if len(*calls) < 2 {
		t.Fatalf("expected at least 2 podman calls, got %d", len(*calls))
	}

	// First call: gate sidecar — should be on BOTH internal and external networks.
	gateCall := (*calls)[0]
	gateArgs := strings.Join(gateCall, " ")
	if !strings.Contains(gateArgs, "--name gate-task-1") {
		t.Errorf("gate call missing --name gate-task-1: %s", gateArgs)
	}
	if !strings.Contains(gateArgs, "--network test-internal,test-external") {
		t.Errorf("gate call missing dual network (test-internal,test-external): %s", gateArgs)
	}
	if !strings.Contains(gateArgs, "quay.io/alcove/gate:latest") {
		t.Errorf("gate call missing gate image: %s", gateArgs)
	}
	if !strings.Contains(gateArgs, "GATE_SCOPE=read") {
		t.Errorf("gate call missing GATE_SCOPE env: %s", gateArgs)
	}

	// Second call: skiff container — should be on internal network ONLY.
	skiffCall := (*calls)[1]
	skiffArgs := strings.Join(skiffCall, " ")
	if !strings.Contains(skiffArgs, "--name skiff-task-1") {
		t.Errorf("skiff call missing --name skiff-task-1: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "--network test-internal") {
		t.Errorf("skiff call missing --network test-internal: %s", skiffArgs)
	}
	// Skiff must NOT be on the external network.
	if strings.Contains(skiffArgs, "test-external") {
		t.Errorf("skiff call must NOT include external network: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "quay.io/alcove/skiff:latest") {
		t.Errorf("skiff call missing skiff image: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "TASK_ID=task-1") {
		t.Errorf("skiff call missing TASK_ID env: %s", skiffArgs)
	}
	// Verify proxy env vars are injected.
	if !strings.Contains(skiffArgs, "HTTP_PROXY=http://gate-task-1:8443") {
		t.Errorf("skiff call missing HTTP_PROXY: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "HTTPS_PROXY=http://gate-task-1:8443") {
		t.Errorf("skiff call missing HTTPS_PROXY: %s", skiffArgs)
	}
}

func TestRunTask_DefaultNetwork(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "ok\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:    "task-2",
		Image:     "skiff:latest",
		GateImage: "gate:latest",
		// Network and ExternalNet intentionally omitted to test defaults.
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// Gate (first call) should use both default networks.
	gateArgs := strings.Join((*calls)[0], " ")
	if !strings.Contains(gateArgs, "--network alcove-internal,alcove-external") {
		t.Errorf("gate call missing default dual network: %s", gateArgs)
	}

	// Skiff (second call) should use only the internal default network.
	skiffArgs := strings.Join((*calls)[1], " ")
	if !strings.Contains(skiffArgs, "--network alcove-internal") {
		t.Errorf("skiff call missing default internal network: %s", skiffArgs)
	}
	if strings.Contains(skiffArgs, "alcove-external") {
		t.Errorf("skiff call must NOT include external network: %s", skiffArgs)
	}
}

func TestCancelTask_CommandConstruction(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	handle := TaskHandle{ID: "task-1", PodName: "skiff-task-1"}
	err := p.CancelTask(context.Background(), handle)
	if err != nil {
		t.Fatalf("CancelTask() error: %v", err)
	}

	// Should have 9 calls: stop skiff, rm skiff, stop gate, rm gate,
	// stop mcp, rm mcp, stop dev, rm dev, volume rm.
	if len(*calls) != 9 {
		t.Fatalf("expected 9 podman calls, got %d", len(*calls))
	}

	// Verify stop calls include --time 10.
	stopSkiff := strings.Join((*calls)[0], " ")
	if !strings.Contains(stopSkiff, "stop --time 10 skiff-task-1") {
		t.Errorf("expected stop skiff call, got: %s", stopSkiff)
	}
	rmSkiff := strings.Join((*calls)[1], " ")
	if !strings.Contains(rmSkiff, "rm -f skiff-task-1") {
		t.Errorf("expected rm skiff call, got: %s", rmSkiff)
	}
	stopGate := strings.Join((*calls)[2], " ")
	if !strings.Contains(stopGate, "stop --time 10 gate-task-1") {
		t.Errorf("expected stop gate call, got: %s", stopGate)
	}
	rmGate := strings.Join((*calls)[3], " ")
	if !strings.Contains(rmGate, "rm -f gate-task-1") {
		t.Errorf("expected rm gate call, got: %s", rmGate)
	}
	stopMCP := strings.Join((*calls)[4], " ")
	if !strings.Contains(stopMCP, "stop --time 10 mcp-task-1") {
		t.Errorf("expected stop mcp call, got: %s", stopMCP)
	}
	rmMCP := strings.Join((*calls)[5], " ")
	if !strings.Contains(rmMCP, "rm -f mcp-task-1") {
		t.Errorf("expected rm mcp call, got: %s", rmMCP)
	}
	stopDev := strings.Join((*calls)[6], " ")
	if !strings.Contains(stopDev, "stop --time 10 dev-task-1") {
		t.Errorf("expected stop dev call, got: %s", stopDev)
	}
	rmDev := strings.Join((*calls)[7], " ")
	if !strings.Contains(rmDev, "rm -f dev-task-1") {
		t.Errorf("expected rm dev call, got: %s", rmDev)
	}
	volRm := strings.Join((*calls)[8], " ")
	if !strings.Contains(volRm, "volume rm workspace-task-1") {
		t.Errorf("expected volume rm call, got: %s", volRm)
	}
}

func TestTaskStatus_Running(t *testing.T) {
	inspectJSON := mustMarshal(t, []podmanInspect{
		{State: podmanContainerState{Status: "running", Running: true}},
	})
	execFn, _ := fakeExecCommand(t, string(inspectJSON), 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	status, err := p.TaskStatus(context.Background(), TaskHandle{ID: "task-1"})
	if err != nil {
		t.Fatalf("TaskStatus() error: %v", err)
	}
	if status != "running" {
		t.Errorf("status = %q, want %q", status, "running")
	}
}

func TestTaskStatus_Exited(t *testing.T) {
	inspectJSON := mustMarshal(t, []podmanInspect{
		{State: podmanContainerState{Status: "exited", ExitCode: 0}},
	})
	execFn, _ := fakeExecCommand(t, string(inspectJSON), 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	status, err := p.TaskStatus(context.Background(), TaskHandle{ID: "task-1"})
	if err != nil {
		t.Fatalf("TaskStatus() error: %v", err)
	}
	if status != "exited" {
		t.Errorf("status = %q, want %q", status, "exited")
	}
}

func TestTaskStatus_NotFound(t *testing.T) {
	// When inspect fails (container doesn't exist), return "not_found".
	execFn, _ := fakeExecCommand(t, "", 1)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	status, err := p.TaskStatus(context.Background(), TaskHandle{ID: "nonexistent"})
	if err != nil {
		t.Fatalf("TaskStatus() error: %v", err)
	}
	if status != "not_found" {
		t.Errorf("status = %q, want %q", status, "not_found")
	}
}

func TestEnsureService_AlreadyRunning(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{
		{Names: []string{"hail"}, State: "running"},
	})
	execFn, calls := fakeExecCommand(t, string(psJSON), 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := ServiceSpec{
		Name:  "hail",
		Image: "nats:latest",
	}
	err := p.EnsureService(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureService() error: %v", err)
	}

	// Only the ps check should be called, not run.
	if len(*calls) != 1 {
		t.Errorf("expected 1 call (ps check only), got %d", len(*calls))
	}
	firstCall := strings.Join((*calls)[0], " ")
	if !strings.Contains(firstCall, "ps") {
		t.Errorf("expected ps call, got: %s", firstCall)
	}
}

func TestEnsureService_NotRunning(t *testing.T) {
	responses := []fakeResponse{
		{stdout: "[]", exitCode: 0},   // ps returns empty
		{stdout: "cid\n", exitCode: 0}, // run succeeds
	}
	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := ServiceSpec{
		Name:    "ledger",
		Image:   "postgres:16",
		Network: "alcove-dev",
		Env:     map[string]string{"POSTGRES_PASSWORD": "dev"},
		Ports:   map[int]int{5432: 5432},
		Volumes: map[string]string{"ledger-data": "/var/lib/postgresql/data"},
	}
	err := p.EnsureService(context.Background(), spec)
	if err != nil {
		t.Fatalf("EnsureService() error: %v", err)
	}

	if len(*calls) != 2 {
		t.Fatalf("expected 2 calls (ps + run), got %d", len(*calls))
	}

	runCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(runCall, "--name ledger") {
		t.Errorf("run call missing --name ledger: %s", runCall)
	}
	if !strings.Contains(runCall, "--network alcove-dev") {
		t.Errorf("run call missing --network: %s", runCall)
	}
	if !strings.Contains(runCall, "POSTGRES_PASSWORD=dev") {
		t.Errorf("run call missing env var: %s", runCall)
	}
	if !strings.Contains(runCall, "postgres:16") {
		t.Errorf("run call missing image: %s", runCall)
	}
}

func TestStopService_CommandConstruction(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	err := p.StopService(context.Background(), "hail")
	if err != nil {
		t.Fatalf("StopService() error: %v", err)
	}

	if len(*calls) != 2 {
		t.Fatalf("expected 2 calls (stop + rm), got %d", len(*calls))
	}
	stopCall := strings.Join((*calls)[0], " ")
	if !strings.Contains(stopCall, "stop --time 10 hail") {
		t.Errorf("expected stop call, got: %s", stopCall)
	}
	rmCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(rmCall, "rm -f hail") {
		t.Errorf("expected rm call, got: %s", rmCall)
	}
}

func TestCreateVolume_CommandConstruction(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "ledger-data\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	name, err := p.CreateVolume(context.Background(), "ledger-data")
	if err != nil {
		t.Fatalf("CreateVolume() error: %v", err)
	}
	if name != "ledger-data" {
		t.Errorf("CreateVolume() = %q, want %q", name, "ledger-data")
	}

	if len(*calls) != 1 {
		t.Fatalf("expected 1 call, got %d", len(*calls))
	}
	call := strings.Join((*calls)[0], " ")
	if !strings.Contains(call, "volume create ledger-data") {
		t.Errorf("expected volume create call, got: %s", call)
	}
}

func TestInfo_ParsesVersion(t *testing.T) {
	versionJSON := `{"Client":{"Version":"4.9.3"}}`
	execFn, _ := fakeExecCommand(t, versionJSON, 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	info, err := p.Info(context.Background())
	if err != nil {
		t.Fatalf("Info() error: %v", err)
	}
	if info.Type != "podman" {
		t.Errorf("info.Type = %q, want %q", info.Type, "podman")
	}
	if info.Version != "4.9.3" {
		t.Errorf("info.Version = %q, want %q", info.Version, "4.9.3")
	}
}

func TestRunTask_ProxyEnvNotOverridden(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "ok\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:    "task-3",
		Image:     "skiff:latest",
		GateImage: "gate:latest",
		Env: map[string]string{
			"HTTP_PROXY":  "http://custom-proxy:9999",
			"HTTPS_PROXY": "http://custom-proxy:9999",
		},
		Network:     "test-net",
		ExternalNet: "test-ext",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// The skiff call (second call) should use the custom proxy, not the default.
	skiffCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(skiffCall, "HTTP_PROXY=http://custom-proxy:9999") {
		t.Errorf("custom HTTP_PROXY was overridden: %s", skiffCall)
	}
}

func TestEnsureNetworks_CreatesInternalAndExternal(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "net-id\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	err := p.EnsureNetworks(context.Background(), "my-internal", "my-external")
	if err != nil {
		t.Fatalf("EnsureNetworks() error: %v", err)
	}

	if len(*calls) != 2 {
		t.Fatalf("expected 2 calls, got %d", len(*calls))
	}

	// First call: create internal network with --internal flag.
	internalCall := strings.Join((*calls)[0], " ")
	if !strings.Contains(internalCall, "network create --internal my-internal") {
		t.Errorf("expected internal network create, got: %s", internalCall)
	}

	// Second call: create external network without --internal flag.
	externalCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(externalCall, "network create my-external") {
		t.Errorf("expected external network create, got: %s", externalCall)
	}
	if strings.Contains(externalCall, "--internal") {
		t.Errorf("external network must NOT have --internal flag: %s", externalCall)
	}
}

func TestEnsureNetworks_DefaultNames(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "net-id\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	err := p.EnsureNetworks(context.Background(), "", "")
	if err != nil {
		t.Fatalf("EnsureNetworks() error: %v", err)
	}

	internalCall := strings.Join((*calls)[0], " ")
	if !strings.Contains(internalCall, "network create --internal alcove-internal") {
		t.Errorf("expected default internal name, got: %s", internalCall)
	}
	externalCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(externalCall, "network create alcove-external") {
		t.Errorf("expected default external name, got: %s", externalCall)
	}
}

func TestRunTask_DirectOutbound(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:         "task-do",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Env:            map[string]string{"TASK_ID": "task-do"},
		GateEnv:        map[string]string{"GATE_SCOPE": "read"},
		Network:        "test-internal",
		ExternalNet:    "test-external",
		DirectOutbound: true,
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	if len(*calls) < 2 {
		t.Fatalf("expected at least 2 podman calls, got %d", len(*calls))
	}

	// Skiff (second call) should be on BOTH internal and external networks.
	skiffArgs := strings.Join((*calls)[1], " ")
	if !strings.Contains(skiffArgs, "--network test-internal,test-external") {
		t.Errorf("skiff call should include both networks when DirectOutbound=true: %s", skiffArgs)
	}
	// HTTP_PROXY and HTTPS_PROXY must NOT be set.
	if strings.Contains(skiffArgs, "HTTP_PROXY=") {
		t.Errorf("skiff call must NOT include HTTP_PROXY when DirectOutbound=true: %s", skiffArgs)
	}
	if strings.Contains(skiffArgs, "HTTPS_PROXY=") {
		t.Errorf("skiff call must NOT include HTTPS_PROXY when DirectOutbound=true: %s", skiffArgs)
	}
}

func TestRunTask_NoDirectOutbound(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:         "task-ndo",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Env:            map[string]string{"TASK_ID": "task-ndo"},
		GateEnv:        map[string]string{"GATE_SCOPE": "read"},
		Network:        "test-internal",
		ExternalNet:    "test-external",
		DirectOutbound: false,
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	if len(*calls) < 2 {
		t.Fatalf("expected at least 2 podman calls, got %d", len(*calls))
	}

	// Skiff (second call) should be on internal network ONLY.
	skiffArgs := strings.Join((*calls)[1], " ")
	if !strings.Contains(skiffArgs, "--network test-internal") {
		t.Errorf("skiff call should include internal network: %s", skiffArgs)
	}
	if strings.Contains(skiffArgs, "test-external") {
		t.Errorf("skiff call must NOT include external network when DirectOutbound=false: %s", skiffArgs)
	}
	// HTTP_PROXY and HTTPS_PROXY must be set.
	if !strings.Contains(skiffArgs, "HTTP_PROXY=http://gate-task-ndo:8443") {
		t.Errorf("skiff call missing HTTP_PROXY when DirectOutbound=false: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "HTTPS_PROXY=http://gate-task-ndo:8443") {
		t.Errorf("skiff call missing HTTPS_PROXY when DirectOutbound=false: %s", skiffArgs)
	}
}

func TestCleanupOrphanedContainers_RemovesOrphans(t *testing.T) {
	// Simulate: two gate containers exist, but only one has a running skiff.
	// gate-abc has no running skiff (inspect fails) → should be removed.
	// gate-xyz has a running skiff → should NOT be removed.

	psJSON := mustMarshal(t, []podmanPsEntry{
		{Names: []string{"gate-abc"}, State: "running"},
		{Names: []string{"gate-xyz"}, State: "running"},
	})

	// Skiff inspect for "abc" → fails (exit code 1, not found).
	// Skiff inspect for "xyz" → running.
	inspectRunning := mustMarshal(t, []podmanInspect{
		{State: podmanContainerState{Status: "running", Running: true}},
	})
	// gate-abc was created an hour ago, so it is past the grace period
	// and must be removed.
	createdOld := mustMarshal(t, []podmanInspect{
		{Created: time.Now().Add(-1 * time.Hour).Format(time.RFC3339)},
	})

	responses := []fakeResponse{
		{stdout: string(psJSON), exitCode: 0},    // ps -a --filter name=^gate-
		{stdout: "", exitCode: 1},                 // container exists skiff-abc → gone
		{stdout: string(createdOld), exitCode: 0}, // inspect gate-abc → created an hour ago
		{stdout: "", exitCode: 0},                 // stop gate-abc
		{stdout: "", exitCode: 0},                 // rm -f gate-abc
		{stdout: "", exitCode: 0},                 // container exists skiff-xyz → yes
		{stdout: string(inspectRunning), exitCode: 0}, // inspect skiff-xyz → running
	}

	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 1 {
		t.Errorf("cleaned = %d, want 1", cleaned)
	}

	// Verify the ps call was made with the correct filter.
	psCall := strings.Join((*calls)[0], " ")
	if !strings.Contains(psCall, "ps -a --filter name=^gate-") {
		t.Errorf("expected ps call with gate- filter, got: %s", psCall)
	}

	// Verify stop/rm were called for gate-abc.
	stopCall := strings.Join((*calls)[3], " ")
	if !strings.Contains(stopCall, "stop") || !strings.Contains(stopCall, "gate-abc") {
		t.Errorf("expected stop gate-abc, got: %s", stopCall)
	}
	rmCall := strings.Join((*calls)[4], " ")
	if !strings.Contains(rmCall, "rm -f gate-abc") {
		t.Errorf("expected rm -f gate-abc, got: %s", rmCall)
	}

	// Verify inspect was called for skiff-xyz (the running one).
	inspectXyz := strings.Join((*calls)[6], " ")
	if !strings.Contains(inspectXyz, "inspect") || !strings.Contains(inspectXyz, "skiff-xyz") {
		t.Errorf("expected inspect skiff-xyz, got: %s", inspectXyz)
	}
}

func TestCleanupOrphanedContainers_SkipsRunningSkiff(t *testing.T) {
	// All gate containers have running skiff partners → nothing should be cleaned.
	psJSON := mustMarshal(t, []podmanPsEntry{
		{Names: []string{"gate-task1"}, State: "running"},
	})
	inspectRunning := mustMarshal(t, []podmanInspect{
		{State: podmanContainerState{Status: "running", Running: true}},
	})

	responses := []fakeResponse{
		{stdout: string(psJSON), exitCode: 0},          // ps
		{stdout: "", exitCode: 0},                      // container exists skiff-task1 → yes
		{stdout: string(inspectRunning), exitCode: 0},  // inspect skiff-task1 → running
	}

	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (skiff is still running)", cleaned)
	}

	// Should only have 3 calls: ps + exists + inspect. No stop/rm.
	if len(*calls) != 3 {
		t.Errorf("expected 3 calls (ps + exists + inspect), got %d", len(*calls))
	}
}

func TestCleanupOrphanedContainers_EmptyList(t *testing.T) {
	// No gate containers exist.
	execFn, calls := fakeExecCommand(t, "[]", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0", cleaned)
	}

	// Only the ps call should be made.
	if len(*calls) != 1 {
		t.Errorf("expected 1 call (ps only), got %d", len(*calls))
	}
}

func TestDevContainerName(t *testing.T) {
	tests := []struct {
		taskID        string
		wantDev       string
		wantWorkspace string
	}{
		{"abc123", "dev-abc123", "workspace-abc123"},
		{"task-uuid-1234", "dev-task-uuid-1234", "workspace-task-uuid-1234"},
		{"", "dev-", "workspace-"},
	}

	for _, tt := range tests {
		if got := DevContainerName(tt.taskID); got != tt.wantDev {
			t.Errorf("DevContainerName(%q) = %q, want %q", tt.taskID, got, tt.wantDev)
		}
		if got := WorkspaceVolumeName(tt.taskID); got != tt.wantWorkspace {
			t.Errorf("WorkspaceVolumeName(%q) = %q, want %q", tt.taskID, got, tt.wantWorkspace)
		}
	}
}

func TestRunTask_WithDevContainer(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:            "task-dc",
		Image:             "quay.io/alcove/skiff:latest",
		GateImage:         "quay.io/alcove/gate:latest",
		Env:               map[string]string{"TASK_ID": "task-dc"},
		GateEnv:           map[string]string{"GATE_SCOPE": "read"},
		Network:           "test-internal",
		ExternalNet:       "test-external",
		DevContainerImage: "quay.io/myorg/devenv:latest",
		DevContainerEnv:   map[string]string{"SHIM_TOKEN": "tok123"},
	}

	handle, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}
	if handle.ID != "task-dc" {
		t.Errorf("handle.ID = %q, want %q", handle.ID, "task-dc")
	}

	// Expect 4 calls: gate start, volume create, dev container start, skiff start.
	if len(*calls) != 5 {
		t.Fatalf("expected 5 podman calls, got %d", len(*calls))
	}

	// Call 0: gate start.
	gateArgs := strings.Join((*calls)[0], " ")
	if !strings.Contains(gateArgs, "--name gate-task-dc") {
		t.Errorf("gate call missing --name gate-task-dc: %s", gateArgs)
	}

	// Call 1: volume create.
	volArgs := strings.Join((*calls)[1], " ")
	if !strings.Contains(volArgs, "volume create workspace-task-dc") {
		t.Errorf("expected volume create, got: %s", volArgs)
	}

	// Call 2: dev container start — shim is baked into the image, no injection needed.
	devArgs := strings.Join((*calls)[2], " ")
	if !strings.Contains(devArgs, "--name dev-task-dc") {
		t.Errorf("dev call missing --name dev-task-dc: %s", devArgs)
	}
	if !strings.Contains(devArgs, "--network test-internal") {
		t.Errorf("dev call missing internal network: %s", devArgs)
	}
	if strings.Contains(devArgs, "test-external") {
		t.Errorf("dev call must NOT include external network: %s", devArgs)
	}
	if !strings.Contains(devArgs, "workspace-task-dc:/workspace") {
		t.Errorf("dev call missing workspace volume: %s", devArgs)
	}
	if !strings.Contains(devArgs, "SHIM_TOKEN=tok123") {
		t.Errorf("dev call missing SHIM_TOKEN env: %s", devArgs)
	}
	if !strings.Contains(devArgs, "quay.io/myorg/devenv:latest") {
		t.Errorf("dev call missing dev container image: %s", devArgs)
	}

	// Call 3: chmod workspace for UID 1001 writability.
	chmodArgs := strings.Join((*calls)[3], " ")
	if !strings.Contains(chmodArgs, "exec dev-task-dc chmod 777 /workspace") {
		t.Errorf("expected chmod on workspace, got: %s", chmodArgs)
	}

	// Call 4: skiff start — should include workspace volume and NO_PROXY with dev container.
	skiffArgs := strings.Join((*calls)[4], " ")
	if !strings.Contains(skiffArgs, "--name skiff-task-dc") {
		t.Errorf("skiff call missing --name skiff-task-dc: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "workspace-task-dc:/workspace") {
		t.Errorf("skiff call missing workspace volume mount: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "dev-task-dc") {
		t.Errorf("skiff NO_PROXY should include dev container name: %s", skiffArgs)
	}
}

func TestRunTask_WithoutDevContainer(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:    "task-nodc",
		Image:     "quay.io/alcove/skiff:latest",
		GateImage: "quay.io/alcove/gate:latest",
		Env:       map[string]string{"TASK_ID": "task-nodc"},
		GateEnv:   map[string]string{"GATE_SCOPE": "read"},
		Network:   "test-internal",
		ExternalNet: "test-external",
		// DevContainerImage intentionally omitted.
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// Expect 2 calls: gate start, skiff start. No volume or dev container.
	if len(*calls) != 2 {
		t.Fatalf("expected 2 podman calls, got %d", len(*calls))
	}

	// Verify no volume or dev container calls.
	for i, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "volume create") {
			t.Errorf("call %d unexpectedly creates a volume: %s", i, args)
		}
		if strings.Contains(args, "--name dev-") {
			t.Errorf("call %d unexpectedly starts a dev container: %s", i, args)
		}
	}

	// Skiff should NOT have workspace volume mount.
	skiffArgs := strings.Join((*calls)[1], " ")
	if strings.Contains(skiffArgs, "/workspace") {
		t.Errorf("skiff call should NOT have workspace volume when no dev container: %s", skiffArgs)
	}
}

func TestCancelTask_WithDevContainer(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	handle := TaskHandle{ID: "task-dc", PodName: "skiff-task-dc"}
	err := p.CancelTask(context.Background(), handle)
	if err != nil {
		t.Fatalf("CancelTask() error: %v", err)
	}

	// Should have 9 calls: stop/rm skiff, stop/rm gate, stop/rm mcp, stop/rm dev, volume rm.
	if len(*calls) != 9 {
		t.Fatalf("expected 9 podman calls, got %d", len(*calls))
	}

	// Verify MCP container cleanup calls (indices 4-5).
	stopMCP := strings.Join((*calls)[4], " ")
	if !strings.Contains(stopMCP, "stop --time 10 mcp-task-dc") {
		t.Errorf("expected stop mcp call, got: %s", stopMCP)
	}
	rmMCP := strings.Join((*calls)[5], " ")
	if !strings.Contains(rmMCP, "rm -f mcp-task-dc") {
		t.Errorf("expected rm mcp call, got: %s", rmMCP)
	}

	// Verify dev container cleanup calls (indices 6-7).
	stopDev := strings.Join((*calls)[6], " ")
	if !strings.Contains(stopDev, "stop --time 10 dev-task-dc") {
		t.Errorf("expected stop dev call, got: %s", stopDev)
	}
	rmDev := strings.Join((*calls)[7], " ")
	if !strings.Contains(rmDev, "rm -f dev-task-dc") {
		t.Errorf("expected rm dev call, got: %s", rmDev)
	}
	volRm := strings.Join((*calls)[8], " ")
	if !strings.Contains(volRm, "volume rm workspace-task-dc") {
		t.Errorf("expected volume rm call, got: %s", volRm)
	}
}

func TestRunTask_WithDevContainerExternalNetwork(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:                    "task-dcext",
		Image:                     "quay.io/alcove/skiff:latest",
		GateImage:                 "quay.io/alcove/gate:latest",
		Env:                       map[string]string{"TASK_ID": "task-dcext"},
		GateEnv:                   map[string]string{"GATE_SCOPE": "read"},
		Network:                   "test-internal",
		ExternalNet:               "test-external",
		DevContainerImage:         "docker.io/library/golang:1.25",
		DevContainerEnv:           map[string]string{"SHIM_TOKEN": "tok456"},
		DevContainerNetworkAccess: "external",
	}

	handle, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}
	if handle.ID != "task-dcext" {
		t.Errorf("handle.ID = %q, want %q", handle.ID, "task-dcext")
	}

	// Expect 4 calls: gate start, volume create, dev container start, skiff start.
	if len(*calls) != 5 {
		t.Fatalf("expected 5 podman calls, got %d", len(*calls))
	}

	// Call 2: dev container start — should include BOTH internal and external networks.
	devArgs := strings.Join((*calls)[2], " ")
	if !strings.Contains(devArgs, "--name dev-task-dcext") {
		t.Errorf("dev call missing --name dev-task-dcext: %s", devArgs)
	}
	if !strings.Contains(devArgs, "--network test-internal,test-external") {
		t.Errorf("dev call should include both networks when DevContainerNetworkAccess=external: %s", devArgs)
	}
}

func TestRunTask_WithDevContainerInternalNetwork(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:                    "task-dcint",
		Image:                     "quay.io/alcove/skiff:latest",
		GateImage:                 "quay.io/alcove/gate:latest",
		Env:                       map[string]string{"TASK_ID": "task-dcint"},
		GateEnv:                   map[string]string{"GATE_SCOPE": "read"},
		Network:                   "test-internal",
		ExternalNet:               "test-external",
		DevContainerImage:         "docker.io/library/golang:1.25",
		DevContainerEnv:           map[string]string{"SHIM_TOKEN": "tok789"},
		DevContainerNetworkAccess: "internal",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// Expect 4 calls: gate start, volume create, dev container start, skiff start.
	if len(*calls) != 5 {
		t.Fatalf("expected 5 podman calls, got %d", len(*calls))
	}

	// Call 2: dev container start — should include ONLY internal network.
	devArgs := strings.Join((*calls)[2], " ")
	if !strings.Contains(devArgs, "--network test-internal") {
		t.Errorf("dev call missing internal network: %s", devArgs)
	}
	if strings.Contains(devArgs, "test-external") {
		t.Errorf("dev call must NOT include external network when DevContainerNetworkAccess=internal: %s", devArgs)
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

// fakeDial is a dial function that always succeeds (used to simulate MCP ready).
func fakeDial(network, addr string, timeout time.Duration) error {
	return nil
}

// failDial is a dial function that always fails (used to simulate MCP not ready).
func failDial(network, addr string, timeout time.Duration) error {
	return fmt.Errorf("connection refused")
}

func TestMCPContainerName(t *testing.T) {
	tests := []struct {
		taskID string
		want   string
	}{
		{"abc123", "mcp-abc123"},
		{"task-uuid-1234", "mcp-task-uuid-1234"},
		{"", "mcp-"},
	}
	for _, tt := range tests {
		if got := MCPContainerName(tt.taskID); got != tt.want {
			t.Errorf("MCPContainerName(%q) = %q, want %q", tt.taskID, got, tt.want)
		}
	}
}

func TestRunTask_WithMCPServer(t *testing.T) {
	// Simulate gate start success, MCP start success, skiff start success.
	// MCP readiness is stubbed via fakeDial (instant success).
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              fakeDial,
		mcpReadinessTimeout: 100 * time.Millisecond,
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:      "task-mcp",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Env:         map[string]string{"TASK_ID": "task-mcp", "MCP_SERVER_URL": "http://mcp-task-mcp:3000"},
		GateEnv:     map[string]string{"GATE_SCOPE": "read"},
		Network:     "test-internal",
		ExternalNet: "test-external",
		MCPServerImage: "quay.io/mcp/server:latest",
		MCPServerEnv:   map[string]string{"MCP_CONFIG": "value"},
		MCPServerName:  "my-mcp",
	}

	handle, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}
	if handle.ID != "task-mcp" {
		t.Errorf("handle.ID = %q, want %q", handle.ID, "task-mcp")
	}

	// Expect 3 calls: gate start, MCP start, skiff start.
	if len(*calls) != 3 {
		t.Fatalf("expected 3 podman calls (gate + MCP + skiff), got %d\ncalls: %v", len(*calls), *calls)
	}

	// Call 0: gate start — dual network.
	gateArgs := strings.Join((*calls)[0], " ")
	if !strings.Contains(gateArgs, "--name gate-task-mcp") {
		t.Errorf("gate call missing --name gate-task-mcp: %s", gateArgs)
	}
	if !strings.Contains(gateArgs, "--network test-internal,test-external") {
		t.Errorf("gate call missing dual network: %s", gateArgs)
	}

	// Call 1: MCP start — internal network ONLY (no external access).
	mcpArgs := strings.Join((*calls)[1], " ")
	if !strings.Contains(mcpArgs, "--name mcp-task-mcp") {
		t.Errorf("MCP call missing --name mcp-task-mcp: %s", mcpArgs)
	}
	if !strings.Contains(mcpArgs, "--network test-internal") {
		t.Errorf("MCP call missing internal network: %s", mcpArgs)
	}
	if strings.Contains(mcpArgs, "test-external") {
		t.Errorf("MCP call must NOT include external network: %s", mcpArgs)
	}
	if !strings.Contains(mcpArgs, "quay.io/mcp/server:latest") {
		t.Errorf("MCP call missing MCP image: %s", mcpArgs)
	}
	if !strings.Contains(mcpArgs, "MCP_CONFIG=value") {
		t.Errorf("MCP call missing MCP_CONFIG env: %s", mcpArgs)
	}

	// Call 2: skiff start — should include MCP_SERVER_URL and MCP in NO_PROXY.
	skiffArgs := strings.Join((*calls)[2], " ")
	if !strings.Contains(skiffArgs, "--name skiff-task-mcp") {
		t.Errorf("skiff call missing --name skiff-task-mcp: %s", skiffArgs)
	}
	if !strings.Contains(skiffArgs, "MCP_SERVER_URL=http://mcp-task-mcp:3000") {
		t.Errorf("skiff call missing MCP_SERVER_URL: %s", skiffArgs)
	}
	// MCP container name should be in NO_PROXY so Skiff reaches it directly.
	if !strings.Contains(skiffArgs, "mcp-task-mcp") {
		t.Errorf("skiff NO_PROXY should include mcp container name: %s", skiffArgs)
	}
}

func TestRunTask_WithMCPServer_NoDevContainer(t *testing.T) {
	// MCP + no dev container: gate, MCP, skiff (3 calls, no volume create).
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              fakeDial,
		mcpReadinessTimeout: 100 * time.Millisecond,
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:         "task-mcp-nodc",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Network:        "test-internal",
		ExternalNet:    "test-external",
		MCPServerImage: "quay.io/mcp/server:latest",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// 3 calls: gate, MCP, skiff. No volume or dev container.
	if len(*calls) != 3 {
		t.Fatalf("expected 3 podman calls, got %d", len(*calls))
	}

	for _, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "volume create") {
			t.Errorf("unexpected volume create call: %s", args)
		}
		if strings.Contains(args, "--name dev-") {
			t.Errorf("unexpected dev container call: %s", args)
		}
	}
}

func TestRunTask_WithMCPServer_ReadinessTimeout_HardFail(t *testing.T) {
	// MCP readiness times out (failDial) and MCPFailureMode is "" (default = fail).
	// Expect: gate start, MCP start, MCP stop, MCP rm, gate stop, gate rm, then error.
	execFn, calls := fakeExecCommand(t, "", 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              failDial,
		mcpReadinessTimeout: 50 * time.Millisecond, // short timeout for fast test
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:         "task-mcp-fail",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Network:        "test-internal",
		ExternalNet:    "test-external",
		MCPServerImage: "quay.io/mcp/server:latest",
		MCPFailureMode: "", // default = fail hard
	}

	_, err := p.RunTask(context.Background(), spec)
	if err == nil {
		t.Fatal("RunTask() expected error when MCP readiness times out")
	}
	if !strings.Contains(err.Error(), "not ready") {
		t.Errorf("expected 'not ready' in error, got: %v", err)
	}

	// Verify gate was started then cleaned up.
	allArgs := make([]string, 0, len(*calls))
	for _, call := range *calls {
		allArgs = append(allArgs, strings.Join(call, " "))
	}
	allArgsStr := strings.Join(allArgs, "\n")
	if !strings.Contains(allArgsStr, "--name gate-task-mcp-fail") {
		t.Errorf("gate was not started: %s", allArgsStr)
	}
	if !strings.Contains(allArgsStr, "--name mcp-task-mcp-fail") {
		t.Errorf("MCP was not started: %s", allArgsStr)
	}
	// gate and MCP should be cleaned up.
	if !strings.Contains(allArgsStr, "stop --time 10 mcp-task-mcp-fail") {
		t.Errorf("MCP container not stopped on cleanup: %s", allArgsStr)
	}
	if !strings.Contains(allArgsStr, "stop --time 10 gate-task-mcp-fail") {
		t.Errorf("gate container not stopped on cleanup: %s", allArgsStr)
	}
	// Skiff must NOT have been started.
	if strings.Contains(allArgsStr, "--name skiff-task-mcp-fail") {
		t.Errorf("skiff must NOT be started when MCP readiness fails: %s", allArgsStr)
	}
}

func TestRunTask_WithMCPServer_FailureContinue(t *testing.T) {
	// MCP readiness times out but MCPFailureMode="continue".
	// Expect: gate start, MCP start, MCP stop (cleanup), skiff start WITHOUT MCP env vars.
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              failDial,
		mcpReadinessTimeout: 50 * time.Millisecond, // short timeout for fast test
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:      "task-mcp-cont",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Network:     "test-internal",
		ExternalNet: "test-external",
		Env: map[string]string{
			"MCP_SERVER_URL":  "http://mcp-task-mcp-cont:3000",
			"MCP_SERVER_NAME": "my-mcp",
			"MCP_TOOL_FILTER": `["tool1"]`,
			"TASK_ID":         "task-mcp-cont",
		},
		MCPServerImage: "quay.io/mcp/server:latest",
		MCPFailureMode: "continue",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() should succeed with MCPFailureMode=continue, got: %v", err)
	}

	// Find the skiff start call.
	var skiffArgs string
	for _, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "--name skiff-task-mcp-cont") {
			skiffArgs = args
			break
		}
	}
	if skiffArgs == "" {
		t.Fatal("skiff was not started")
	}

	// MCP env vars must NOT be passed to Skiff when MCP failed and mode=continue.
	if strings.Contains(skiffArgs, "MCP_SERVER_URL=") {
		t.Errorf("skiff must NOT receive MCP_SERVER_URL when MCPFailureMode=continue: %s", skiffArgs)
	}
	if strings.Contains(skiffArgs, "MCP_SERVER_NAME=") {
		t.Errorf("skiff must NOT receive MCP_SERVER_NAME when MCPFailureMode=continue: %s", skiffArgs)
	}
	if strings.Contains(skiffArgs, "MCP_TOOL_FILTER=") {
		t.Errorf("skiff must NOT receive MCP_TOOL_FILTER when MCPFailureMode=continue: %s", skiffArgs)
	}

	// TASK_ID should still be passed.
	if !strings.Contains(skiffArgs, "TASK_ID=task-mcp-cont") {
		t.Errorf("skiff missing non-MCP env vars: %s", skiffArgs)
	}

	// MCP container must have been cleaned up.
	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}
	if !strings.Contains(allArgsStr, "stop --time 10 mcp-task-mcp-cont") {
		t.Errorf("MCP container not cleaned up on continue mode: %s", allArgsStr)
	}
}

func TestRunTask_WithMCPServer_StartError_HardFail(t *testing.T) {
	// The MCP start call itself fails and MCPFailureMode is "" (default = fail).
	// Expect: gate start, MCP start (fails), MCP cleanup, gate cleanup, then error.
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: "container-id-123\n", exitCode: 0}, // gate start
		{stdout: "", exitCode: 1},                   // MCP start fails
		{stdout: "", exitCode: 0},                   // cleanup calls
	})
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
		dialFn:      fakeDial,
	}

	spec := TaskSpec{
		TaskID:         "task-mcp-startfail",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Network:        "test-internal",
		ExternalNet:    "test-external",
		MCPServerImage: "quay.io/mcp/server:latest",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err == nil {
		t.Fatal("RunTask() expected error when MCP start fails")
	}
	if !strings.Contains(err.Error(), "failed to start MCP server sidecar") {
		t.Errorf("expected 'failed to start MCP server sidecar' in error, got: %v", err)
	}

	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}
	// gate and MCP must be cleaned up.
	if !strings.Contains(allArgsStr, "stop --time 10 gate-task-mcp-startfail") {
		t.Errorf("gate container not cleaned up on MCP start failure: %s", allArgsStr)
	}
	// Skiff must NOT have been started.
	if strings.Contains(allArgsStr, "--name skiff-task-mcp-startfail") {
		t.Errorf("skiff must NOT be started when MCP start fails: %s", allArgsStr)
	}
}

func TestRunTask_WithMCPServer_StartError_FailureContinue(t *testing.T) {
	// The MCP start call fails but MCPFailureMode="continue": Skiff must still
	// start, without MCP env vars, and gate must keep running.
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: "container-id-123\n", exitCode: 0}, // gate start
		{stdout: "", exitCode: 1},                   // MCP start fails
		{stdout: "container-id-123\n", exitCode: 0}, // cleanup + skiff start
	})
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
		dialFn:      fakeDial,
	}

	spec := TaskSpec{
		TaskID:      "task-mcp-startcont",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Network:     "test-internal",
		ExternalNet: "test-external",
		Env: map[string]string{
			"MCP_SERVER_URL":  "http://mcp-task-mcp-startcont:3000",
			"MCP_SERVER_NAME": "my-mcp",
			"MCP_TOOL_FILTER": `["tool1"]`,
			"TASK_ID":         "task-mcp-startcont",
		},
		MCPServerImage: "quay.io/mcp/server:latest",
		MCPFailureMode: "continue",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() should succeed with MCPFailureMode=continue on start error, got: %v", err)
	}

	var skiffArgs string
	for _, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "--name skiff-task-mcp-startcont") {
			skiffArgs = args
			break
		}
	}
	if skiffArgs == "" {
		t.Fatal("skiff was not started")
	}
	for _, env := range []string{"MCP_SERVER_URL=", "MCP_SERVER_NAME=", "MCP_TOOL_FILTER="} {
		if strings.Contains(skiffArgs, env) {
			t.Errorf("skiff must NOT receive %s when MCP start fails with continue: %s", env, skiffArgs)
		}
	}
	if !strings.Contains(skiffArgs, "TASK_ID=task-mcp-startcont") {
		t.Errorf("skiff missing non-MCP env vars: %s", skiffArgs)
	}

	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}
	if strings.Contains(allArgsStr, "stop --time 10 gate-task-mcp-startcont") {
		t.Errorf("gate must NOT be cleaned up when MCP start fails with continue: %s", allArgsStr)
	}
}

func TestRunTask_WithMCPServer_ExitedBeforeReady_HardFail(t *testing.T) {
	// MCP readiness never succeeds (failDial) and inspect reports the container
	// exited. Default failure mode: task fails with the exited-before-ready error.
	execFn, calls := fakeExecCommand(t, `[{"State":{"Status":"exited"}}]`, 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              failDial,
		mcpReadinessTimeout: 50 * time.Millisecond,
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:         "task-mcp-exitfail",
		Image:          "quay.io/alcove/skiff:latest",
		GateImage:      "quay.io/alcove/gate:latest",
		Network:        "test-internal",
		ExternalNet:    "test-external",
		MCPServerImage: "quay.io/mcp/server:latest",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err == nil {
		t.Fatal("RunTask() expected error when MCP container exits before ready")
	}
	if !strings.Contains(err.Error(), "exited before becoming ready") {
		t.Errorf("expected 'exited before becoming ready' in error, got: %v", err)
	}

	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}
	if !strings.Contains(allArgsStr, "stop --time 10 gate-task-mcp-exitfail") {
		t.Errorf("gate container not cleaned up: %s", allArgsStr)
	}
	if strings.Contains(allArgsStr, "--name skiff-task-mcp-exitfail") {
		t.Errorf("skiff must NOT be started when MCP exits before ready: %s", allArgsStr)
	}
}

func TestRunTask_WithMCPServer_ExitedBeforeReady_FailureContinue(t *testing.T) {
	// Same exited-before-ready failure, but MCPFailureMode="continue": Skiff
	// starts without MCP env vars and gate keeps running.
	execFn, calls := fakeExecCommand(t, `[{"State":{"Status":"exited"}}]`, 0)
	p := &PodmanRuntime{
		PodmanBin:           "podman",
		execCommand:         execFn,
		dialFn:              failDial,
		mcpReadinessTimeout: 50 * time.Millisecond,
		mcpRetryInterval:    10 * time.Millisecond,
	}

	spec := TaskSpec{
		TaskID:      "task-mcp-exitcont",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Network:     "test-internal",
		ExternalNet: "test-external",
		Env: map[string]string{
			"MCP_SERVER_URL":  "http://mcp-task-mcp-exitcont:3000",
			"MCP_SERVER_NAME": "my-mcp",
			"MCP_TOOL_FILTER": `["tool1"]`,
			"TASK_ID":         "task-mcp-exitcont",
		},
		MCPServerImage: "quay.io/mcp/server:latest",
		MCPFailureMode: "continue",
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() should succeed with MCPFailureMode=continue on exited-before-ready, got: %v", err)
	}

	var skiffArgs string
	for _, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "--name skiff-task-mcp-exitcont") {
			skiffArgs = args
			break
		}
	}
	if skiffArgs == "" {
		t.Fatal("skiff was not started")
	}
	for _, env := range []string{"MCP_SERVER_URL=", "MCP_SERVER_NAME=", "MCP_TOOL_FILTER="} {
		if strings.Contains(skiffArgs, env) {
			t.Errorf("skiff must NOT receive %s when MCP exits before ready with continue: %s", env, skiffArgs)
		}
	}

	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}
	if strings.Contains(allArgsStr, "stop --time 10 gate-task-mcp-exitcont") {
		t.Errorf("gate must NOT be cleaned up when MCP exits before ready with continue: %s", allArgsStr)
	}
}

func TestCancelTask_WithMCPServer(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	handle := TaskHandle{ID: "task-mcp-cancel", PodName: "skiff-task-mcp-cancel"}
	err := p.CancelTask(context.Background(), handle)
	if err != nil {
		t.Fatalf("CancelTask() error: %v", err)
	}

	// Should have 9 calls: stop/rm skiff, stop/rm gate, stop/rm mcp, stop/rm dev, volume rm.
	if len(*calls) != 9 {
		t.Fatalf("expected 9 podman calls, got %d\ncalls: %v", len(*calls), *calls)
	}

	allArgsStr := ""
	for _, call := range *calls {
		allArgsStr += strings.Join(call, " ") + "\n"
	}

	// Verify MCP container cleanup calls.
	if !strings.Contains(allArgsStr, "stop --time 10 mcp-task-mcp-cancel") {
		t.Errorf("expected stop mcp call: %s", allArgsStr)
	}
	if !strings.Contains(allArgsStr, "rm -f mcp-task-mcp-cancel") {
		t.Errorf("expected rm mcp call: %s", allArgsStr)
	}
}

func TestWaitForTCPReady_Success(t *testing.T) {
	// Should return nil when dialFn succeeds immediately.
	err := waitForTCPReady(context.Background(), "localhost:3000", 100*time.Millisecond, 10*time.Millisecond, fakeDial)
	if err != nil {
		t.Errorf("waitForTCPReady() with success dial: got error %v", err)
	}
}

func TestWaitForTCPReady_Timeout(t *testing.T) {
	// Should return error when dialFn always fails within the timeout.
	err := waitForTCPReady(context.Background(), "localhost:3000", 50*time.Millisecond, 10*time.Millisecond, failDial)
	if err == nil {
		t.Error("waitForTCPReady() with fail dial: expected error, got nil")
	}
}

func TestRunTask_NoMCPServer_Unaffected(t *testing.T) {
	// Verify non-MCP sessions are completely unaffected.
	execFn, calls := fakeExecCommand(t, "container-id-123\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:      "task-nomcp",
		Image:       "quay.io/alcove/skiff:latest",
		GateImage:   "quay.io/alcove/gate:latest",
		Env:         map[string]string{"TASK_ID": "task-nomcp"},
		Network:     "test-internal",
		ExternalNet: "test-external",
		// MCPServerImage intentionally NOT set.
	}

	_, err := p.RunTask(context.Background(), spec)
	if err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	// Expect exactly 2 calls: gate + skiff. No MCP container.
	if len(*calls) != 2 {
		t.Fatalf("expected 2 podman calls, got %d", len(*calls))
	}

	for _, call := range *calls {
		args := strings.Join(call, " ")
		if strings.Contains(args, "--name mcp-") {
			t.Errorf("non-MCP session must NOT start MCP container: %s", args)
		}
	}
}

func TestRunTask_SecretEnvPassedToSkiffOnly(t *testing.T) {
	execFn, calls := fakeExecCommand(t, "ok\n", 0)
	p := &PodmanRuntime{
		PodmanBin:   "podman",
		execCommand: execFn,
	}

	spec := TaskSpec{
		TaskID:      "task-secret",
		Image:       "skiff:latest",
		GateImage:   "gate:latest",
		Env:         map[string]string{"FOO": "plain"},
		SecretEnv:   map[string]string{"FOO": "from-secret"},
		Network:     "test-net",
		ExternalNet: "test-ext",
	}
	if _, err := p.RunTask(context.Background(), spec); err != nil {
		t.Fatalf("RunTask() error: %v", err)
	}

	gateCall := strings.Join((*calls)[0], " ")
	if strings.Contains(gateCall, "from-secret") {
		t.Errorf("gate container received secret env: %s", gateCall)
	}
	skiffCall := strings.Join((*calls)[1], " ")
	if !strings.Contains(skiffCall, "FOO=from-secret") {
		t.Errorf("skiff call missing secret env (SecretEnv should override Env): %s", skiffCall)
	}
	if strings.Contains(skiffCall, "FOO=plain") {
		t.Errorf("skiff call still has plain value: %s", skiffCall)
	}
	if redacted := redactEnvArgs((*calls)[1]); strings.Contains(redacted, "from-secret") {
		t.Errorf("redactEnvArgs leaks secret: %s", redacted)
	}
}

// TestPublishedHostPort_RetriesAfterFailure pins the regression where one
// failed or empty `podman port` answer was cached for the life of the dialer,
// so a transient failure removed the published-port fallback and the MCP
// readiness probe could never succeed from a rootless host.
func TestPublishedHostPort_RetriesAfterFailure(t *testing.T) {
	responses := []fakeResponse{
		{stdout: "", exitCode: 1},          // first `podman port` fails
		{stdout: "127.0.0.1:41234\n"},      // second one answers
	}
	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{execCommand: execFn}
	ctx := context.Background()

	hp := p.publishedHostPort(ctx, "mcp-task")
	if got := hp(); got != "" {
		t.Errorf("first lookup = %q, want empty", got)
	}
	got := hp()
	if got != "127.0.0.1:41234" {
		t.Fatalf("second lookup = %q, want 127.0.0.1:41234", got)
	}
	if again := hp(); again != "127.0.0.1:41234" {
		t.Errorf("third lookup = %q, want cached value", again)
	}
	portCalls := 0
	for _, c := range *calls {
		if len(c) > 1 && c[1] == "port" {
			portCalls++
		}
	}
	if portCalls != 2 {
		t.Errorf("podman port called %d times, want 2 (failure retried, good answer cached)", portCalls)
	}
}

// TestPublishedHostPort_RetriesAfterEmptyAnswer covers a successful
// `podman port` call that prints nothing.
func TestPublishedHostPort_RetriesAfterEmptyAnswer(t *testing.T) {
	responses := []fakeResponse{
		{stdout: "", exitCode: 0},     // empty answer, exit 0
		{stdout: "0.0.0.0:41234\n\n"}, // answers next poll
	}
	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{execCommand: execFn}

	hp := p.publishedHostPort(context.Background(), "mcp-task")
	if got := hp(); got != "" {
		t.Errorf("first lookup = %q, want empty", got)
	}
	if got := hp(); got != "0.0.0.0:41234" {
		t.Errorf("second lookup = %q, want 0.0.0.0:41234", got)
	}
	portCalls := 0
	for _, c := range *calls {
		if len(c) > 1 && c[1] == "port" {
			portCalls++
		}
	}
	if portCalls != 2 {
		t.Errorf("podman port called %d times, want 2", portCalls)
	}
}

// TestContainerIPAddr_RetriesAfterFailure checks the same memoization bug in
// the container-IP fallback.
func TestContainerIPAddr_RetriesAfterFailure(t *testing.T) {
	responses := []fakeResponse{
		{stdout: "", exitCode: 1},     // first `podman inspect` fails
		{stdout: "10.89.0.29\n"},      // second one answers
	}
	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{execCommand: execFn}

	ip := p.containerIPAddr(context.Background(), "mcp-task")
	if got := ip(); got != "" {
		t.Errorf("first lookup = %q, want empty", got)
	}
	if got := ip(); got != "10.89.0.29" {
		t.Errorf("second lookup = %q, want 10.89.0.29", got)
	}
	inspectCalls := 0
	for _, c := range *calls {
		if len(c) > 1 && c[1] == "inspect" {
			inspectCalls++
		}
	}
	if inspectCalls != 2 {
		t.Errorf("podman inspect called %d times, want 2", inspectCalls)
	}
}

// TestHostAwareMCPDial_SucceedsAfterPortRetry drives the full fallback dial:
// the first probe's `podman port` fails, the probe falls back to the container
// IP (nothing listens there), and the second probe's `podman port` answer is
// dialed and reaches a live listener on the published port.
func TestHostAwareMCPDial_SucceedsAfterPortRetry(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen on loopback: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without sending data; connAlive
			// treats a held-open connection as a live listener.
			conn.(*net.TCPConn).SetKeepAlive(true)
		}
	}()

	port := fmt.Sprintf("%d", ln.Addr().(*net.TCPAddr).Port)
	responses := []fakeResponse{
		{stdout: "", exitCode: 1},              // probe 1: `podman port` fails
		{stdout: "127.0.0.1\n"},                // probe 1: inspect answers
		{stdout: "127.0.0.1:" + port + "\n"},   // probe 2: `podman port` answers
	}
	execFn, calls := fakeExecCommandMulti(t, responses)
	p := &PodmanRuntime{execCommand: execFn}
	ctx := context.Background()

	dial := p.hostAwareMCPDial(ctx, "mcp-task")

	// The .invalid name never resolves, forcing the fallback path.
	addr := "mcp-task.invalid:3000"
	if err := dial("tcp", addr, 500*time.Millisecond); err == nil {
		t.Fatal("first dial succeeded, want failure while podman port is failing")
	}
	if err := dial("tcp", addr, 500*time.Millisecond); err != nil {
		t.Fatalf("second dial failed, want success via published port: %v", err)
	}

	portCalls := 0
	for _, c := range *calls {
		if len(c) > 1 && c[1] == "port" {
			portCalls++
		}
	}
	if portCalls != 2 {
		t.Errorf("podman port called %d times, want 2", portCalls)
	}
}

// orphanSweepCalls returns the sweep calls whose first podman argument is sub
// (e.g. "stop"), from the call log of fakeExecCommandMulti.
func orphanSweepCalls(calls *[][]string, sub string) [][]string {
	var out [][]string
	for _, c := range *calls {
		if len(c) > 1 && c[1] == sub {
			out = append(out, c)
		}
	}
	return out
}

// TestCleanupOrphanedContainers_SkiffRunningKeepsContainer covers the
// primary keep case: a gate container whose skiff still runs is never
// removed, whatever its age.
func TestCleanupOrphanedContainers_SkiffRunningKeepsContainer(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	skiffRunning := mustMarshal(t, []podmanInspect{
		{State: podmanContainerState{Status: "running", Running: true}},
	})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 0}, // podman container exists skiff-abc123 → yes
		{stdout: string(skiffRunning)},
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (skiff is running)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_YoungOrphanKeptDuringGrace covers the flake
// fix: a freshly created container whose skiff is gone is kept until the
// grace period passes, so the sweep cannot race task setup or live tests.
func TestCleanupOrphanedContainers_YoungOrphanKeptDuringGrace(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	createdYoung := mustMarshal(t, []podmanInspect{
		{Created: time.Now().Add(-1 * time.Minute).Format(time.RFC3339)},
	})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 1}, // podman container exists skiff-abc123 → gone
		{stdout: string(createdYoung)},
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (container is younger than the grace period)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_OldOrphanRemoved covers the actual cleanup:
// past the grace period with the skiff gone, the container is stopped and
// removed.
func TestCleanupOrphanedContainers_OldOrphanRemoved(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	createdOld := mustMarshal(t, []podmanInspect{
		{Created: time.Now().Add(-1 * time.Hour).Format(time.RFC3339)},
	})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 1}, // podman container exists skiff-abc123 → gone
		{stdout: string(createdOld)},
		{stdout: ""}, // stop
		{stdout: ""}, // rm
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 1 {
		t.Errorf("cleaned = %d, want 1", cleaned)
	}
	stops := orphanSweepCalls(calls, "stop")
	if len(stops) != 1 {
		t.Fatalf("stop called %d times, want 1", len(stops))
	}
	if got, want := stops[0][4], "gate-abc123"; got != want {
		t.Errorf("stopped %q, want %q", got, want)
	}
}

// TestCleanupOrphanedContainers_StatusReadErrorKeepsContainer covers the
// keep-on-lookup-error half of the fix: when the skiff status cannot be
// read (podman inspect misbehaving), the container is kept, not removed.
func TestCleanupOrphanedContainers_StatusReadErrorKeepsContainer(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 0}, // podman container exists skiff-abc123 → yes
		{stdout: "not-json", exitCode: 0}, // TaskStatus: unmarshal error -> unknown
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (skiff status unreadable)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_CreationTimeUnknownKeepsContainer covers an
// unreadable creation time: the sweep keeps the container rather than
// guessing its age.
func TestCleanupOrphanedContainers_CreationTimeUnknownKeepsContainer(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 1}, // podman container exists skiff-abc123 → gone
		{stdout: "", exitCode: 1}, // creation time inspect fails
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (creation time unknown)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_ExistsCheckFailureKeepsContainer covers the
// definitive-existence half of the fix: `podman container exists` answering
// with its generic error (125) means the answer could not be read, so even
// an hour old candidate is kept. TaskStatus cannot make this distinction:
// every inspect failure reads as not_found there.
func TestCleanupOrphanedContainers_ExistsCheckFailureKeepsContainer(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 125}, // podman container exists fails generically
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (skiff existence unreadable)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_InspectFailsAfterExistsKeepsContainer
// covers the last failure hole: `podman container exists` answers 0, then
// `podman inspect` has its bad moment. TaskStatus maps that to "not_found"
// with no error, which must still keep the container: the exists check said
// the skiff was just there. If it really went away between the two calls,
// the next sweep removes it.
func TestCleanupOrphanedContainers_InspectFailsAfterExistsKeepsContainer(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"gate-abc123"}, State: "running"}})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 0},  // container exists skiff-abc123 → yes
		{stdout: "", exitCode: 125}, // podman inspect fails generically → TaskStatus "not_found"
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "gate-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 0 {
		t.Errorf("cleaned = %d, want 0 (skiff inspect failed right after exists said yes)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 0 {
		t.Errorf("stop called %d times, want 0", len(stops))
	}
}

// TestCleanupOrphanedContainers_GracePeriodOverridable pins the
// injectable grace period so tests can exercise both sides without
// waiting out the ten minute default.
func TestCleanupOrphanedContainers_GracePeriodOverridable(t *testing.T) {
	psJSON := mustMarshal(t, []podmanPsEntry{{Names: []string{"mcp-abc123"}, State: "running"}})
	createdRecent := mustMarshal(t, []podmanInspect{
		{Created: time.Now().Add(-2 * time.Second).Format(time.RFC3339)},
	})
	execFn, calls := fakeExecCommandMulti(t, []fakeResponse{
		{stdout: string(psJSON)},
		{stdout: "", exitCode: 1}, // podman container exists skiff-abc123 → gone
		{stdout: string(createdRecent)},
		{stdout: ""}, // stop
		{stdout: ""}, // rm
	})
	p := &PodmanRuntime{PodmanBin: "podman", execCommand: execFn}
	p.orphanGracePeriod = time.Second

	cleaned, err := p.CleanupOrphanedContainers(context.Background(), "mcp-")
	if err != nil {
		t.Fatalf("CleanupOrphanedContainers() error: %v", err)
	}
	if cleaned != 1 {
		t.Errorf("cleaned = %d, want 1 (past the injected 1s grace period)", cleaned)
	}
	if stops := orphanSweepCalls(calls, "stop"); len(stops) != 1 {
		t.Errorf("stop called %d times, want 1", len(stops))
	}
}
