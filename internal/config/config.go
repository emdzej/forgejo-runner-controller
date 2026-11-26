// Package config loads the controller configuration.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	DefaultRunnerImage     = "data.forgejo.org/forgejo/runner:13"
	DefaultDindImage       = "docker.io/library/docker:dind"
	DefaultPollInterval    = 10 * time.Second
	DefaultIdleTimeout     = 5 * time.Minute
	DefaultStartupTimeout  = 10 * time.Minute
	DefaultShutdownTimeout = 3 * time.Hour
	DefaultMaxPods         = 10
)

// Config is the controller configuration, usually mounted from a ConfigMap.
type Config struct {
	// Name identifies this controller. It is recorded on the runner registrations and pods
	// it creates, so several controllers can share a Forgejo instance or a namespace.
	Name string `json:"name"`
	// Forgejo is the instance whose jobs are served.
	Forgejo Forgejo `json:"forgejo"`
	// Namespace where runner pods are created. Defaults to $POD_NAMESPACE.
	Namespace string `json:"namespace"`
	// PollInterval is how often Forgejo is asked for waiting jobs.
	PollInterval metav1.Duration `json:"pollInterval"`
	// MaxPods limits the runner pods across all pools.
	MaxPods int `json:"maxPods"`
	// Pools are groups of identical runners; a job goes to the first pool whose labels
	// cover all of the job's runs-on labels.
	Pools []Pool `json:"pools"`
}

// Forgejo holds the connection to the Forgejo instance.
type Forgejo struct {
	// URL of the instance, e.g. https://forgejo.example.org.
	URL string `json:"url"`
	// RunnerURL is the URL runner pods use to reach Forgejo, if different from URL
	// (e.g. an in-cluster service). Defaults to URL.
	RunnerURL string `json:"runnerURL"`
	// TokenFile contains an access token of a site administrator with the
	// write:admin scope. It is re-read on every use, so it can be rotated.
	TokenFile string `json:"tokenFile"`
}

// Pool describes one kind of runner pod.
type Pool struct {
	// Name of the pool: lowercase letters, digits and dashes, at most 30 characters.
	Name string `json:"name"`
	// Labels the runners declare, in forgejo-runner syntax, e.g.
	// "docker:docker://node:22-bookworm".
	Labels []string `json:"labels"`
	// MaxPods limits the runner pods of this pool.
	MaxPods int `json:"maxPods"`
	// IdleTimeout is how long a runner may wait for its next job before its pod is
	// removed. Zero removes a pod as soon as it is idle.
	IdleTimeout *metav1.Duration `json:"idleTimeout"`
	// StartupTimeout is how long a pod may take to come online before it is replaced.
	StartupTimeout metav1.Duration `json:"startupTimeout"`
	// ShutdownTimeout is how long a running job may continue after its pod was asked to
	// stop before it is cancelled.
	ShutdownTimeout metav1.Duration `json:"shutdownTimeout"`
	// Ephemeral runs exactly one job per pod, with a fresh Docker daemon for every job.
	// The pod waits up to IdleTimeout for that job.
	Ephemeral bool `json:"ephemeral"`
	// RunnerImage is the forgejo-runner image.
	RunnerImage string `json:"runnerImage"`
	// DindImage is the Docker-in-Docker image that runs the job containers.
	DindImage string `json:"dindImage"`
	// RunnerConfig replaces the generated forgejo-runner configuration file. It must not
	// define server connections; the controller passes those on the command line.
	RunnerConfig string `json:"runnerConfig"`
	// RunnerResources are the resources of the runner container.
	RunnerResources corev1.ResourceRequirements `json:"runnerResources"`
	// DindResources are the resources of the Docker daemon, which runs the jobs.
	DindResources corev1.ResourceRequirements `json:"dindResources"`
	NodeSelector  map[string]string           `json:"nodeSelector"`
	Tolerations   []corev1.Toleration         `json:"tolerations"`
	// PodLabels and PodAnnotations are added to the runner pods.
	PodLabels      map[string]string `json:"podLabels"`
	PodAnnotations map[string]string `json:"podAnnotations"`
}

