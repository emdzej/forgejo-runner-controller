# forgejo-runner-controller

Runs Forgejo Actions jobs in on-demand Kubernetes pods instead of long-lived runners.
When jobs are waiting, the controller starts runner pods; once a pod has had nothing
to do for a while, it is removed.

## How it works

Every poll interval (10s by default) the controller:

1. **Checks its pods.** For each runner pod it asks Forgejo for the runner's status:
   - `active`: the pod is running a job.
   - `idle`: the pod waits for the next job. The controller records when it first saw
     it idle. Once it has been idle for `idleTimeout` (5m by default), the pod is
     deleted. A short pause between jobs keeps the pod and its Docker cache.
   - `offline`: a new pod is still starting. If it isn't online within
     `startupTimeout`, it is replaced.
2. **Starts pods for waiting jobs.** It lists the jobs waiting for each pool's labels
   (`GET /api/v1/admin/actions/runners/jobs`). Jobs that idle or starting pods will pick
   up are not counted. For the rest, it registers a runner
   (`POST /api/v1/admin/actions/runners`) and starts a pod, up to `maxPods`.
3. **Cleans up.** Deleting a pod is graceful: the runner stops taking jobs and finishes
   one it already took. A finalizer keeps the pod until then, and the controller removes
   the runner registration only after the runner has stopped. Registrations left behind
   by a crash are removed as well.

The controller keeps no state outside Kubernetes and Forgejo, so it can be restarted at
any time.

### Runner pods

Each pod has two containers:

- **runner**: the official `forgejo-runner` image, unprivileged, running
  `forgejo-runner daemon`. Its token and configuration come from a Secret that is
  deleted together with the pod.
- **dind**: a privileged Docker-in-Docker native sidecar that runs the job containers.
  The runner talks to it over a Unix socket in a shared volume.

Pods get no Kubernetes service account token. The Actions cache is disabled by default
because it would be lost with the pod; point `cache` in `runnerConfig` at a shared cache
server to use one.

### Ephemeral pools

With `ephemeral: true`, a pool's pods run exactly one job each and get a fresh Docker
daemon for every job, so nothing is shared between jobs. Forgejo removes the runner
registration after the job. Use this when jobs from different repositories must not
share a Docker daemon. In this mode `idleTimeout` is how long a pod waits for a job.

## Requirements

- Forgejo 15 or newer.
- Kubernetes 1.29 or newer (native sidecar containers).
- A namespace that allows privileged pods (`pod-security.kubernetes.io/enforce: privileged`).
- An access token of a Forgejo site administrator with the `write:admin` scope.

## Installation

```sh
kubectl create namespace forgejo-runners
kubectl -n forgejo-runners create secret generic forgejo-runner-controller-token --from-literal=token=<token>
# edit deploy/config.yaml, then
kubectl apply -k deploy
```

## Configuration

See [`deploy/config.yaml`](deploy/config.yaml) for an example and
[`internal/config/config.go`](internal/config/config.go) for every option.

| Option | Default | Meaning |
|---|---|---|
| `name` | `default` | Identifies this controller on its pods and runner registrations. |
| `forgejo.url` | | The Forgejo instance. |
| `forgejo.runnerURL` | `forgejo.url` | How runner pods reach Forgejo, e.g. an in-cluster service. |
| `forgejo.tokenFile` | | File with the admin token; re-read on every request. |
| `namespace` | `$POD_NAMESPACE` | Where runner pods are created. |
| `pollInterval` | `10s` | How often Forgejo is asked for waiting jobs. |
| `maxPods` | `10` | Limit across all pools. |
| `pools[].name` | | Pool name. |
| `pools[].labels` | | Runner labels, e.g. `docker:docker://node:22-bookworm`. A job goes to the first pool whose labels cover all its `runs-on` labels. |
| `pools[].maxPods` | `maxPods` | Limit for the pool. |
| `pools[].idleTimeout` | `5m` | How long a pod waits for its next job before it is removed. |
| `pools[].startupTimeout` | `10m` | How long a pod may take to come online. |
| `pools[].shutdownTimeout` | `3h` | How long a job may continue after its pod was asked to stop. |
| `pools[].ephemeral` | `false` | One job per pod. |
| `pools[].runnerImage` | `data.forgejo.org/forgejo/runner:13` | forgejo-runner image. |
| `pools[].dindImage` | `docker.io/library/docker:dind` | Docker-in-Docker image. |
| `pools[].runnerConfig` | generated | Replaces the forgejo-runner configuration file. |
| `pools[].runnerResources`, `dindResources` | | Container resources; jobs run in `dind`. |
| `pools[].nodeSelector`, `tolerations`, `podLabels`, `podAnnotations` | | Pod placement and metadata. |

## Development

```sh
go test ./...
```

`internal/forgejo/live_test.go` checks the API against a real Forgejo and
forgejo-runner; see the comment there for how to run it.
