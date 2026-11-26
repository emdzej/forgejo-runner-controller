package controller

import (
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/emdzej/forgejo-runner-controller/internal/config"
	"github.com/emdzej/forgejo-runner-controller/internal/forgejo"
)

const (
	labelManagedBy  = "app.kubernetes.io/managed-by"
	managedByValue  = "forgejo-runner-controller"
	labelController = "forgejo-runner-controller/controller"
	labelPool       = "forgejo-runner-controller/pool"

	annotationRunnerID  = "forgejo-runner-controller/runner-id"
	annotationIdleSince = "forgejo-runner-controller/idle-since"

	// finalizer keeps a pod until its runner registration has been removed from Forgejo.
	finalizer = "forgejo-runner-controller/runner-registration"

	runnerContainer = "runner"
	dindContainer   = "dind"

	secretMount  = "/etc/forgejo-runner"
	dockerSocket = "/run/docker/docker.sock"
	runnerUID    = 1000
)

// runnerConfig returns the forgejo-runner configuration of a pool.
func runnerConfig(pool *config.Pool) string {
	if pool.RunnerConfig != "" {
		return pool.RunnerConfig
	}
	// The cache is off: it would live in the pod and be lost with it. Point
	// cache.external_server at a shared cache server with runnerConfig instead.
	return fmt.Sprintf(`log:
  level: info
runner:
  capacity: 1
  shutdown_timeout: %s
cache:
  enabled: false
container:
  docker_host: "-"
`, pool.ShutdownTimeout.Duration)
}

// buildPod returns the pod running the runner with the given registration, and the
// secret holding its token and configuration.
func buildPod(cfg *config.Config, pool *config.Pool, name string, reg *forgejo.Registration) (*corev1.Pod, *corev1.Secret) {
	labels := map[string]string{
		"app.kubernetes.io/name": "forgejo-runner",
		labelManagedBy:           managedByValue,
		labelController:          cfg.Name,
		labelPool:                pool.Name,
	}
	for k, v := range pool.PodLabels {
		if _, ok := labels[k]; !ok {
			labels[k] = v
		}
	}
	annotations := map[string]string{}
	for k, v := range pool.PodAnnotations {
		annotations[k] = v
	}
	annotations[annotationRunnerID] = strconv.FormatInt(reg.ID, 10)

	args := []string{"forgejo-runner", "--config", secretMount + "/config.yaml"}
	if pool.Ephemeral {
		args = append(args, "one-job", "--wait")
	} else {
		args = append(args, "daemon")
	}
	args = append(args,
		"--url", cfg.Forgejo.RunnerURL,
		"--uuid", reg.UUID,
		"--token-url", "file://"+secretMount+"/token",
	)
	for _, l := range pool.Labels {
		args = append(args, "--label", l)
	}

	socketMount := corev1.VolumeMount{Name: "docker-socket", MountPath: "/run/docker"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   cfg.Namespace,
			Labels:      labels,
			Annotations: annotations,
			Finalizers:  []string{finalizer},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To(int64(pool.ShutdownTimeout.Seconds()) + 60),
			NodeSelector:                  pool.NodeSelector,
			Tolerations:                   pool.Tolerations,
			// The Docker daemon is a native sidecar: it is ready before the runner starts
			// and stops after the runner has exited.
			InitContainers: []corev1.Container{{
				Name:          dindContainer,
				Image:         pool.DindImage,
				RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
				Args:          []string{"dockerd", "--host=unix://" + dockerSocket, "--group=" + strconv.Itoa(runnerUID)},
				Env: []corev1.EnvVar{
					{Name: "DOCKER_TLS_CERTDIR", Value: ""},
					{Name: "DOCKER_HOST", Value: "unix://" + dockerSocket},
				},
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
				Resources:       pool.DindResources,
				StartupProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						Exec: &corev1.ExecAction{Command: []string{"docker", "info"}},
					},
					PeriodSeconds:    2,
					FailureThreshold: 90,
				},
				VolumeMounts: []corev1.VolumeMount{
					socketMount,
					{Name: "docker-data", MountPath: "/var/lib/docker"},
				},
			}},
			Containers: []corev1.Container{{
				Name:  runnerContainer,
				Image: pool.RunnerImage,
				Args:  args,
				Env:   []corev1.EnvVar{{Name: "DOCKER_HOST", Value: "unix://" + dockerSocket}},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:                ptr.To(int64(runnerUID)),
					RunAsGroup:               ptr.To(int64(runnerUID)),
					RunAsNonRoot:             ptr.To(true),
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: pool.RunnerResources,
				VolumeMounts: []corev1.VolumeMount{
					socketMount,
					{Name: "runner-data", MountPath: "/data"},
					{Name: "runner-secret", MountPath: secretMount, ReadOnly: true},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "docker-socket", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "docker-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "runner-data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "runner-secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName:  name,
					DefaultMode: ptr.To(int32(0o440)),
				}}},
			},
			SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(int64(runnerUID))},
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cfg.Namespace,
			Labels: map[string]string{
				labelManagedBy:  managedByValue,
				labelController: cfg.Name,
				labelPool:       pool.Name,
			},
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"token":       reg.Token,
			"config.yaml": runnerConfig(pool),
		},
	}
	return pod, secret
}
