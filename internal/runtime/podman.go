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
	"bytes"
	"context"
	"errors"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"
)

// PodmanRuntime implements the Runtime interface using the podman CLI.
type PodmanRuntime struct {
	// PodmanBin is the path to the podman binary. Defaults to "podman".
	PodmanBin string

	// execCommand is a hook for testing. If nil, exec.CommandContext is used.
	execCommand func(ctx context.Context, name string, args ...string) *exec.Cmd

	// dialFn is injectable for testing MCP TCP readiness checks.
	// If nil, net.DialTimeout is used.
	dialFn func(network, addr string, timeout time.Duration) error

	// mcpReadinessTimeout is the total time to wait for the MCP sidecar to be ready.
	// Defaults to 30 seconds if zero.
	mcpReadinessTimeout time.Duration

	// mcpRetryInterval is the time between TCP poll attempts.
	// Defaults to 1 second if zero.
	mcpRetryInterval time.Duration

	// orphanGracePeriod is how long a candidate container must have existed
	// before the orphan sweep may remove it. Defaults to
	// defaultOrphanGracePeriod if zero. Injectable for tests.
	orphanGracePeriod time.Duration
}

// defaultOrphanGracePeriod is how long a gate-/dev-/mcp- container survives
// the orphan sweep when its skiff container is gone or not running. The
// sweep runs every 30s and, without a floor, deletes freshly created
// containers whose skiff does not exist yet or whose status could not be
// read — which is how it killed live test containers (PR 797 flake,
// 2026-12-25). RunTask starts gate, MCP, readiness and the dev container
// before skiff, so a starting session looks orphaned for its whole startup
// window. Thirty minutes covers the longest start, image pulls included,
// and only delays cleanup of real crash leftovers.
const defaultOrphanGracePeriod = 30 * time.Minute

// orphanGrace returns the effective grace period for the orphan sweep.
func (p *PodmanRuntime) orphanGrace() time.Duration {
	if p.orphanGracePeriod > 0 {
		return p.orphanGracePeriod
	}
	return defaultOrphanGracePeriod
}

// Default network names for the dual-network isolation pattern.
const (
	DefaultInternalNetwork = "alcove-internal"
	DefaultExternalNetwork = "alcove-external"
)

// NewPodmanRuntime creates a new PodmanRuntime with dual-network isolation.
func NewPodmanRuntime() *PodmanRuntime {
	return &PodmanRuntime{
		PodmanBin: "podman",
	}
}

// EnsureNetworks creates the internal and external podman networks if they
// do not already exist. The internal network is created with --internal so
// containers attached only to it have no route to the internet.
func (p *PodmanRuntime) EnsureNetworks(ctx context.Context, internal, external string) error {
	if internal == "" {
		internal = DefaultInternalNetwork
	}
	if external == "" {
		external = DefaultExternalNetwork
	}

	// Create internal network (no external routing).
	if _, err := p.run(ctx, "network", "create", "--internal", internal); err != nil {
		// Ignore "already exists" errors.
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("creating internal network %s: %w", internal, err)
		}
	}

	// Create external network (normal bridge with internet access).
	if _, err := p.run(ctx, "network", "create", external); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("creating external network %s: %w", external, err)
		}
	}

	return nil
}

// cmd creates an *exec.Cmd, using the test hook if set.
func (p *PodmanRuntime) cmd(ctx context.Context, args ...string) *exec.Cmd {
	if p.execCommand != nil {
		return p.execCommand(ctx, p.podmanBin(), args...)
	}
	return exec.CommandContext(ctx, p.podmanBin(), args...)
}

func (p *PodmanRuntime) podmanBin() string {
	if p.PodmanBin != "" {
		return p.PodmanBin
	}
	return "podman"
}

