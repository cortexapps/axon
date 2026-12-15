# Cortex k8s agent (Axon handler)

Reports a Kubernetes cluster's workloads to Cortex. It replaces the Kotlin
agent in `cortexapps/k8s-agent` and sends the same snapshot to the same
endpoint, so Cortex sees no difference except `agentVersion` (2.x instead of
`0.0.2`).

Every 5 minutes, starting at startup, it lists Deployments, StatefulSets, Argo
Rollouts and CronJobs (as configured, below), removes the parts of each manifest
Cortex doesn't read, and posts the gzipped snapshot to `POST /api/v1/k8s/cache` through the Axon
agent running in the same container. The agent adds the Cortex API token and
applies proxy and CA settings.

This directory holds the handler only. The container image and Helm chart come
in later changes.

## Configuration

### What to collect

A YAML config decides what the agent reads and sends: which kinds, in which
namespaces, with which label selector, and which fields. The built-in default
(`internal/config/default-collect.yaml`) reproduces the Kotlin agent exactly.
A file named by `CORTEX_COLLECT_CONFIG` overrides parts of it:

```yaml
namespace: ""                 # all kinds without their own namespaces; "" = all
trim:                         # every kind, before its own field rules
  managedFields: true
  lastAppliedConfiguration: true
  envValueMaxLength: 256      # -1 = off
kinds:
  - type: ARGO_ROLLOUT
    enabled: false            # e.g. a cluster without Argo
  - type: DEPLOYMENT
    namespaces: [web, api]
    labelSelector: team=payments
    fields:
      exclude: ["**.containers[*].env", "status.conditions"]
      truncate: {"metadata.annotations[\"notes\"]": 100}
  - type: CRON_JOB
    fields:
      include: [spec.suspend] # keep only this, plus what Cortex reads
```

- Kinds are matched by `type`; settings a file leaves out keep their default.
- Only `DEPLOYMENT`, `STATEFUL_SET`, `ARGO_ROLLOUT` and `CRON_JOB` are accepted:
  Cortex refuses a snapshot that holds any other type.
- Paths: dots for fields, `[*]` for every array element, `**` for any depth,
  `["a.b/c"]` for keys with dots or slashes, `{a,b}` for alternatives.
- The fields Cortex reads (name, namespace, labels, annotations, replicas,
  selector, container names, images and resources, schedule, `workloadRef`...)
  are always kept. A rule that would remove or truncate one is refused at
  startup, as are unknown keys, unknown types and disabling every kind.

### Environment

| Variable | Default | Meaning |
|---|---|---|
| `CORTEX_CLUSTER` | empty | Name of this cluster in Cortex. Set it whenever a tenant runs more than one agent. |
| `CORTEX_COLLECT_CONFIG` | unset | Path of a collection config file (above). |
| `SELECTED_NAMESPACE` | empty (all) | Same as the config's `namespace`. |
| `CORTEX_TRIM_MANAGED_FIELDS` | `true` | Same as `trim.managedFields`. |
| `CORTEX_TRIM_LAST_APPLIED_CONFIGURATION` | `true` | Same as `trim.lastAppliedConfiguration`. |
| `CORTEX_TRIM_ENV_VALUE_MAX_LENGTH` | `256` | Same as `trim.envValueMaxLength`. |
| `HTTP_PORT` | `80` | The Axon agent's HTTP port (the variable the agent reads too). |

The `SELECTED_NAMESPACE` and `CORTEX_TRIM_*` variables are the Kotlin agent's,
so existing Helm values keep working. Setting the same thing in a variable and
in the file is an error rather than one silently winning.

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
