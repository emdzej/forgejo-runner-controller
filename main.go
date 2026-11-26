// Command forgejo-runner-controller starts Forgejo Actions runners as Kubernetes pods
// when jobs are waiting, and removes them once they are idle.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/emdzej/forgejo-runner-controller/internal/config"
	"github.com/emdzej/forgejo-runner-controller/internal/controller"
	"github.com/emdzej/forgejo-runner-controller/internal/forgejo"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "/etc/forgejo-runner-controller/config.yaml", "configuration file")
	kubeconfig := flag.String("kubeconfig", "", "kubeconfig file; in-cluster configuration is used when empty")
	logLevel := flag.String("log-level", "info", "log level: debug, info, warn or error")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return nil
	}

	var level slog.Level
	if err := level.UnmarshalText([]byte(*logLevel)); err != nil {
		return fmt.Errorf("invalid -log-level: %w", err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	var restConfig *rest.Config
	if *kubeconfig != "" {
		restConfig, err = clientcmd.BuildConfigFromFlags("", *kubeconfig)
	} else {
		restConfig, err = rest.InClusterConfig()
	}
	if err != nil {
		return fmt.Errorf("kubernetes configuration: %w", err)
	}
	kube, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}

	fj := forgejo.New(cfg.Forgejo.URL, cfg.Forgejo.TokenFile, &http.Client{Timeout: 30 * time.Second})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log.Info("starting", "version", version, "controller", cfg.Name, "namespace", cfg.Namespace, "pools", len(cfg.Pools))
	controller.New(cfg, fj, kube, log).Run(ctx)
	log.Info("stopped")
	return nil
}