// run executes a podman command and returns its combined output.
func (p *PodmanRuntime) run(ctx context.Context, args ...string) ([]byte, error) {
	cmd := p.cmd(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("podman %s: %w: %s", redactEnvArgs(args), err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// redactEnvArgs returns a string representation of podman args with --env
// values redacted to prevent leaking secrets (SHIM_TOKEN, etc.) in error messages.
func redactEnvArgs(args []string) string {
	redacted := make([]string, len(args))
	for i, arg := range args {
		if i > 0 && args[i-1] == "--env" && strings.Contains(arg, "=") {
			parts := strings.SplitN(arg, "=", 2)
			redacted[i] = parts[0] + "=REDACTED"
		} else {
			redacted[i] = arg
		}
	}
	return strings.Join(redacted, " ")
}

// SkiffContainerName returns the container name for the main skiff container.
func SkiffContainerName(taskID string) string {
	return "skiff-" + taskID
}

// GateContainerName returns the container name for the gate sidecar container.
func GateContainerName(taskID string) string {
	return "gate-" + taskID
}

// DevContainerName returns the container name for the dev container sidecar.
func DevContainerName(taskID string) string {
	return "dev-" + taskID
}

// WorkspaceVolumeName returns the volume name for the shared workspace.
func WorkspaceVolumeName(taskID string) string {
	return "workspace-" + taskID
}

// hostAwareMCPDial returns a dial function for the MCP readiness probe that
// works in both Bridge topologies. Container names on a podman network
// resolve via podman's built-in DNS only from containers attached to that
// network, so when Bridge runs in a container on the internal network the
// name "mcp-<taskID>" resolves directly. When Bridge runs on the host (the
// make watch topology) the name does not resolve; in that case the dial falls
// back to the container's published host port (`podman port`, works under
// rootless podman where host→container-IP routing does not exist), and then
// to the container's network IP from `podman inspect` (works under rootful
// podman), so readiness is still observed from the host rather than only
// from inside a container.
//
// Every successful dial is verified by reading from the connection: under
// rootless podman the port proxy accepts host-side connections to a published
// port even when nothing in the container is listening (accept-then-close),
// so a bare dial success would report readiness for a dead MCP server. A live
// listener holds the connection open, so a short read that times out with no
// data proves the connection is real; an immediate EOF or reset means the
// backend is not listening.
func (p *PodmanRuntime) hostAwareMCPDial(ctx context.Context, mcpName string) func(network, addr string, timeout time.Duration) error {
	hostPort := p.publishedHostPort(ctx, mcpName)
	containerIP := p.containerIPAddr(ctx, mcpName)
	dialVerified := func(network, addr string, timeout time.Duration) error {
		conn, err := net.DialTimeout(network, addr, timeout)
		if err != nil {
			return err
		}
		defer conn.Close()
		return connAlive(conn)
	}
	return func(network, addr string, timeout time.Duration) error {
		if err := dialVerified(network, addr, timeout); err == nil {
			return nil
		} else {
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) {
				return err
			}
		}
		if hp := hostPort(); hp != "" {
			log.Printf("podman runtime: %s does not resolve from the host Bridge; dialing published host port %s", addr, hp)
			if err := dialVerified(network, hp, timeout); err == nil {
				return nil
			} else {
				log.Printf("podman runtime: dialing published port %s failed: %v", hp, err)
			}
		}
		ip := containerIP()
		if ip == "" {
			return fmt.Errorf("no reachable address for MCP container %s (name %q does not resolve from the host and no published port answered)", mcpName, addr)
		}
		_, port, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return splitErr
		}
		fallbackAddr := net.JoinHostPort(ip, port)
		log.Printf("podman runtime: %s does not resolve from the host Bridge; dialing container IP %s", addr, fallbackAddr)
		return dialVerified(network, fallbackAddr, timeout)
	}
}

// connAlive reports whether an established TCP connection reaches a live
// listener. It reads with a short deadline: data arriving means alive; the
// deadline expiring means the peer is holding the connection open (alive);
// an immediate EOF or error means the connection was accepted by a proxy
// with no listening backend (not alive).
func connAlive(conn net.Conn) error {
	if err := conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		return err
	}
	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err == nil {
		return nil // data arrived — a real listener answered
	} else {
		if os.IsTimeout(err) {
			return nil // connection held open with no data — real listener
		}
		return fmt.Errorf("connection accepted but not alive (no listening backend): %w", err)
	}
}

