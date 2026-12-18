# Control Plane for Praxis Gateways

This controller manages the Kubernetes control plane API for Gateway
implementations such as AI Gateway: it translates `praxis.io/v1alpha1` Proxy
and Policy resources into the ConfigMap, Deployment and Service the Praxis
gateway runtime needs.

## Documentation

- [Getting started](docs/getting-started.md) — from install to serving traffic,
  and the status progression a Proxy goes through as it converges.
- [API reference](docs/api-reference.md) — Proxy and Policy fields, defaults,
  constraints, and the validation split between admission and the controller.
- [Status reference](docs/status-reference.md) — every condition type and
  reason, and what status does and does not claim.
- [Operations](docs/operations.md) — the reload/rollout/scale matrix, rollback,
  unresolved-reference polling, RBAC and security posture, known limitations.
- [File dependencies](docs/guides/file-dependencies.md) — Secrets, ConfigMaps
  and ServiceAccount tokens for filters and Policies.
- [Guides](docs/guides/) — worked examples: file dependencies for filters and
  Policies, and listener TLS certificates and their rotation.
- [Ollama model routing](docs/guides/ollama-model-routing.md) — route to two
  CPU-only model backends with API-key authentication and group authorization.
- [Design docs](docs/design/) — the AI Gateway layer and forward-looking
  proposals.

## Operator metrics

The manager serves Prometheus metrics on plain HTTP, port 8080, controlled by
`--metrics-bind-address` (default `0`, disabled; the shipped Deployment passes
`:8080` and exposes it as the named `metrics` container port). The endpoint is
served by the manager process itself, so it needs no RBAC, and it carries
aggregate counters and gauges — no object names, namespaces, or spec content appear
in any label, so the number of series is fixed. HTTP on a cluster-local port
is a deliberate choice: the metrics carry no secrets, and self-signed TLS
would force scrapers to disable certificate verification, which protects
nothing. Every pod in the cluster can reach the endpoint; restrict it with a
NetworkPolicy if your environment requires it, and use `kubectl port-forward`
for authenticated human access.

Custom metrics, registered alongside controller-runtime's built-ins:

| Metric | Labels | What it claims |
|---|---|---|
| `gateway_controller_reconcile_outcomes_total` | `controller` (`proxy`, `policy`), `outcome` | Reconciles by outcome. Unlike the built-in reconcile counter, this counts terminal-in-status failures that return no error — `validation_error`, `render_error`, `service_family_conflict`, `unresolved_refs`, `invalid_document` — which the built-in records as success. `succeeded`, `error`, and `not_found` (the no-op reconcile of a deleted object) complete the vocabulary. |
| `gateway_controller_unresolved_reference_proxies` | — | Proxies whose references are unresolved, each requeued to poll every 30s: the apiserver load that poll represents. Process state, so it reads empty until the first reconcile after a restart repopulates it. |
| `gateway_controller_publication_failures_total` | `stage` (`configmap`, `policydocuments`, `deployment`, `service`) | Failed child-resource publications by stage; the reconcile returns an error and the workqueue retries. |
| `gateway_controller_publication_failed_proxies` | — | Number of Proxies whose last observed publication attempt failed. Repeated failures count once per Proxy. A successful publication or deletion removes the Proxy from the gauge. |
| `gateway_controller_policy_status_conflicts_total` | `writer` (`policy`, `proxy`) | Optimistic-lock conflicts while patching policy status — the two-writer contention on shared policies that is otherwise silent; the workqueue retries from a fresh read. |

A labelled series appears once its first event occurs, per Prometheus
semantics: `gateway_controller_policy_status_conflicts_total` exists only
after the first conflict, for example.

