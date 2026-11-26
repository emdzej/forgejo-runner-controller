package config

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]byte(`
forgejo:
  url: https://forgejo.example.org/
  tokenFile: /token
namespace: runners
pools:
  - name: docker
    labels: ["docker:docker://node:22", "ubuntu-latest"]
`))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Pools[0]
	switch {
	case cfg.Name != "default", cfg.Forgejo.URL != "https://forgejo.example.org", cfg.Forgejo.RunnerURL != "https://forgejo.example.org/":
		t.Errorf("unexpected defaults %+v", cfg)
	case p.IdleTimeout.Duration != 5*time.Minute, p.MaxPods != DefaultMaxPods, p.RunnerImage != DefaultRunnerImage:
		t.Errorf("unexpected pool defaults %+v", p)
	}
	if got := p.LabelNames(); !slices.Equal(got, []string{"docker", "ubuntu-latest"}) {
		t.Errorf("label names %v", got)
	}
}

func TestParseZeroIdleTimeout(t *testing.T) {
	cfg, err := Parse([]byte(`
forgejo: {url: "https://f.example", tokenFile: /t}
namespace: runners
pools: [{name: a, labels: [a], idleTimeout: 0s}]
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pools[0].IdleTimeout.Duration != 0 {
		t.Errorf("idleTimeout %v, want 0", cfg.Pools[0].IdleTimeout.Duration)
	}
}

func TestParseErrors(t *testing.T) {
	_, err := Parse([]byte(`
name: Bad_Name
forgejo: {url: "ftp://f.example"}
pools:
  - name: a
    labels: []
  - name: a
    labels: [":x"]
`))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"name \"Bad_Name\"", "forgejo.url", "tokenFile", "namespace", "pools[0].labels", "used twice", "invalid label"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
	if _, err := Parse([]byte("unknown: 1")); err == nil {
		t.Error("unknown fields are accepted")
	}
}

func TestExampleConfig(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "forgejo-runners")
	cfg, err := Load("../../deploy/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Namespace != "forgejo-runners" || cfg.Pools[0].IdleTimeout.Duration != 5*time.Minute {
		t.Errorf("unexpected example config %+v", cfg)
	}
}