// publishedHostPort returns a memoized lookup of the container's published
// host address for port 3000 (`podman port`), e.g. "127.0.0.1:41234". Empty
// when the container publishes no port. Only a good answer is cached: a
// failed or empty `podman port` call is retried on the next poll, because a
// rootless host has no other route to the container and a single transient
// failure must not make the MCP server count as never ready.
func (p *PodmanRuntime) publishedHostPort(ctx context.Context, name string) func() string {
	var cached string
	return func() string {
		if cached != "" {
			return cached
		}
		out, err := p.run(ctx, "port", name, "3000/tcp")
		if err != nil {
			log.Printf("podman runtime: port %s 3000/tcp failed: %v", name, err)
			return ""
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			// `podman port` may print one line per bound address; prefer the
			// loopback one, any other is fine as a fallback.
			if cached == "" || strings.HasPrefix(line, "127.0.0.1:") {
				cached = line
			}
		}
		if cached == "" {
			log.Printf("podman runtime: podman port %s 3000/tcp printed no published port", name)
		}
		return cached
	}
}

// containerIPAddr returns a memoized lookup of the container's network IP via
// `podman inspect`. Only a good answer is cached: a failed or empty lookup is
// retried on the next poll, so one transient failure does not remove the
// container-IP fallback for the life of the dialer.
func (p *PodmanRuntime) containerIPAddr(ctx context.Context, name string) func() string {
	var cached string
	return func() string {
		if cached != "" {
			return cached
		}
		out, err := p.run(ctx, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
		if err != nil {
			log.Printf("podman runtime: inspect %s failed: %v", name, err)
			return ""
		}
		cached = strings.TrimSpace(string(out))
		if cached == "" {
			log.Printf("podman runtime: container %s has no network IP", name)
		}
		return cached
	}
}

// waitForTCPReady polls a TCP endpoint until it accepts connections or the
// deadline expires. The dialFn parameter is injectable for testing; pass nil
// to use the default net.DialTimeout. Returns nil on success, or an error if
// the deadline is reached or the context is cancelled.
func waitForTCPReady(ctx context.Context, addr string, totalTimeout time.Duration, retryInterval time.Duration, dialFn func(network, addr string, timeout time.Duration) error) error {
	if dialFn == nil {
		dialFn = func(network, addr string, timeout time.Duration) error {
			conn, err := net.DialTimeout(network, addr, timeout)
			if err != nil {
				return err
			}
			conn.Close()
			return nil
		}
	}
	deadline := time.Now().Add(totalTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dialFn("tcp", addr, retryInterval); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryInterval):
		}
		if time.Now().After(deadline) {
			break
		}
	}
	return fmt.Errorf("TCP endpoint %s not ready after %s", addr, totalTimeout)
}

// isMCPContainerExited checks if an MCP container has exited by inspecting its state.
// Returns true if the container has exited (useful for detecting crash-on-startup).
func (p *PodmanRuntime) isMCPContainerExited(ctx context.Context, name string) bool {
	out, err := p.run(ctx, "inspect", "--format", "json", name)
	if err != nil {
		return false // container doesn't exist or inspect failed
	}
	var containers []podmanInspect
	if err := json.Unmarshal(out, &containers); err != nil || len(containers) == 0 {
		return false
	}
	status := strings.ToLower(containers[0].State.Status)
	return status == "exited" || status == "stopped"
}

// mcpUnavailable handles every path where the MCP server cannot start or
// become ready (start failure, exited-before-ready, readiness timeout).
// With MCPFailureMode "continue" it logs a warning, removes the MCP
// container, and scrubs the MCP env vars from spec.Env — the dispatcher
// injected MCP_SERVER_URL/MCP_SERVER_NAME/MCP_TOOL_FILTER there — so Skiff
// starts without MCP context, and it returns nil so the task proceeds.
// Any other failure mode ("" or "fail") cleans up the MCP and gate
// containers and returns an error that fails the task.
func (p *PodmanRuntime) mcpUnavailable(ctx context.Context, spec *TaskSpec, mcpName, gateName, reason string) error {
	_ = p.stopAndRemove(ctx, mcpName)
	if spec.MCPFailureMode == "continue" {
		log.Printf("warning: %s; MCPFailureMode=continue, starting Skiff without MCP", reason)
		delete(spec.Env, "MCP_SERVER_URL")
		delete(spec.Env, "MCP_SERVER_NAME")
		delete(spec.Env, "MCP_TOOL_FILTER")
		return nil
	}
	_ = p.stopAndRemove(ctx, gateName)
	return fmt.Errorf("%s", reason)
}