Both gauges start at zero and rebuild as the manager reconciles Proxies.
During a manager rollout, individual pods can temporarily report different
values. A failure and recovery between scrapes can leave the gauge unchanged.
The failure counter still records each failed attempt. For a specific Proxy,
check [the Programmed condition and revisions](docs/status-reference.md#status-fields).

Operators also get controller-runtime's built-ins on the same endpoint:
`controller_runtime_reconcile_total` (per controller and result),
`controller_runtime_reconcile_errors_total`,
`controller_runtime_reconcile_time_seconds`,
`controller_runtime_active_workers`, and the `workqueue_*` family (depth,
adds, latency, retries).

### Inspecting the metrics

Forward the manager's metrics port (verified against a `make kind-up`
cluster):

```console
kubectl -n gateway-controller-system port-forward \
  pod/$(kubectl -n gateway-controller-system get pods -l control-plane=controller-manager \
    -o jsonpath='{.items[0].metadata.name}') 18080:8080
```

Then, in another terminal:

```console
curl -s http://127.0.0.1:18080/metrics | grep '^gateway_controller'
```

```text
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="succeeded"} 80
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="unresolved_refs"} 12
gateway_controller_unresolved_reference_proxies 0
gateway_controller_publication_failed_proxies 0
```

Values depend on cluster activity; the series names and label sets are the
contract.

### Prometheus scrape example

The endpoint needs no Service — pod discovery on the wired port suffices:

```yaml
scrape_configs:
  - job_name: gateway-controller
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_namespace]
        regex: gateway-controller-system
        action: keep
      - source_labels: [__meta_kubernetes_pod_label_control_plane]
        regex: controller-manager
        action: keep
      - source_labels: [__meta_kubernetes_pod_container_port_number]
        regex: "8080"
        action: keep
```

## Development

Run `make help` for the full target list. The common ones:

```console
make build             # build the manager binary
make test              # comprehensive test suite (verify, lint, test-unit, test-integration, kind-up, test-e2e)
make test-unit         # unit tests (hermetic, no cluster)
make test-integration  # integration tests against envtest
make test-e2e          # e2e tests (requires kind cluster)
make kind-up           # create a kind cluster and deploy the manager into it
make kind-down         # delete the cluster
make lint              # golangci-lint
make verify            # fail if generated or derived output is uncommitted
```

The e2e suite runs a real Proxy and checks initial HTTP traffic, filter reload
without pod replacement or container restart, and a listener-port rollout. It uses
the Kubernetes API Service proxy to reach the workload, so it does not test
ClusterIP routing through kube-proxy on the default cluster. The IPv6-primary
spec drives ClusterIP traffic with a pinned client image; create the dual-stack
cluster it needs with `make kind-up-ipv6`, which makes Services default to IPv6,
then run `make test-e2e`.

To run locally with Docker:

```console
make kind-up CONTAINER_ENGINE=docker
kubectl config use-context kind-gateway-controller-dev
make test-e2e
```

The suite runs against the digest-pinned Linux/amd64 Praxis image in
`pkg/controller/aigateway`, which is also the runtime the AIGateway controller
renders, so the tests and the product cannot drift apart. ARM hosts need
emulation support or a native image override. For a local runtime build, load
the image into the kind cluster and set `PRAXIS_IMAGE` — as a Make argument, an
environment variable, or directly for Ginkgo or `go test`:

```console
make test-e2e PRAXIS_IMAGE=localhost/praxis:dev
```

`PRAXIS_IMAGE` reaches only the Proxy resources the suite authors directly. The
deployed manager is installed without an image override, so a Proxy rendered
from an AIGateway always runs the pinned default; the specs that exercise that
path still need the pinned image to be pullable.

The test allows up to four minutes for ConfigMap projection and reload, and fails
if prerequisites are unavailable.

The runtime's config watcher also needs headroom in the host's inotify instance
budget; if the hot-reload spec times out in its propagation phase, see the
[host requirements](test/README.md#host-requirements-for-the-hot-reload-scenario)
in the test guide.

Development follows the praxis-proxy [development conventions].

See [CONTRIBUTING.md](CONTRIBUTING.md) for setup and pull request requirements.

[development conventions]: https://github.com/praxis-proxy/conventions/blob/main/docs/conventions.md
