// Package controller starts runner pods for waiting Forgejo Actions jobs and removes
// them once they have been idle for a while.
package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/emdzej/forgejo-runner-controller/internal/config"
	"github.com/emdzej/forgejo-runner-controller/internal/forgejo"
)

// Forgejo is the part of the Forgejo API the controller uses.
type Forgejo interface {
	WaitingJobs(ctx context.Context, labels []string) ([]forgejo.Job, error)
	RegisterRunner(ctx context.Context, name, description string, ephemeral bool) (*forgejo.Registration, error)
	GetRunner(ctx context.Context, id int64) (*forgejo.Runner, error)
	ListRunners(ctx context.Context) ([]forgejo.Runner, error)
	DeleteRunner(ctx context.Context, id int64) error
}

// Controller reconciles runner pods with the jobs waiting in Forgejo.
type Controller struct {
	cfg     *config.Config
	forgejo Forgejo
	kube    kubernetes.Interface
	log     *slog.Logger
	now     func() time.Time
}

// New returns a controller.
func New(cfg *config.Config, fj Forgejo, kube kubernetes.Interface, log *slog.Logger) *Controller {
	return &Controller{cfg: cfg, forgejo: fj, kube: kube, log: log, now: time.Now}
}

// Run reconciles every poll interval until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(c.cfg.PollInterval.Duration)
	defer ticker.Stop()
	for {
		if err := c.Reconcile(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("reconcile failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// runnerDescription marks the runner registrations created by this controller.
func (c *Controller) runnerDescription() string {
	return "managed by forgejo-runner-controller " + c.cfg.Name
}

// podState is what a pod contributes to its pool.
type podState int

const (
	// stateStarting pods have no runner online yet; they will take a job soon.
	stateStarting podState = iota
	// stateIdle pods have a runner online without a job.
	stateIdle
	// stateBusy pods are running a job.
	stateBusy
	// stateStopping pods are being removed; they take no more jobs.
	stateStopping
)

type poolCount struct {
	total     int // pods that still use resources, including stopping ones
	available int // starting and idle pods, which will take the next waiting jobs
}

// Reconcile runs one round: it updates existing pods, removes leftover registrations
// and starts pods for jobs no runner will take.
func (c *Controller) Reconcile(ctx context.Context) error {
	pods, err := c.kube.CoreV1().Pods(c.cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{labelManagedBy: managedByValue, labelController: c.cfg.Name}).String(),
	})
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}

	var errs []error
	counts := map[string]*poolCount{}
	for _, p := range c.cfg.Pools {
		counts[p.Name] = &poolCount{}
	}
	referenced := map[int64]bool{}
	total := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if id, err := runnerID(pod); err == nil {
			referenced[id] = true
		}
		state, err := c.reconcilePod(ctx, pod)
		if err != nil {
			errs = append(errs, fmt.Errorf("pod %s: %w", pod.Name, err))
		}
		total++
		if count, ok := counts[pod.Labels[labelPool]]; ok {
			count.total++
			if state == stateStarting || state == stateIdle {
				count.available++
			}
		}
	}

	if err := c.removeLeftoverRunners(ctx, referenced); err != nil {
		errs = append(errs, err)
	}

	// A job goes to the first pool that can run it.
	assigned := map[int64]bool{}
	for i := range c.cfg.Pools {
		pool := &c.cfg.Pools[i]
		jobs, err := c.forgejo.WaitingJobs(ctx, pool.LabelNames())
		if err != nil {
			errs = append(errs, fmt.Errorf("pool %s: list jobs: %w", pool.Name, err))
			continue
		}
		waiting := 0
		for _, j := range jobs {
			if !assigned[j.ID] {
				assigned[j.ID] = true
				waiting++
			}
		}
		count := counts[pool.Name]
		start := min(waiting-count.available, pool.MaxPods-count.total, c.cfg.MaxPods-total)
		for range max(start, 0) {
			if err := c.startPod(ctx, pool); err != nil {
				errs = append(errs, fmt.Errorf("pool %s: %w", pool.Name, err))
				break
			}
			count.total++
			total++
		}
		if waiting > count.available && start < waiting-count.available {
			c.log.Info("pod limit reached", "pool", pool.Name, "waiting", waiting, "pods", count.total)
		}
	}
	return errors.Join(errs...)
}