// RunTask starts a skiff container and its gate sidecar using dual-network
// isolation. Gate is attached to both the internal and external networks so
// it can proxy traffic to external services. Skiff is attached ONLY to the
// internal network so it cannot reach the internet directly.
//
// Startup order when MCPServerImage is set:
//  1. Gate sidecar (internal+external networks)
//  2. MCP server sidecar (internal network only — no internet access)
//  3. TCP readiness poll on MCP port 3000 (30s timeout)
//  4. Dev container sidecar (if configured)
//  5. Skiff main container
func (p *PodmanRuntime) RunTask(ctx context.Context, spec TaskSpec) (TaskHandle, error) {
	skiffName := SkiffContainerName(spec.TaskID)
	gateName := GateContainerName(spec.TaskID)
	mcpName := MCPContainerName(spec.TaskID)
	internalNet := spec.Network
	if internalNet == "" {
		internalNet = DefaultInternalNetwork
	}
	externalNet := spec.ExternalNet
	if externalNet == "" {
		externalNet = DefaultExternalNetwork
	}

	if spec.Debug {
		log.Printf("debug mode: containers %s and %s will NOT be auto-removed", skiffName, gateName)
	}

	// Start gate sidecar first so it's available when skiff starts.
	// Gate joins BOTH internal (to be reachable by Skiff) and external
	// (to reach LLM APIs, GitHub, etc.).
	gateArgs := []string{
		"run", "-d",
	}
	if !spec.Debug {
		gateArgs = append(gateArgs, "--rm")
	}
	gateArgs = append(gateArgs,
		"--name", gateName,
		"--network", internalNet+","+externalNet,
	)
	for k, v := range spec.GateEnv {
		gateArgs = append(gateArgs, "--env", k+"="+v)
	}
	gateArgs = append(gateArgs, spec.GateImage)

	if _, err := p.run(ctx, gateArgs...); err != nil {
		return TaskHandle{}, fmt.Errorf("starting gate sidecar: %w", err)
	}

	// Start MCP server sidecar if configured.
	// MCP is on the internal network only — it cannot reach the internet directly.
	// Startup order: Gate → MCP → TCP readiness → dev container → Skiff.
	mcpStarted := false
	if spec.MCPServerImage != "" {
		mcpArgs := []string{"run", "-d"}
		if !spec.Debug {
			mcpArgs = append(mcpArgs, "--rm")
		}
		mcpArgs = append(mcpArgs,
			"--name", mcpName,
			"--network", internalNet, // internal only — no external access
			// Publish port 3000 on the host loopback only (random port). The
			// container still has no external network access, but a host-run
			// Bridge (make watch topology) can now reach the MCP readiness
			// probe via `podman port`, which works under rootless podman where
			// host→container-IP routing does not exist.
			"-p", "127.0.0.1::3000",
		)
		for k, v := range spec.MCPServerEnv {
			mcpArgs = append(mcpArgs, "--env", k+"="+v)
		}
		mcpArgs = append(mcpArgs, spec.MCPServerImage)

		if _, err := p.run(ctx, mcpArgs...); err != nil {
			if mcpErr := p.mcpUnavailable(ctx, &spec, mcpName, gateName, fmt.Sprintf("failed to start MCP server sidecar %s: %v", spec.MCPServerName, err)); mcpErr != nil {
				return TaskHandle{}, mcpErr
			}
		} else {
			mcpStarted = true
		}

		if mcpStarted {
			// Wait for the MCP server to be ready on TCP port 3000.
			readinessTimeout := p.mcpReadinessTimeout
			if readinessTimeout == 0 {
				readinessTimeout = 30 * time.Second
			}
			retryInterval := p.mcpRetryInterval
			if retryInterval == 0 {
				retryInterval = 1 * time.Second
			}

			mcpAddr := mcpName + ":3000"
			dialFn := p.dialFn
			if dialFn == nil {
				dialFn = p.hostAwareMCPDial(ctx, mcpName)
			}
			mcpReady := waitForTCPReady(ctx, mcpAddr, readinessTimeout, retryInterval, dialFn)

			if mcpReady != nil {
				// MCP readiness check failed. Check if the container crashed.
				if p.isMCPContainerExited(ctx, mcpName) {
					if mcpErr := p.mcpUnavailable(ctx, &spec, mcpName, gateName, fmt.Sprintf("MCP server container %s exited before becoming ready", mcpName)); mcpErr != nil {
						return TaskHandle{}, mcpErr
					}
					mcpStarted = false
				} else if mcpErr := p.mcpUnavailable(ctx, &spec, mcpName, gateName, fmt.Sprintf("MCP server %s not ready after %s", mcpName, readinessTimeout)); mcpErr != nil {
					// Readiness timeout — apply failure mode.
					return TaskHandle{}, mcpErr
				} else {
					mcpStarted = false
				}
			} else {
				log.Printf("MCP server %s ready on port 3000", mcpName)
			}
		}
	}

	// Start dev container sidecar if configured.
	devName := DevContainerName(spec.TaskID)
	workspaceVol := WorkspaceVolumeName(spec.TaskID)
	if spec.DevContainerImage != "" {
		// Create a shared workspace volume for Skiff ↔ dev container.
		if _, err := p.run(ctx, "volume", "create", workspaceVol); err != nil {
			if mcpStarted {
				_ = p.stopAndRemove(ctx, mcpName)
			}
			_ = p.stopAndRemove(ctx, gateName)
			return TaskHandle{}, fmt.Errorf("creating workspace volume: %w", err)
		}

		// Start the dev container. By default it is on the internal network only
		// (no external access). When DevContainerNetworkAccess is "external", it
		// joins both the internal and external networks so it can reach the internet.
		devArgs := []string{
			"run", "-d",
		}
		if !spec.Debug {
			devArgs = append(devArgs, "--rm")
		}
		devNetworkArg := internalNet
		if spec.DevContainerNetworkAccess == "external" {
			devNetworkArg = internalNet + "," + externalNet
		}
		devArgs = append(devArgs,
			"--name", devName,
			"--network", devNetworkArg,
			"--security-opt", "label=disable",
			"-v", workspaceVol+":/workspace",
		)
		for k, v := range spec.DevContainerEnv {
			devArgs = append(devArgs, "--env", k+"="+v)
		}
		devArgs = append(devArgs, spec.DevContainerImage)

		if _, err := p.run(ctx, devArgs...); err != nil {
			// Clean up gate + MCP + volume on dev container failure.
			if mcpStarted {
				_ = p.stopAndRemove(ctx, mcpName)
			}
			_ = p.stopAndRemove(ctx, gateName)
			_, _ = p.run(ctx, "volume", "rm", workspaceVol)
			return TaskHandle{}, fmt.Errorf("starting dev container: %w", err)
		}

		// Ensure /workspace is writable by UID 1001 (the skiff user).
		// The dev container image may have created /workspace with root ownership.
		if _, err := p.run(ctx, "exec", devName, "chmod", "777", "/workspace"); err != nil {
			log.Printf("warning: could not chmod /workspace in dev container: %v", err)
		}
	}

	// Start the main skiff container on the internal network ONLY.
	// It can reach Gate, Hail, Ledger, Bridge but NOT the internet.
	skiffArgs := []string{
		"run", "-d",
	}
	if !spec.Debug {
		skiffArgs = append(skiffArgs, "--rm")
	}
	skiffArgs = append(skiffArgs,
		"--name", skiffName,
	)

	// Attach Skiff to internal network only, unless DirectOutbound is enabled.
	if spec.DirectOutbound {
		skiffArgs = append(skiffArgs, "--network", internalNet+","+externalNet)
	} else {
		skiffArgs = append(skiffArgs, "--network", internalNet)
	}

	// Mount workspace volume in Skiff if dev container is configured.
	if spec.DevContainerImage != "" {
		skiffArgs = append(skiffArgs, "-v", workspaceVol+":/workspace")
	}

	// Merge spec env with the proxy configuration.
	skiffEnv := make(map[string]string)
	for k, v := range spec.Env {
		skiffEnv[k] = v
	}
	// Point HTTP(S)_PROXY to the gate sidecar, unless DirectOutbound is enabled.
	if !spec.DirectOutbound {
		if _, ok := skiffEnv["HTTP_PROXY"]; !ok {
			skiffEnv["HTTP_PROXY"] = fmt.Sprintf("http://%s:8443", gateName)
		}
		if _, ok := skiffEnv["HTTPS_PROXY"]; !ok {
			skiffEnv["HTTPS_PROXY"] = fmt.Sprintf("http://%s:8443", gateName)
		}
		// Exempt internal services and Gate from proxy. Gate must be reached directly
		// (not through itself) for ANTHROPIC_BASE_URL to work.
		noProxyBase := fmt.Sprintf("localhost,127.0.0.1,alcove-hail,alcove-bridge,alcove-ledger,host.containers.internal,%s", gateName)
		if spec.DevContainerImage != "" {
			noProxyBase += "," + devName
		}
		// Also exempt the MCP sidecar from proxy so Skiff can reach it directly.
		if mcpStarted {
			noProxyBase += "," + mcpName
		}
		if _, ok := skiffEnv["NO_PROXY"]; !ok {
			skiffEnv["NO_PROXY"] = noProxyBase
		}
	}

	// Sensitive values (e.g. from mounted Kubernetes Secrets) are passed as
	// regular env vars on podman; redactEnvArgs keeps them out of error logs.
	for k, v := range spec.SecretEnv {
		skiffEnv[k] = v
	}

	for k, v := range skiffEnv {
		skiffArgs = append(skiffArgs, "--env", k+"="+v)
	}
	skiffArgs = append(skiffArgs, spec.Image)

	if _, err := p.run(ctx, skiffArgs...); err != nil {
		// Clean up the gate container (and MCP, dev container + volume if present).
		if mcpStarted {
			_ = p.stopAndRemove(ctx, mcpName)
		}
		if spec.DevContainerImage != "" {
			_ = p.stopAndRemove(ctx, devName)
			_, _ = p.run(ctx, "volume", "rm", workspaceVol)
		}
		_ = p.stopAndRemove(ctx, gateName)
		return TaskHandle{}, fmt.Errorf("starting skiff container: %w", err)
	}

	return TaskHandle{
		ID:      spec.TaskID,
		PodName: skiffName,
	}, nil
}