// LabelNames returns the label names without their execution environment.
func (p *Pool) LabelNames() []string {
	names := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		name, _, _ := strings.Cut(l, ":")
		names = append(names, name)
	}
	return names
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,28}[a-z0-9])?$`)

// Load reads and validates the configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse parses and validates a configuration, filling in defaults.
func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.setDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) setDefaults() {
	if c.Name == "" {
		c.Name = "default"
	}
	if c.Namespace == "" {
		c.Namespace = os.Getenv("POD_NAMESPACE")
	}
	if c.Forgejo.RunnerURL == "" {
		c.Forgejo.RunnerURL = c.Forgejo.URL
	}
	c.Forgejo.URL = strings.TrimSuffix(c.Forgejo.URL, "/")
	if c.PollInterval.Duration == 0 {
		c.PollInterval.Duration = DefaultPollInterval
	}
	if c.MaxPods == 0 {
		c.MaxPods = DefaultMaxPods
	}
	for i := range c.Pools {
		p := &c.Pools[i]
		if p.MaxPods == 0 {
			p.MaxPods = c.MaxPods
		}
		if p.IdleTimeout == nil {
			p.IdleTimeout = &metav1.Duration{Duration: DefaultIdleTimeout}
		}
		if p.StartupTimeout.Duration == 0 {
			p.StartupTimeout.Duration = DefaultStartupTimeout
		}
		if p.ShutdownTimeout.Duration == 0 {
			p.ShutdownTimeout.Duration = DefaultShutdownTimeout
		}
		if p.RunnerImage == "" {
			p.RunnerImage = DefaultRunnerImage
		}
		if p.DindImage == "" {
			p.DindImage = DefaultDindImage
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	if !nameRE.MatchString(c.Name) {
		errs = append(errs, fmt.Errorf("name %q: use lowercase letters, digits and dashes, at most 30 characters", c.Name))
	}
	for _, u := range []struct{ field, value string }{{"forgejo.url", c.Forgejo.URL}, {"forgejo.runnerURL", c.Forgejo.RunnerURL}} {
		if parsed, err := url.Parse(u.value); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			errs = append(errs, fmt.Errorf("%s: an http(s) URL is required", u.field))
		}
	}
	if c.Forgejo.TokenFile == "" {
		errs = append(errs, errors.New("forgejo.tokenFile is required"))
	}
	if c.Namespace == "" {
		errs = append(errs, errors.New("namespace is required (or set POD_NAMESPACE)"))
	}
	if c.MaxPods < 0 {
		errs = append(errs, errors.New("maxPods must not be negative"))
	}
	if len(c.Pools) == 0 {
		errs = append(errs, errors.New("at least one pool is required"))
	}
	seen := map[string]bool{}
	for i, p := range c.Pools {
		prefix := fmt.Sprintf("pools[%d]", i)
		if !nameRE.MatchString(p.Name) {
			errs = append(errs, fmt.Errorf("%s.name %q: use lowercase letters, digits and dashes, at most 30 characters", prefix, p.Name))
		} else if seen[p.Name] {
			errs = append(errs, fmt.Errorf("%s.name %q is used twice", prefix, p.Name))
		}
		seen[p.Name] = true
		if len(p.Labels) == 0 {
			errs = append(errs, fmt.Errorf("%s.labels: at least one label is required", prefix))
		}
		for _, l := range p.Labels {
			if name, _, _ := strings.Cut(l, ":"); name == "" || strings.Contains(name, ",") {
				errs = append(errs, fmt.Errorf("%s.labels: invalid label %q", prefix, l))
			}
		}
		if p.MaxPods < 0 {
			errs = append(errs, fmt.Errorf("%s.maxPods must not be negative", prefix))
		}
		if p.IdleTimeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("%s.idleTimeout must not be negative", prefix))
		}
	}
	return errors.Join(errs...)
}
