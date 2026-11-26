package forgejo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestLive checks the API assumptions of the controller against a real Forgejo and
// forgejo-runner. It needs a Forgejo instance with a job waiting on the label "docker":
//
//	FORGEJO_LIVE_URL=http://127.0.0.1:3000 FORGEJO_LIVE_TOKEN_FILE=/path/token \
//	FORGEJO_LIVE_RUNNER=/path/forgejo-runner go test ./internal/forgejo -run Live -v
//
// The runner executes the job directly on this machine (label docker:host).
func TestLive(t *testing.T) {
	baseURL, tokenFile, runnerBin := os.Getenv("FORGEJO_LIVE_URL"), os.Getenv("FORGEJO_LIVE_TOKEN_FILE"), os.Getenv("FORGEJO_LIVE_RUNNER")
	if baseURL == "" || tokenFile == "" || runnerBin == "" {
		t.Skip("set FORGEJO_LIVE_URL, FORGEJO_LIVE_TOKEN_FILE and FORGEJO_LIVE_RUNNER")
	}
	ctx := t.Context()
	c := New(baseURL, tokenFile, nil)

	jobs, err := c.WaitingJobs(ctx, []string{"docker"})
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) == 0 {
		t.Fatal("no job waiting on the label docker")
	}
	t.Logf("%d waiting jobs, first %d %q", len(jobs), jobs[0].ID, jobs[0].Name)

	t.Run("daemon", func(t *testing.T) {
		reg := register(t, c, false)
		cmd := startRunner(t, runnerBin, baseURL, reg, "daemon")

		// The runner comes online and takes the job.
		waitFor(t, "runner online", func() bool {
			r, err := c.GetRunner(ctx, reg.ID)
			return err == nil && r.Status != StatusOffline
		})
		waitFor(t, "job taken", func() bool {
			waiting, err := c.WaitingJobs(ctx, []string{"docker"})
			return err == nil && !slices.ContainsFunc(waiting, func(j Job) bool { return j.ID == jobs[0].ID })
		})
		// Between jobs the runner is idle.
		waitFor(t, "runner idle", func() bool {
			r, err := c.GetRunner(ctx, reg.ID)
			return err == nil && r.Status == StatusIdle
		})

		// SIGTERM, as Kubernetes sends when deleting the pod, stops the runner.
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			t.Logf("runner exited: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("idle runner did not exit on SIGTERM")
		}

		listed, err := c.ListRunners(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(listed, func(r Runner) bool { return r.ID == reg.ID && r.Description == "live test" }) {
			t.Error("registration not listed")
		}
		if err := c.DeleteRunner(ctx, reg.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.GetRunner(ctx, reg.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleted runner: %v, want ErrNotFound", err)
		}
	})

	t.Run("ephemeral", func(t *testing.T) {
		if waiting, err := c.WaitingJobs(ctx, []string{"docker"}); err != nil {
			t.Fatal(err)
		} else if len(waiting) == 0 {
			t.Skip("needs another job waiting on the label docker")
		}
		reg := register(t, c, true)
		cmd := startRunner(t, runnerBin, baseURL, reg, "one-job", "--wait")

		// The runner runs one job and exits; Forgejo removes the registration.
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("one-job runner failed: %v", err)
			}
		case <-time.After(90 * time.Second):
			t.Fatal("one-job runner did not exit")
		}
		waitFor(t, "registration removed", func() bool {
			_, err := c.GetRunner(ctx, reg.ID)
			return errors.Is(err, ErrNotFound)
		})
	})
}

func register(t *testing.T, c *Client, ephemeral bool) *Registration {
	t.Helper()
	reg, err := c.RegisterRunner(t.Context(), "live-test", "live test", ephemeral)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.DeleteRunner(context.Background(), reg.ID) })
	return reg
}

func startRunner(t *testing.T, bin, baseURL string, reg *Registration, mode ...string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(reg.Token), 0o600); err != nil {
		t.Fatal(err)
	}
	configFile := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configFile, []byte("runner:\n  shutdown_timeout: 1m\ncache:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"--config", configFile}, mode...)
	args = append(args, "--url", baseURL, "--uuid", reg.UUID, "--token-url", "file://"+tokenFile, "--label", "docker:host")
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Second)
	}
	t.Logf("%s", what)
}