// CancelTask stops and removes the skiff, gate, MCP sidecar, and dev containers
// for a task. It also cleans up any workspace volume associated with the task.
func (p *PodmanRuntime) CancelTask(ctx context.Context, handle TaskHandle) error {
	skiffName := SkiffContainerName(handle.ID)
	gateName := GateContainerName(handle.ID)
	mcpName := MCPContainerName(handle.ID)
	devName := DevContainerName(handle.ID)
	workspaceVol := WorkspaceVolumeName(handle.ID)

	var firstErr error
	if err := p.stopAndRemove(ctx, skiffName); err != nil {
		firstErr = err
	}
	if err := p.stopAndRemove(ctx, gateName); err != nil && firstErr == nil {
		firstErr = err
	}
	// Always attempt MCP container cleanup (no-op if not present).
	_ = p.stopAndRemove(ctx, mcpName)
	// Always attempt dev container cleanup (no-op if not present).
	_ = p.stopAndRemove(ctx, devName)
	// Always attempt workspace volume cleanup (no-op if not present).
	_, _ = p.run(ctx, "volume", "rm", workspaceVol)
	return firstErr
}

// stopAndRemove stops a container with a 10s timeout then force-removes it.
func (p *PodmanRuntime) stopAndRemove(ctx context.Context, name string) error {
	// Stop with 10 second timeout.
	if _, err := p.run(ctx, "stop", "--time", "10", name); err != nil {
		log.Printf("warning: failed to stop container %s: %v", name, err)
	}
	// Force remove in case stop didn't clean it up (--rm may have handled it).
	if _, err := p.run(ctx, "rm", "-f", name); err != nil {
		log.Printf("warning: failed to remove container %s: %v", name, err)
	}
	return nil
}

