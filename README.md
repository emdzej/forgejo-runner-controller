# forgejo-runner-controller

Runs Forgejo Actions jobs in on-demand Kubernetes pods instead of long-lived runners.

Status: design, not implemented yet.

## How it works

1. **Watch.** Poll `GET /api/v1/admin/actions/runners/jobs?labels=<labels>` for jobs
   waiting on the labels this controller serves. Each job has a `handle` that identifies
   a single attempt.
2. **Register.** For each new job, `POST /api/v1/admin/actions/runners` with
   `ephemeral: true`. The response holds the runner `uuid` and `token`; the runner
   declares its labels itself when it starts.
3. **Run.** Store the token in a Kubernetes Secret and start a pod running

   ```
   forgejo-runner one-job --wait \
     --url <forgejo-url> --uuid <uuid> --token-url file:/run/secrets/runner/token \
     --label <label> --handle <job handle>
   ```

   `--handle` makes the runner take exactly that job attempt, and an ephemeral
   registration is deleted by Forgejo once the job is done.
4. **Clean up.** Delete finished pods and their Secrets. If a pod fails before taking
   its job, delete its runner registration (`DELETE /api/v1/admin/actions/runners/{id}`)
   so it doesn't linger.

The controller keeps no state outside Kubernetes. Pods are labelled with the job handle,
so after a restart it rebuilds its view from the cluster and never starts a job twice.

## Requirements

- Forgejo 15 or newer (ephemeral runners and job handles).
- forgejo-runner with the `one-job` command (the official image, no changes needed).
- A Forgejo access token with the `write:admin` scope for the controller.
