package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/emdzej/forgejo-runner-controller/internal/config"
	"github.com/emdzej/forgejo-runner-controller/internal/forgejo"
)

type fakeForgejo struct {
	jobs    []forgejo.Job
	runners map[int64]*forgejo.Runner
	nextID  int64
	deleted []int64
	// queries records the labels of each WaitingJobs call.
	queries [][]string
}

func newFakeForgejo() *fakeForgejo {
	return &fakeForgejo{runners: map[int64]*forgejo.Runner{}, nextID: 100}
}

func (f *fakeForgejo) WaitingJobs(_ context.Context, labels []string) ([]forgejo.Job, error) {
	f.queries = append(f.queries, labels)
	var out []forgejo.Job
	for _, j := range f.jobs {
		// like Forgejo: every runs-on label must be among the given labels
		ok := len(j.RunsOn) > 0
		for _, l := range j.RunsOn {
			ok = ok && slices.Contains(labels, l)
		}
		if ok {
			out = append(out, j)
		}
	}
	return out, nil
}

func (f *fakeForgejo) RegisterRunner(_ context.Context, name, description string, ephemeral bool) (*forgejo.Registration, error) {
	f.nextID++
	f.runners[f.nextID] = &forgejo.Runner{ID: f.nextID, Name: name, Description: description, Ephemeral: ephemeral, Status: forgejo.StatusOffline}
	return &forgejo.Registration{ID: f.nextID, UUID: fmt.Sprintf("uuid-%d", f.nextID), Token: "secret-token"}, nil
}

func (f *fakeForgejo) GetRunner(_ context.Context, id int64) (*forgejo.Runner, error) {
	r, ok := f.runners[id]
	if !ok {
		return nil, forgejo.ErrNotFound
	}
	return r, nil
}

func (f *fakeForgejo) ListRunners(context.Context) ([]forgejo.Runner, error) {
	var out []forgejo.Runner
	for _, r := range f.runners {
		out = append(out, *r)
	}
	return out, nil
}

func (f *fakeForgejo) DeleteRunner(_ context.Context, id int64) error {
	delete(f.runners, id)
	f.deleted = append(f.deleted, id)
	return nil
}

type testEnv struct {
	t    *testing.T
	ctrl *Controller
	fj   *fakeForgejo
	kube *fake.Clientset
	now  time.Time
}

const testConfig = `
name: home
forgejo:
  url: https://forgejo.example.org
  runnerURL: http://forgejo-http.forgejo:3000
  tokenFile: /token
namespace: runners
maxPods: 5
pools:
  - name: docker
    labels: ["docker:docker://node:22-bookworm", "ubuntu-latest:docker://node:22-bookworm"]
    maxPods: 3
  - name: big
    labels: ["docker:docker://node:22-bookworm", "big:docker://node:22-bookworm"]
    idleTimeout: 0s
`

func newTestEnv(t *testing.T, cfgYAML string) *testEnv {
	t.Helper()
	cfg, err := config.Parse([]byte(cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	env := &testEnv{t: t, fj: newFakeForgejo(), kube: fake.NewClientset(), now: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)}
	env.ctrl = New(cfg, env.fj, env.kube, slog.New(slog.NewTextHandler(io.Discard, nil)))
	env.ctrl.now = func() time.Time { return env.now }
	// like the API server, set the creation time of new pods
	env.kube.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		pod.CreationTimestamp = metav1.NewTime(env.now)
		return false, nil, nil
	})
	return env
}