// podmanContainerState represents the State block from podman inspect output.
type podmanContainerState struct {
	Status     string `json:"Status"`
	Running    bool   `json:"Running"`
	ExitCode   int    `json:"ExitCode"`
	OciVersion string `json:"OciVersion"`
}

// podmanInspect represents the subset of podman inspect JSON we care about.
type podmanInspect struct {
	Created string               `json:"Created"`
	State   podmanContainerState `json:"State"`
}

// skiffExists answers whether the skiff container exists, using
// `podman container exists`: exit 0 means it exists, exit 1 means it is
// really gone, anything else (125, killed, ...) means the answer could not
// be read and known is false.
func (p *PodmanRuntime) skiffExists(ctx context.Context, skiffName string) (exists, known bool) {
	_, err := p.run(ctx, "container", "exists", skiffName)
	if err == nil {
		return true, true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, true
	}
	return false, false
}

// containerCreatedAt returns when the container was created. ok is false
// when the container cannot be inspected or its creation time cannot be
// parsed; the sweep keeps such containers rather than guessing.
func (p *PodmanRuntime) containerCreatedAt(ctx context.Context, name string) (time.Time, bool) {
	out, err := p.run(ctx, "inspect", "--format", "json", name)
	if err != nil {
		return time.Time{}, false
	}
	var containers []podmanInspect
	if err := json.Unmarshal(out, &containers); err != nil || len(containers) == 0 {
		return time.Time{}, false
	}
	created, err := time.Parse(time.RFC3339, containers[0].Created)
	if err != nil {
		return time.Time{}, false
	}
	return created, true
}

