package controller

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/emdzej/forgejo-runner-controller/internal/config"
	"github.com/emdzej/forgejo-runner-controller/internal/forgejo"
)

func TestBuildPod(t *testing.T) {
	cfg, err := config.Parse([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	pod, secret := buildPod(cfg, &cfg.Pools[0], "runner-home-docker-1", &forgejo.Registration{ID: 7, UUID: "u-1", Token: "tok"})

	runner := pod.Spec.Containers[0]
	want := "forgejo-runner --config /etc/forgejo-runner/config.yaml daemon --url http://forgejo-http.forgejo:3000 --uuid u-1 " +
		"--token-url file:///etc/forgejo-runner/token --label docker:docker://node:22-bookworm --label ubuntu-latest:docker://node:22-bookworm"
	if got := strings.Join(runner.Args, " "); got != want {
		t.Errorf("runner args\n got %s\nwant %s", got, want)
	}
	if *runner.SecurityContext.RunAsUser != runnerUID || *runner.SecurityContext.AllowPrivilegeEscalation {
		t.Error("runner container is not unprivileged")
	}

	dind := pod.Spec.InitContainers[0]
	if *dind.RestartPolicy != corev1.ContainerRestartPolicyAlways || !*dind.SecurityContext.Privileged || dind.StartupProbe == nil {
		t.Error("dind is not a privileged native sidecar with a startup probe")
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever || *pod.Spec.TerminationGracePeriodSeconds != 3*3600+60 {
		t.Error("unexpected restart policy or grace period")
	}
	if *pod.Spec.AutomountServiceAccountToken {
		t.Error("jobs must not get a Kubernetes token")
	}
	if pod.Annotations[annotationRunnerID] != "7" || !slices.Contains(pod.Finalizers, finalizer) {
		t.Error("missing runner annotation or finalizer")
	}
	conf := secret.StringData["config.yaml"]
	if !strings.Contains(conf, "shutdown_timeout: 3h0m0s") || !strings.Contains(conf, "enabled: false") {
		t.Errorf("runner config:\n%s", conf)
	}
}