func (e *testEnv) reconcile() {
	e.t.Helper()
	if err := e.ctrl.Reconcile(context.Background()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) pods() []corev1.Pod {
	e.t.Helper()
	list, err := e.kube.CoreV1().Pods("runners").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return list.Items
}

func (e *testEnv) podsOfPool(pool string) []corev1.Pod {
	var out []corev1.Pod
	for _, p := range e.pods() {
		if p.Labels[labelPool] == pool {
			out = append(out, p)
		}
	}
	return out
}

func (e *testEnv) runnerOf(pod corev1.Pod) *forgejo.Runner {
	e.t.Helper()
	id, err := runnerID(&pod)
	if err != nil {
		e.t.Fatal(err)
	}
	r := e.fj.runners[id]
	if r == nil {
		e.t.Fatalf("pod %s: runner %d is not registered", pod.Name, id)
	}
	return r
}

func job(id int64, runsOn ...string) forgejo.Job {
	return forgejo.Job{ID: id, RunsOn: runsOn, Status: forgejo.JobStatusWaiting}
}

func TestStartsPodsForWaitingJobs(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker"), job(2, "ubuntu-latest"), job(3, "big")}
	env.reconcile()

	// jobs 1 and 2 go to the first pool, job 3 only fits the second
	if n := len(env.podsOfPool("docker")); n != 2 {
		t.Errorf("docker pool: %d pods, want 2", n)
	}
	if n := len(env.podsOfPool("big")); n != 1 {
		t.Errorf("big pool: %d pods, want 1", n)
	}
	if got := env.fj.queries[0]; !slices.Equal(got, []string{"docker", "ubuntu-latest"}) {
		t.Errorf("queried labels %v", got)
	}

	pod := env.podsOfPool("docker")[0]
	runner := env.runnerOf(pod)
	if runner.Ephemeral || runner.Description != "managed by forgejo-runner-controller home" {
		t.Errorf("unexpected registration %+v", runner)
	}
	if !slices.Contains(pod.Finalizers, finalizer) {
		t.Error("pod has no finalizer")
	}
	secret, err := env.kube.CoreV1().Secrets("runners").Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if secret.StringData["token"] != "secret-token" || len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Name != pod.Name {
		t.Errorf("unexpected secret %+v", secret)
	}

	// pods that are starting count as capacity: no more pods for the same jobs
	env.reconcile()
	if n := len(env.pods()); n != 3 {
		t.Errorf("%d pods after second round, want 3", n)
	}
}

func TestIdleRunnersTakeJobsFirst(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker")}
	env.reconcile()
	env.runnerOf(env.pods()[0]).Status = forgejo.StatusIdle

	env.fj.jobs = []forgejo.Job{job(2, "docker"), job(3, "docker")}
	env.reconcile()
	if n := len(env.pods()); n != 2 {
		t.Errorf("%d pods, want 2 (one idle, one new)", n)
	}
}

func TestPodLimits(t *testing.T) {
	env := newTestEnv(t, testConfig)
	for i := range int64(10) {
		env.fj.jobs = append(env.fj.jobs, job(i, "docker"), job(100+i, "big"))
	}
	env.reconcile()
	if n := len(env.podsOfPool("docker")); n != 3 {
		t.Errorf("docker pool: %d pods, want the pool limit 3", n)
	}
	if n := len(env.pods()); n != 5 {
		t.Errorf("%d pods, want the global limit 5", n)
	}
}

func TestIdleTimeout(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker")}
	env.reconcile()
	env.fj.jobs = nil
	runner := env.runnerOf(env.pods()[0])

	// a job runs, then the runner waits for the next one
	runner.Status = forgejo.StatusActive
	env.reconcile()
	runner.Status = forgejo.StatusIdle
	env.reconcile()
	if _, ok := idleSince(&env.pods()[0]); !ok {
		t.Fatal("idle time not recorded")
	}

	// a short pause between jobs keeps the pod
	env.now = env.now.Add(4 * time.Minute)
	env.reconcile()
	runner.Status = forgejo.StatusActive
	env.reconcile()
	if _, ok := idleSince(&env.pods()[0]); ok {
		t.Fatal("idle time not cleared when busy again")
	}

	// once idle for the whole timeout, the pod goes
	runner.Status = forgejo.StatusIdle
	env.reconcile()
	env.now = env.now.Add(5 * time.Minute)
	env.reconcile()
	if n := len(env.pods()); n != 0 {
		t.Errorf("%d pods, want the idle pod removed", n)
	}
}

func TestZeroIdleTimeoutRemovesAtOnce(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "big")}
	env.reconcile()
	env.fj.jobs = nil
	env.runnerOf(env.pods()[0]).Status = forgejo.StatusIdle
	env.reconcile() // records the idle time
	env.reconcile()
	if n := len(env.pods()); n != 0 {
		t.Errorf("%d pods, want 0", n)
	}
}