// TaskStatus returns the current status of a Skiff task by inspecting its container.
// Returns one of: "running", "exited", "created", "paused", "unknown", or "not_found".
func (p *PodmanRuntime) TaskStatus(ctx context.Context, handle TaskHandle) (string, error) {
	skiffName := SkiffContainerName(handle.ID)
	out, err := p.run(ctx, "inspect", "--format", "json", skiffName)
	if err != nil {
		// If inspect fails, the container likely doesn't exist.
		return "not_found", nil
	}

	var containers []podmanInspect
	if err := json.Unmarshal(out, &containers); err != nil {
		return "unknown", fmt.Errorf("parsing inspect output: %w", err)
	}
	if len(containers) == 0 {
		return "not_found", nil
	}

	status := strings.ToLower(containers[0].State.Status)
	switch status {
	case "running", "exited", "created", "paused", "stopped":
		return status, nil
	default:
		return "unknown", nil
	}
}

// podmanPsEntry represents one entry from podman ps --format json output.
type podmanPsEntry struct {
	Names []string `json:"Names"`
	State string   `json:"State"`
}

// EnsureService starts a long-lived service container if it is not already running.
func (p *PodmanRuntime) EnsureService(ctx context.Context, spec ServiceSpec) error {
	// Check if already running.
	if running, _ := p.isContainerRunning(ctx, spec.Name); running {
		return nil
	}

	args := []string{
		"run", "-d",
		"--name", spec.Name,
	}
	if spec.Network != "" {
		args = append(args, "--network", spec.Network)
	}
	for k, v := range spec.Env {
		args = append(args, "--env", k+"="+v)
	}
	for containerPort, hostPort := range spec.Ports {
		args = append(args, "-p", fmt.Sprintf("%d:%d", hostPort, containerPort))
	}
	for volName, mountPath := range spec.Volumes {
		args = append(args, "-v", fmt.Sprintf("%s:%s", volName, mountPath))
	}
	args = append(args, spec.Image)

	if _, err := p.run(ctx, args...); err != nil {
		return fmt.Errorf("starting service %s: %w", spec.Name, err)
	}
	return nil
}

// isContainerRunning checks if a container with the given name exists and is running.
func (p *PodmanRuntime) isContainerRunning(ctx context.Context, name string) (bool, error) {
	out, err := p.run(ctx, "ps", "--filter", "name=^"+name+"$", "--format", "json")
	if err != nil {
		return false, err
	}

	// podman ps --format json returns "null" or "[]" when no containers match.
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return false, nil
	}

	var entries []podmanPsEntry
	if err := json.Unmarshal(out, &entries); err != nil {
		return false, err
	}
	return len(entries) > 0, nil
}

// StopService stops and removes a long-lived service container.
func (p *PodmanRuntime) StopService(ctx context.Context, name string) error {
	return p.stopAndRemove(ctx, name)
}

