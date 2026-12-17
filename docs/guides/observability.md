# Observability: metrics, logging and tracing

Expose a proxy's Prometheus metrics, tune its process logging, and export
traces to an OTLP collector — all through the Proxy spec, without editing
generated resources. The
[`observability` sample](../../config/samples/proxy/observability.yaml)
combines every setting with an inline observability filter chain
(`request_id`, `trace_context`, `access_log`) and is self-contained: no
Secrets or Policies required. The sample pins the standard Praxis 0.8.0
image. It serves metrics and logs. To receive spans, use an image built with
`otel` as described under [OTLP tracing](#otlp-tracing). Custom builds need
`admin-api` for the listeners and `config-reload` for live updates. Both
features are enabled by default in Praxis 0.8.0.

```console
kubectl apply -f config/samples/proxy/observability.yaml
```

```text
proxy.praxis.io/observability created
```

## The two admin listeners

The `admin` block configures two independent listeners; at least one address
must be set, and either may be set without the other.

| Field | Serves | Loopback rule |
| --- | --- | --- |
| `admin.address` | Management API (`/api/*`), including `/api/log-level` | Must bind a loopback address unless `insecureOptions.allowPublicAdmin` is set. The API performs no authentication. |
| `admin.metricsAddress` | `/healthy`, `/ready` and `/metrics` | No loopback restriction. Bind `0.0.0.0` for pod-network scraping and restrict access with network controls. |

Enabling `metricsAddress` never exposes the management API. Both listeners
perform no authentication.

Use IP literals with a port. For IPv6, enclose the address in brackets.
A wildcard bind of `0.0.0.0:19902` allows IPv4 pod scraping. Use
`[::]:19902` on IPv6-primary clusters. The controller rejects conflicting
binds before publishing configuration. The IPv6 wildcard covers both IP
families. Two distinct, specific IPs can share a port.

For local testing, start a port-forward.

```console
kubectl -n praxis-system port-forward deploy/observability 8080:8080 19902:19902
```

In another terminal, send traffic before looking for per-filter timing.

```console
curl http://127.0.0.1:8080/
curl -s http://127.0.0.1:19902/metrics | grep praxis_filter_duration_seconds
```

Praxis 0.8.0 checks the HTTP Host for loopback binds only. A wildcard
metrics listener accepts a scraper using the pod IP as its Host.

## Process logging and module levels

`runtime.logging` sets where process logs are written and how; writing to a
file is deliberately not supported — containers log to stdout or stderr and
the platform captures and rotates.

| Field | Effect |
| --- | --- |
| `runtime.logging.output` | `stdout` or `stderr` (the default is stdout). |
| `runtime.logging.nonBlocking` | Buffered background writes (the default), or synchronous writes with `false`. Explicit `false` is honored. |

`runtime.logOverrides` sets per-module levels on top of the base level
(the `RUST_LOG` environment variable, default `info`). Valid levels are
`error`, `warn`, `info`, `debug` and `trace`; a module prefix applies to
everything below it. Each module segment must start with an ASCII letter or
underscore and contain only ASCII letters, digits and underscores. Separate
segments with `::`.

```yaml
runtime:
  logOverrides:
    - module: praxis_filter::pipeline
      level: debug
```

Setting `praxis_filter::pipeline` to `debug` also emits per-filter-hook
spans (`filter:<name>:<phase>`) alongside the log lines.

**Discovering module names.** Module paths are runtime implementation
details — `praxis_filter::pipeline` and `praxis_protocol` are the documented
ones. Start with a prefix (`praxis: debug`) and narrow using the log lines
themselves, which carry their module. Module names can change between
runtime versions, so pin overrides against a pinned image tag. An override
for a module that never logs is silently ignored.

**Setting the global level.** The base level is environment-only (`RUST_LOG`),
not a spec field. Three paths change overall verbosity:

1. A broad prefix override (`praxis: debug`) — declarative, hot-reloads,
   covers the runtime's own modules but not third-party crates.
2. A `secretEnv` entry projecting `RUST_LOG` — the true global including
   third-party crates; applies to new pods only.
3. The management API overlay (`kubectl exec` + `PUT /api/log-level`) —
   imperative debugging, auto-reverts (default 300s, max 24h).

The layers compose: `RUST_LOG` base, then the rendered `logOverrides`, then
the temporary admin overlays. `PRAXIS_LOG_FORMAT=json` (structured JSON
instead of the default text) is likewise environment-only.

## Per-filter duration metrics

`metrics.filterDuration: true` records wall-clock duration for each filter
hook as the `praxis_filter_duration_seconds` summary, labeled by `filter`,
`phase` and `stream`. It is off by default because per-hook timing is real
overhead at high throughput. Explicit `false` is honored. The toggle
hot-reloads: no pod restarts.

The metric is a summary with a `quantile` label, not a histogram — read a
quantile directly (`praxis_filter_duration_seconds{quantile="0.95"}`) rather
than `histogram_quantile`, and note that a quiet series reads as 0 (latency
"dropping" to zero means no traffic for the rolling window, not faster
requests).

## OTLP tracing

`telemetry` exports spans over OTLP:

| Field | Effect |
| --- | --- |
| `telemetry.serviceName` | How this proxy appears in exported spans. |
| `telemetry.otlpEndpoint` | Collector destination, e.g. `http://jaeger.observability:4317`. |
| `telemetry.samplingRatePpm` | Fraction of new root spans sampled, in parts per million: 0 to 1000000 inclusive, where 1000000 samples every new root span and 1 samples one in a million. A sampled inbound parent is always honored, so `0` means "new roots unsampled", not tracing off. |

The collector URL is written to a generated ConfigMap. Use an HTTP or HTTPS
URL without userinfo, query parameters or fragments. Supply credentials
through `secretEnv` and use HTTPS whenever sending them.

Praxis 0.8.0 needs the `otel` build feature to export spans. The standard
image accepts the configuration and can become Ready without exporting any
spans. For local kind testing, build the pinned test image and load it into
the cluster running your Proxy. Adjust the cluster name if needed.

```console
make load-praxis-otel KIND_CLUSTER_NAME=gateway-controller-dev
```

Create a test collector and switch the sample Proxy to the local build.

```console
kubectl -n praxis-system create deployment jaeger \
  --image=jaegertracing/all-in-one:latest
kubectl -n praxis-system set env deployment/jaeger COLLECTOR_OTLP_ENABLED=true
kubectl -n praxis-system expose deployment jaeger --port=4317 --name=jaeger
kubectl -n praxis-system rollout status deployment/jaeger
kubectl -n praxis-system patch proxy observability --type=merge \
  -p '{"spec":{"image":"gateway-controller-praxis-otel:v0.8.0"}}'
```

Once the replacement pod is ready, restart the port-forward above and send
another request. To check receipt, run the following command and look for
the `praxis-observability` service at <http://127.0.0.1:16686>.

```console
kubectl -n praxis-system port-forward deployment/jaeger 16686:16686
```

**Prefer an in-cluster collector.** External endpoints behind routers
(`https://collector.example.com/otel`) are valid runtime configuration, but
a hostname destination cannot be restricted by a standard NetworkPolicy, so
plan network controls accordingly.

**Exporter credentials** belong in a Secret. The sample's HTTP collector
is for unauthenticated testing only. HTTP sends headers in clear text.
For an authenticated collector, set an HTTPS endpoint and reference the
Secret under `spec` as shown below.

```yaml
telemetry:
  otlpEndpoint: "https://collector.example.com:4317"
secretEnv:
  - name: OTEL_EXPORTER_OTLP_HEADERS
    secretRef:
      name: collector-credentials
      key: headers
```

## What changes how

| Edit | Effect |
| --- | --- |
| `admin.address`, `admin.metricsAddress` | **Rollout** — both listeners bind at startup. |
| `runtime.logging` | **Rollout** — the log subscriber initializes once per process. |
| `telemetry` (any field) | **Rollout** — the runtime holds its tracing provider for the process lifetime and ignores telemetry changes on reload, so the rollout is the only signal an edit took effect. |
| `runtime.logOverrides`, `metrics.filterDuration` | **Hot reload** — the config watcher re-applies them; no pod restarts. |

Empty `runtime.logging` and `telemetry` blocks behave like omitted fields.
Explicit `false` and zero values are preserved.

See the [reload matrix](../operations.md#configuration-changes-the-reload-matrix)
for the full picture, including the propagation delay between the ConfigMap
update and the running pods picking it up.
