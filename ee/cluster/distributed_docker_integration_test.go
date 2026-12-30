// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLocalDockerManagedContainerLifecycle runs against a real local Docker
// daemon when available, verifying csglite.managed=true label discovery,
// secret-file one-shot bootstrap (key not in docker inspect), logs, and cleanup.
// Skips gracefully in CI/environments without a running Docker daemon.
func TestLocalDockerManagedContainerLifecycle(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker binary not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "docker", "info").Run(); err != nil {
		t.Skip("docker daemon not running")
	}

	// Pick an already-cached tiny POSIX image so this test never requires internet pull.
	var img string
	for _, candidate := range []string{"alpine:latest", "busybox:latest"} {
		if err := exec.CommandContext(ctx, "docker", "image", "inspect", candidate).Run(); err == nil {
			img = candidate
			break
		}
	}
	if img == "" {
		t.Skip("no cached alpine/busybox image available for offline Docker integration test")
	}

	tmpDir := t.TempDir()
	dockerExec := newCLIDockerExecutor(tmpDir)
	depID := "it-test-managed-1"
	secret := "csglite-ephemeral-secret-999"

	cid, err := dockerExec.Run(ctx, ContainerRunSpec{
		Name:       "csglite-it-" + depID,
		Image:      img,
		Labels:     map[string]string{LabelManaged: "true", LabelDeploymentID: depID, LabelRole: "head", LabelRank: "0"},
		Env:        map[string]string{"CSGLITE_TEST_MARKER": "ok"},
		Entrypoint: "/bin/sh",
		Cmd: []string{
			"-c",
			`KEY="$(cat /run/csglite-secret/key)"; rm -f /run/csglite-secret/key; echo "started key_len=${#KEY}"; sleep 30`,
		},
		SecretKey: secret,
	})
	if err != nil {
		t.Fatalf("docker Run failed: %v", err)
	}
	defer func() {
		_ = dockerExec.Remove(context.Background(), cid, true)
	}()

	// Verify key does NOT appear anywhere in `docker inspect`.
	out, err := exec.CommandContext(ctx, "docker", "inspect", cid).CombinedOutput()
	if err != nil {
		t.Fatalf("docker inspect failed: %v", err)
	}
	if bytes.Contains(out, []byte(secret)) {
		t.Fatal("ephemeral SecretKey leaked into docker inspect output")
	}

	// Verify ListManaged finds the container by label.
	managed, err := dockerExec.ListManaged(ctx, depID)
	if err != nil || len(managed) != 1 {
		t.Fatalf("ListManaged expected 1 container, got %d (err=%v)", len(managed), err)
	}

	// Wait briefly for stdout and verify Logs.
	time.Sleep(500 * time.Millisecond)
	lines, err := dockerExec.Logs(ctx, cid, 50)
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "started key_len=") {
		t.Fatalf("unexpected container logs: %q", joined)
	}

	// Verify Stop & Remove leave 0 managed containers.
	if err := dockerExec.Stop(ctx, cid, 2*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if err := dockerExec.Remove(ctx, cid, true); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	after, err := dockerExec.ListManaged(ctx, depID)
	if err != nil || len(after) != 0 {
		t.Fatalf("expected 0 containers after cleanup, got %d (err=%v)", len(after), err)
	}
}