// CreateVolume creates a named podman volume.
func (p *PodmanRuntime) CreateVolume(ctx context.Context, name string) (string, error) {
	out, err := p.run(ctx, "volume", "create", name)
	if err != nil {
		return "", fmt.Errorf("creating volume %s: %w", name, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// podmanVersionInfo is the structure returned by podman version --format json.
type podmanVersionInfo struct {
	Client struct {
		Version string `json:"Version"`
	} `json:"Client"`
}

// CleanupOrphanedContainers finds containers whose names start with prefix
// (e.g., "gate-") and removes any whose corresponding skiff container is gone.
func (p *PodmanRuntime) CleanupOrphanedContainers(ctx context.Context, prefix string) (int, error) {
	// List all containers (running and stopped) matching the prefix.
	out, err := p.run(ctx, "ps", "-a", "--filter", "name=^"+prefix, "--format", "json")
	if err != nil {
		return 0, fmt.Errorf("listing containers with prefix %s: %w", prefix, err)
	}

	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return 0, nil
	}

	var entries []podmanPsEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return 0, fmt.Errorf("parsing container list: %w", err)
	}

	cleaned := 0
	for _, entry := range entries {
		if len(entry.Names) == 0 {
			continue
		}
		name := entry.Names[0]

		// Derive the corresponding skiff container name.
		// "gate-<taskID>" -> "skiff-<taskID>"
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		taskID := strings.TrimPrefix(name, prefix)
		skiffName := SkiffContainerName(taskID)

		// Check whether the skiff container exists at all before reading
		// its status: `podman container exists` answers definitively
		// (exit 1 = gone), while a failed `podman inspect` is
		// indistinguishable from "not found" in TaskStatus.
		exists, known := p.skiffExists(ctx, skiffName)
		if !known {
			// The existence check itself failed: keep the container and
			// let the next sweep decide. Removing on a failed check deletes
			// live containers whenever podman has a bad moment.
			log.Printf("cleanup: keeping %s: existence of skiff %s could not be read", name, skiffName)
			continue
		}
		status := "not_found"
		if exists {
			skiffHandle := TaskHandle{ID: taskID}
			var err error
			status, err = p.TaskStatus(ctx, skiffHandle)
			if err != nil || status == "unknown" || status == "not_found" {
				// The status could not be read: keep the container and let
				// the next sweep decide. "not_found" is grouped here on
				// purpose: TaskStatus maps every inspect failure — a
				// timeout, a locked store, a cancelled context — to
				// "not_found", and the exists check above said the skiff
				// was just there. If it really went away between the two
				// calls, the next sweep 30 seconds later removes it.
				log.Printf("cleanup: keeping %s: skiff %s status could not be read (status: %s, err: %v)", name, skiffName, status, err)
				continue
			}
			if status == "running" {
				// Skiff is still running — do not remove its Gate.
				continue
			}
		}

		// Skiff is gone or not running — the container is an orphan
		// candidate, but only once it has existed longer than the grace
		// period. RunTask creates skiff last, after gate, MCP, readiness
		// and the dev container, so a starting session looks orphaned for
		// its whole startup window; the grace period keeps the sweep from
		// racing task setup.
		created, ok := p.containerCreatedAt(ctx, name)
		if !ok {
			log.Printf("cleanup: keeping %s: its creation time could not be read", name)
			continue
		}
		if time.Since(created) < p.orphanGrace() {
			continue
		}

		// Old enough and its skiff is gone — clean up the orphaned container.
		log.Printf("cleanup: removing orphaned container %s (skiff %s status: %s, age: %s)", name, skiffName, status, time.Since(created).Round(time.Second))
		_ = p.stopAndRemove(ctx, name)
		// If cleaning up dev containers, also remove the workspace volume.
		if prefix == "dev-" {
			workspaceVol := WorkspaceVolumeName(taskID)
			_, _ = p.run(ctx, "volume", "rm", workspaceVol)
		}
		cleaned++
	}

	return cleaned, nil
}

// Info returns runtime metadata including the podman version.
func (p *PodmanRuntime) Info(ctx context.Context) (RuntimeInfo, error) {
	out, err := p.run(ctx, "version", "--format", "json")
	if err != nil {
		return RuntimeInfo{Type: "podman"}, fmt.Errorf("getting podman version: %w", err)
	}

	var info podmanVersionInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return RuntimeInfo{Type: "podman"}, fmt.Errorf("parsing podman version: %w", err)
	}

	return RuntimeInfo{
		Type:    "podman",
		Version: info.Client.Version,
	}, nil
}