// reconcilePod brings one pod forward in its life cycle and reports its state.
func (c *Controller) reconcilePod(ctx context.Context, pod *corev1.Pod) (podState, error) {
	pool := c.pool(pod.Labels[labelPool])
	id, idErr := runnerID(pod)

	if pod.DeletionTimestamp != nil {
		// The runner finishes a job it already took before it exits; only then may its
		// registration go.
		if runnerRunning(pod) {
			return stateStopping, nil
		}
		if idErr == nil {
			if err := c.forgejo.DeleteRunner(ctx, id); err != nil {
				return stateStopping, fmt.Errorf("delete runner %d: %w", id, err)
			}
		}
		return stateStopping, c.removeFinalizer(ctx, pod)
	}

	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		c.log.Info("runner pod finished", "pod", pod.Name, "phase", pod.Status.Phase)
		return stateStopping, c.deletePod(ctx, pod)
	}
	if pool == nil || idErr != nil {
		c.log.Warn("removing pod of unknown pool or without runner", "pod", pod.Name)
		return stateStopping, c.deletePod(ctx, pod)
	}

	runner, err := c.forgejo.GetRunner(ctx, id)
	switch {
	case errors.Is(err, forgejo.ErrNotFound):
		// An ephemeral runner is removed by Forgejo after its job, and the pod exits.
		if pool.Ephemeral {
			return stateStopping, nil
		}
		c.log.Warn("runner registration disappeared, removing pod", "pod", pod.Name, "runner", id)
		return stateStopping, c.deletePod(ctx, pod)
	case err != nil:
		// Without the status, assume the pod is busy: it is neither removed nor counted
		// as available.
		return stateBusy, fmt.Errorf("get runner %d: %w", id, err)
	}

	switch runner.Status {
	case forgejo.StatusActive:
		return stateBusy, c.setIdleSince(ctx, pod, nil)
	case forgejo.StatusIdle:
		since, ok := idleSince(pod)
		if !ok {
			now := c.now()
			return stateIdle, c.setIdleSince(ctx, pod, &now)
		}
		if c.now().Sub(since) >= pool.IdleTimeout.Duration {
			c.log.Info("removing idle runner pod", "pod", pod.Name, "idle", c.now().Sub(since).Round(time.Second))
			return stateStopping, c.deletePod(ctx, pod)
		}
		return stateIdle, nil
	default: // offline
		if _, ok := idleSince(pod); ok {
			// The runner was online and is gone; its pod will not take jobs any more.
			c.log.Warn("runner went offline, removing pod", "pod", pod.Name)
			return stateStopping, c.deletePod(ctx, pod)
		}
		if c.now().Sub(pod.CreationTimestamp.Time) >= pool.StartupTimeout.Duration {
			c.log.Warn("runner did not come online, removing pod", "pod", pod.Name)
			return stateStopping, c.deletePod(ctx, pod)
		}
		return stateStarting, nil
	}
}

// startPod registers a runner and starts its pod.
func (c *Controller) startPod(ctx context.Context, pool *config.Pool) error {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	name := fmt.Sprintf("runner-%s-%s-%s", c.cfg.Name, pool.Name, hex.EncodeToString(suffix))

	reg, err := c.forgejo.RegisterRunner(ctx, name, c.runnerDescription(), pool.Ephemeral)
	if err != nil {
		return fmt.Errorf("register runner: %w", err)
	}
	pod, secret := buildPod(c.cfg, pool, name, reg)
	created, err := c.kube.CoreV1().Pods(c.cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		if delErr := c.forgejo.DeleteRunner(ctx, reg.ID); delErr != nil {
			err = errors.Join(err, fmt.Errorf("delete runner %d: %w", reg.ID, delErr))
		}
		return fmt.Errorf("create pod: %w", err)
	}
	// The secret belongs to the pod, so Kubernetes removes it with the pod.
	secret.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "v1",
		Kind:       "Pod",
		Name:       created.Name,
		UID:        created.UID,
	}}
	if _, err := c.kube.CoreV1().Secrets(c.cfg.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		return errors.Join(fmt.Errorf("create secret: %w", err), c.deletePod(ctx, created))
	}
	c.log.Info("started runner pod", "pod", name, "pool", pool.Name, "runner", reg.ID)
	return nil
}

// removeLeftoverRunners deletes registrations of this controller that no pod uses, e.g.
// because the controller stopped between registering a runner and creating its pod.
func (c *Controller) removeLeftoverRunners(ctx context.Context, referenced map[int64]bool) error {
	runners, err := c.forgejo.ListRunners(ctx)
	if err != nil {
		return fmt.Errorf("list runners: %w", err)
	}
	var errs []error
	for _, r := range runners {
		if r.Description != c.runnerDescription() || referenced[r.ID] {
			continue
		}
		c.log.Info("removing leftover runner registration", "runner", r.ID, "name", r.Name)
		if err := c.forgejo.DeleteRunner(ctx, r.ID); err != nil {
			errs = append(errs, fmt.Errorf("delete runner %d: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (c *Controller) pool(name string) *config.Pool {
	for i := range c.cfg.Pools {
		if c.cfg.Pools[i].Name == name {
			return &c.cfg.Pools[i]
		}
	}
	return nil
}

func (c *Controller) deletePod(ctx context.Context, pod *corev1.Pod) error {
	err := c.kube.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Controller) removeFinalizer(ctx context.Context, pod *corev1.Pod) error {
	if !slices.Contains(pod.Finalizers, finalizer) {
		return nil
	}
	remaining := slices.DeleteFunc(slices.Clone(pod.Finalizers), func(f string) bool { return f == finalizer })
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"finalizers":      remaining,
		"resourceVersion": pod.ResourceVersion,
	}})
	if err != nil {
		return err
	}
	_, err = c.kube.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// setIdleSince records when the runner was first seen idle; nil clears it.
func (c *Controller) setIdleSince(ctx context.Context, pod *corev1.Pod, since *time.Time) error {
	_, has := pod.Annotations[annotationIdleSince]
	if since == nil && !has {
		return nil
	}
	var value any
	if since != nil {
		value = since.UTC().Format(time.RFC3339)
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]any{annotationIdleSince: value},
	}})
	if err != nil {
		return err
	}
	_, err = c.kube.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, types.MergePatchType, patch, metav1.PatchOptions{})
	return err
}

func runnerID(pod *corev1.Pod) (int64, error) {
	return strconv.ParseInt(pod.Annotations[annotationRunnerID], 10, 64)
}

func idleSince(pod *corev1.Pod) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, pod.Annotations[annotationIdleSince])
	return t, err == nil
}

// runnerRunning reports whether the runner container may still be running.
func runnerRunning(pod *corev1.Pod) bool {
	if pod.Spec.NodeName == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == runnerContainer {
			return s.State.Terminated == nil
		}
	}
	// The runner container has not started yet, but the kubelet might be starting it.
	return pod.Status.Phase == corev1.PodRunning
}
