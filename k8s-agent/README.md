# Cortex k8s agent (Axon handler)

Reports a Kubernetes cluster's workloads to Cortex. It replaces the Kotlin
agent in `cortexapps/k8s-agent` and sends the same snapshot to the same
endpoint, so Cortex sees no difference except `agentVersion` (2.x instead of
`0.0.2`).

Every 5 minutes, starting at startup, it lists Deployments, StatefulSets, Argo
Rollouts and CronJobs, removes the parts of each manifest Cortex doesn't read,
and posts the gzipped snapshot to `POST /api/v1/k8s/cache` through the Axon
agent running in the same container. The agent adds the Cortex API token and
applies proxy and CA settings.

This directory holds the handler only. The container image and Helm chart come
in later changes.

## Configuration

Same variables and defaults as the Kotlin agent:

| Variable | Default | Meaning |
|---|---|---|
| `CORTEX_CLUSTER` | empty | Name of this cluster in Cortex. Set it whenever a tenant runs more than one agent. |
| `SELECTED_NAMESPACE` | empty (all) | List only this namespace. |
| `CORTEX_TRIM_MANAGED_FIELDS` | `true` | Drop `metadata.managedFields`. |
| `CORTEX_TRIM_LAST_APPLIED_CONFIGURATION` | `true` | Drop the `kubectl.kubernetes.io/last-applied-configuration` annotation. |
| `CORTEX_TRIM_ENV_VALUE_MAX_LENGTH` | `256` | Truncate longer container env values; negative disables. |
| `HTTP_PORT` | `80` | The Axon agent's HTTP port (the variable the agent reads too). |

The Axon agent itself needs `CORTEX_API_TOKEN` and, for self-hosted Cortex,
`CORTEX_API_BASE_URL`; see the repository README.

## Kubernetes API version

Cortex parses each manifest with a Kubernetes client whose models reject
fields they don't know. Objects are sent as typed `k8s.io/api` structs, which
can only carry fields that version knows, so **keep `k8s.io/api` no newer than
the Kubernetes version of Cortex's client** (k8s 1.36 at the time of writing).
Upgrade this module only after Cortex upgrades its client.

## Running locally

```sh
# Axon agent in dry-run mode (logs requests instead of calling Cortex)
docker run --rm -p 50051:50051 -p 80:80 -e DRYRUN=true ghcr.io/cortexapps/cortex-axon-agent:latest serve

# the handler, against your current kubeconfig context
go run .
```

Dry-run mode logs the whole request body, so use a small cluster.

## Tests

```sh
make test       # vet + unit tests
make test-race
```