func TestStartupTimeout(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker")}
	env.reconcile()
	old := env.pods()[0].Name

	env.now = env.now.Add(11 * time.Minute)
	env.reconcile()
	pods := env.pods()
	if len(pods) != 1 || pods[0].Name == old {
		t.Errorf("want the stuck pod replaced, got %v", pods)
	}
}

func TestDeletedPodRemovesRegistrationAfterRunnerStopped(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker")}
	env.reconcile()
	env.fj.jobs = nil
	pod := env.pods()[0]
	id, _ := runnerID(&pod)

	// the pod is being deleted while its runner still runs a job
	now := metav1.NewTime(env.now)
	pod.DeletionTimestamp = &now
	pod.Spec.NodeName = "node1"
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: runnerContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	if _, err := env.kube.CoreV1().Pods("runners").Update(context.Background(), &pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	env.reconcile()
	if slices.Contains(env.fj.deleted, id) {
		t.Fatal("registration removed while the runner is running")
	}
	if !slices.Contains(env.pods()[0].Finalizers, finalizer) {
		t.Fatal("finalizer removed while the runner is running")
	}

	// the runner has finished
	pod = env.pods()[0]
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	if _, err := env.kube.CoreV1().Pods("runners").Update(context.Background(), &pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	env.reconcile()
	if !slices.Contains(env.fj.deleted, id) {
		t.Error("registration not removed")
	}
	if pods := env.pods(); len(pods) == 1 && slices.Contains(pods[0].Finalizers, finalizer) {
		t.Error("finalizer not removed")
	}
}

func TestFinishedPodIsDeleted(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.jobs = []forgejo.Job{job(1, "docker")}
	env.reconcile()
	env.fj.jobs = nil
	pod := env.pods()[0]
	pod.Status.Phase = corev1.PodFailed
	if _, err := env.kube.CoreV1().Pods("runners").Update(context.Background(), &pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	env.reconcile()
	if n := len(env.pods()); n != 0 {
		t.Errorf("%d pods, want the failed pod deleted", n)
	}
}

func TestLeftoverRegistrationsAreRemoved(t *testing.T) {
	env := newTestEnv(t, testConfig)
	env.fj.runners[1] = &forgejo.Runner{ID: 1, Description: "managed by forgejo-runner-controller home"}
	env.fj.runners[2] = &forgejo.Runner{ID: 2, Description: "managed by forgejo-runner-controller other"}
	env.fj.runners[3] = &forgejo.Runner{ID: 3, Description: "static runner"}
	env.reconcile()
	if !slices.Equal(env.fj.deleted, []int64{1}) {
		t.Errorf("deleted %v, want only the leftover of this controller", env.fj.deleted)
	}
}

func TestEphemeralPool(t *testing.T) {
	env := newTestEnv(t, testConfig+`
  - name: clean
    labels: ["clean:docker://alpine"]
    ephemeral: true
`)
	env.fj.jobs = []forgejo.Job{job(1, "clean")}
	env.reconcile()
	pod := env.podsOfPool("clean")[0]
	if !env.runnerOf(pod).Ephemeral {
		t.Error("registration is not ephemeral")
	}
	args := strings.Join(pod.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, " one-job --wait ") {
		t.Errorf("runner args %q", args)
	}

	// Forgejo removes the registration after the job; the pod is left to exit
	id, _ := runnerID(&pod)
	delete(env.fj.runners, id)
	env.fj.jobs = nil
	env.reconcile()
	if n := len(env.pods()); n != 1 {
		t.Errorf("%d pods, want the exiting pod kept", n)
	}
}
