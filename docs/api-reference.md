# API Reference — `praxis.io/v1alpha1`

The core Praxis control plane API. Two resources, both namespaced, both with a
status subresource:

| Resource | Kind | Purpose |
|---|---|---|
| `proxies.praxis.io` | `Proxy` | Runs and configures a Praxis gateway: image, replicas, listeners, filter chains, Service. |
| `policies.praxis.io` | `Policy` | A reusable Praxis Policy Engine document referenced from a Proxy's filter chains. |

Types are declared in [`api/praxis/v1alpha1/`](../api/praxis/v1alpha1/). The
`kubectl explain` text is generated from the same field comments this
reference paraphrases; where they disagree, file an issue — the code and
`kubectl explain` are authoritative.

## Proxy

```yaml
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: my-gateway        # ≤63 chars, lowercase DNS label (see below)
spec:
  image: ghcr.io/praxis-proxy/praxis:0.8.0
  replicas: 3
  service:
    type: LoadBalancer
  secretEnv:
    - name: OPENAI_API_KEY
      secretRef: { name: llm-credentials, key: openai-key }
  admin:
    address: "127.0.0.1:19901"
  insecureOptions:
    allowPrivateEndpoints: false
  filterChains: [ ... ]
  listeners: [ ... ]
```

### `spec` fields

| Field | Type | Default | Constraints |
|---|---|---|---|
| `image` | string | — | **Required**, non-empty. The Praxis runtime image. |
| `replicas` | int32 | `1` | Minimum `1`. |
| `service.type` | string | `"ClusterIP"` | One of `ClusterIP`, `NodePort`, `LoadBalancer`. Ports derive from listeners. |
| `secretEnv` | list | — | Projects Secret keys as environment variables (see [Secret references](#secret-references)). |
| `filterChains` | list | — | Map keyed by unique `name`. |
| `clusters` | list | — | Map keyed by unique `name`. See [Clusters](#clusters). |
| `listeners` | list | — | **Required**, at least one item. Map keyed by unique `name`. |
| `admin` | object | — | Admin listeners: `address` binds the management API (`/api/*`), `metricsAddress` binds `/healthy`, `/ready` and `/metrics`. At least one is **required** when `admin` is set (CEL). See [Admin and insecure options](#admin-and-insecure-options). |
| `insecureOptions` | object | — | See [Admin and insecure options](#admin-and-insecure-options). |
| `runtime.logging` | object | — | Process log destination and buffering: `output` (one of `stdout`, `stderr` — writing to a file is deliberately not supported in containers) and `nonBlocking` (bool; explicit `false` is honored). |
| `runtime.logOverrides` | list | — | Map keyed by unique `module` (max 64 entries, identifiers separated by `::`). Per-module log levels on top of the base level (`RUST_LOG`, default `info`); `level` is one of `error`, `warn`, `info`, `debug`, `trace`. |
| `metrics.filterDuration` | bool | `false` | Enables the `praxis_filter_duration_seconds` per-filter timing summary, labeled by `filter`, `phase` and `stream`. |
| `telemetry` | object | — | OTLP span export: `serviceName`, `otlpEndpoint`, `samplingRatePpm` (integer parts per million, 0–1000000 inclusive, where 1000000 samples every new root; a sampled inbound parent is always honored). Requires a runtime image built with the `otel` feature. Use a nonblank service name and an HTTP(S) endpoint without userinfo, query or fragment. Use HTTPS and `secretEnv` for credentials. |

#### Proxy `metadata.name`

The controller names the generated Service after the Proxy, so the name must
be a lowercase DNS label of at most 63 characters — enforced by CEL rules at
admission.

### Listeners

Each listener is one address the proxy serves on. Its name is also the
generated container-port and Service-port name, so it must satisfy Kubernetes
port-name validation (an IANA service name, RFC 6335): 1–15 characters,
lowercase letters, digits and hyphens, at least one letter, no leading,
trailing, or consecutive hyphens.

| Field | Type | Default | Constraints |
|---|---|---|---|
| `name` | string | — | **Required**; IANA service name (see above), ≤15 chars, pattern-enforced. |
| `port` | int32 | — | **Required**; 1–65535. Container and Service port. |
| `bindAddress` | string | `"0.0.0.0"` | An IPv4 or IPv6 address **literal** (pattern-enforced). A hostname cannot be resolved at render time. |
| `tls.certificateRef.name` | string | — | Same-namespace `kubernetes.io/tls` Secret providing `tls.crt` / `tls.key`. |
| `filterChains` | []string | — | Names of chains from `spec.filterChains`, executed as one flattened pipeline in this order. Must be non-empty (controller validation). |

`bindAddress` decides the Service's IP families (see
[Immutability](#immutability-service-ip-families)).

### Filter chains and entries

A filter chain is an ordered list of filter uses, referenced by name from
listeners. A chain requires a `name` — a DNS-1123 label of at most 63
characters, pattern-enforced, unique within the proxy — and a non-empty
`filters` list; admission rejects a chain that omits either. A chain-level
`conditions` list gates every filter in the chain; each entry's own
`conditions` are appended to (AND-composed with) the chain's.

```yaml
filterChains:
  - name: ingress
    conditions:                    # optional, chain-level gate
      - when:
          pathPrefix: /api
    filters:
      - name: request-id
        inlineFilter:
          type: request_id
        failureMode: open
      - name: inference-policy
        ref:
          group: praxis.io
          kind: Policy
          name: token-rate-limits
        conditions:
          - when: { pathPrefix: /api/v1/chat }
          - unless: { path: /api/v1/chat/healthz }
        responseConditions:
          - when: { status: [200, 201] }
```

#### Filter entry fields

| Field | Type | Default | Constraints |
|---|---|---|---|
| `name` | string | — | **Required**, non-empty. Unique within its chain, and unique across the flattened pipeline of any one listener (controller validation). |
| `ref` | object | — | Exactly one of `ref` or `inlineFilter` (CEL). |
| `inlineFilter` | object | — | The inline alternative to `ref`; exactly one of the two is set (CEL). Sub-fields below. |
| `inlineFilter.type` | string | — | **Required**, non-empty. A registered Praxis filter name. |
| `inlineFilter.config` | object | — | Free-form filter configuration, flattened beside `filter:` in the native config. May not set the controller-reserved keys `name`, `filter`, `failure_mode`, `conditions`, `response_conditions`, `config_path` (controller validation at render time). |
| `inlineFilter.files` | list | — | Named file dependencies for this filter entry, addressable in its `config` as `praxis://files/<name>`: each entry has a DNS-1123 `name` (unique in the list) and exactly one of `secretRef`/`configMapRef` (CEL) — a same-namespace Secret or ConfigMap, with an optional `key` selecting one data entry. Resolution is per entry: `praxis://files` values in a filter's `config` resolve only against that entry's own `files` — a sibling filter's declarations do not satisfy them. The controller rewrites matching URI values to paths under `/var/run/praxis/filter-chains/{chain}/files/` and mounts the sources read-only; a missing source or explicitly-requested key is reported as an unresolved reference. The bare `praxis://files` root resolves to the chain's files directory, and only for an entry that declares files. |
| `ref.group` / `ref.kind` | string | — | **Required**, non-empty. Only `praxis.io` / `Policy` references are resolved today; anything else fails rendering. |
| `ref.namespace` | string | Proxy's namespace | Cross-namespace policy references are allowed. |
| `ref.version` | string | — | Optional; not used for resolution. |
| `conditions` | list | — | Request gates. Exactly one of `when` or `unless` per item (CEL). |
| `responseConditions` | list | — | Response gates, same XOR rule. A filter skipped on request cannot run on response. |
| `failureMode` | string | `"closed"` | One of `closed`, `open`. |

#### Request and response matches

All fields within one match are ANDed. `when` runs the entry only when the
request/response matches; `unless` skips it when it matches.

Request match fields: `grpc` (bool), `path` (exact), `pathPrefix`
(segment-boundary prefix), `methods` (any-of), `headers` (all named headers
must match), `headersPresent` (all named headers present), `boundUpstream`
and `selectedUpstream` (metadata published by an earlier load balancer:
`applicationProtocol`, `applicationProvider`).

Response match fields: `status` (any of the listed HTTP status codes,
100–599), `headers`, `headersPresent`.

### Clusters

`clusters` declares named upstream clusters, rendered as the top-level
`clusters:` list of the Praxis configuration. Filters reference them by name,
for example `openai_responses_compact` `cluster`, `http_callout`
`target.cluster` or MCP broker `servers[].cluster`. An inline `load_balancer`
cluster with the same name may omit `endpoints` to use this cluster's.

```yaml
clusters:
  - name: summarizer
    endpoints:
      - address: vllm.models.svc.cluster.local:8000
    http:
      applicationProtocol: openai_chat_completions
    readTimeoutMs: 300000
    trustedPrivateEndpoints: ["vllm.models.svc.cluster.local"]
    config:
      load_balancer_strategy: least_connections
```

| Field | Type | Default | Constraints |
|---|---|---|---|
| `name` | string | — | **Required**, unique within the proxy. ASCII letters, digits, `_` and `-`. |
| `endpoints` | list | — | **Required**, at least one item. Map keyed by unique `address` (`host:port`; the port is required). Optional `weight` (1-1000), `metadata`, `priority` (>= 0) and `zone`. |
| `http.authority` | object | — | Upstream `Host` header: exactly one of `value` (fixed `host[:port]`) or `from: endpoint` (CEL). |
| `http.applicationProtocol` / `http.applicationProvider` | string | — | Opaque identifiers: up to 64 lowercase letters, digits, `.`, `_`, `-`, starting and ending with a letter or digit. |
| `http.inputModalities` | list | — | Any of `text`, `image`. |
| `http.version` | string | `h1` (Praxis) | One of `h1`, `h2`, `auto`. |
| `http.basePath` | string | — | Absolute path, at most 1024 characters, prepended to the upstream request path. |
| `tls` | object | — | Presence enables upstream TLS, even when empty. Optional `sni` and `verify` (default `true` in Praxis). |
| `connectionTimeoutMs`, `totalConnectionTimeoutMs`, `idleTimeoutMs`, `readTimeoutMs`, `writeTimeoutMs` | integer | — | 1-3600000. `connectionTimeoutMs` may not exceed `totalConnectionTimeoutMs` (CEL). |
| `maxConnections` | integer | — | 1-1000000. Maximum concurrent in-flight requests. |
| `trustedPrivateEndpoints` | list | — | Endpoint hosts allowed to resolve to private addresses. |
| `config` | object | — | Other Praxis cluster configuration (`load_balancer_strategy`, `health_check`, `retry_policy`, `slow_start`), flattened beside the typed fields in the native config. May not set keys rendered from typed fields (`name`, `endpoints`, `http`, `tls`, the timeouts, `max_connections`, `trusted_private_endpoints`) or contain `praxis://files` URIs (controller validation at render time). Praxis validates these fields when it loads the configuration. |

Cluster changes hot reload; they do not roll out new pods.

### Secret references

Secrets are always referenced from the Proxy's **own namespace** — the schema
has no namespace field on secret references.

- `secretEnv[]`: `name` (environment variable name) and
  `secretRef.{name,key}` (Secret and key). The key is projected as the
  environment variable. Changes to `secretEnv` roll out new pods (environment
  variables are pod-template state).
- `listeners[].tls.certificateRef.name`: a `kubernetes.io/tls` Secret; the
  controller checks `tls.crt` and `tls.key` key presence at reconcile time
  and mounts the Secret at `/etc/praxis/tls/{listener-name}/`.

The controller checks only **key presence** — Secret values never reach
status, logs, or the rendered configuration. See
[Operations](operations.md#secret-handling).

### Admin and insecure options

`admin.address` binds the Praxis management API. The admin interface
performs **no authentication**, so the controller rejects a non-loopback bind
unless `insecureOptions.allowPublicAdmin: true` is set (controller
validation). Loopback means `127.0.0.0/8`, `::1`, and IPv4-mapped loopback
addresses — the same rule the runtime enforces.

`admin.metricsAddress` binds the health and metrics listener: `/healthy`,
`/ready` and `/metrics`. It is an independent listener — at least one of the
two addresses must be set (CEL), either may be configured without the other,
and setting `metricsAddress` does not expose the management API. It has no
loopback restriction. Bind `0.0.0.0` on IPv4 or `[::]` on IPv6 for pod
scraping. The controller names the container port `metrics` for a compatible
wildcard bind, adding a suffix if a listener already uses that name.
Restrict access with network controls. Like the management API, it performs no
authentication.

The native `admin.readiness` and `admin.verbose` settings are not exposed by
this API.

`insecureOptions` relaxes safety defaults in the Praxis runtime:
`allowPrivateEndpoints` (route to RFC 1918 addresses), `allowPrivateUpstreams`
(permit upstream hostnames and filter callouts that resolve to private,
loopback, or other reserved addresses), `allowUnboundedBody` (disable body
size limits), `allowPublicAdmin` (permit non-loopback admin bind). Changes to
any of these roll out new pods.

`allowPrivateUpstreams` is the only switch filter callouts such as MCP and
Files servers honour; without it they cannot reach in-cluster servers. For
upstream hostnames that resolve to a ClusterIP, prefer the narrower
`trusted_private_endpoints` load-balancer cluster setting, set through
inline filter `config`.

## Policy

```yaml
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: token-rate-limits
spec:
  document: |
    version: "1"
    routes: { ... }
  filter:
    bodyAccess: read_write
    ...
```

### `spec` fields

| Field | Type | Default | Constraints |
|---|---|---|---|
| `document` | string | — | **Required**, non-empty. The Praxis Policy Engine document as a YAML string; [`config/samples/proxy/policy.yaml`](../config/samples/proxy/policy.yaml) shows a worked example. The controller only checks that it parses as YAML (`Accepted`); semantics are validated by the policy engine at runtime. |
| `files` | list | — | Named file dependencies, addressable in the document as `praxis://files/<name>` — same shape and validation as [`inlineFilter.files`](#filter-entry-fields). Resolved at render time: URIs in the document are rewritten against the consuming chain's files root, so a Policy shared by several chains publishes a distinct document per chain (its `config_path` and document key are chain-prefixed). |
| `filter.bodyAccess` | string | `"read_only"` | One of `read_only`, `read_write`. |
| `filter.initTimeoutSeconds` | int32 | `30` | Minimum `1`. |
| `filter.maxBufferBytes` | int64 | `10485760` | Minimum `1`. Request/response buffer ceiling in write mode. |
| `filter.allowPrivateIdp` | bool | `false` | Requires an explicitly authorized runtime capability. |
| `filter.trustedPrivateEndpoints` | []string | — | Hosts the policy engine may reach at private (RFC 1918) addresses. |
| `filter.requireProtocolMetadata` | bool | `true` | Maps to the native classifier check. |
| `filter.llm.maxRequestBytes` | int64 | `maxBufferBytes` | Minimum `1`. |
| `filter.llm.promoteParams` | []string | — | Request fields promoted to policy metadata. |
| `filter.llm.provider` | string | — | Operator-supplied provider value exposed to policy rules. |
| `filter.llm.requireModel` | bool | `true` | Denies inference requests without a usable model. |
| `filter.llm.requireRoute` | bool | `true` | Denies models not selected by a policy route. |
| `filter.contextHeaders` | map | — | Maps extension field names to HTTP header names. The valid keys and reserved header prefixes (`x-praxis-*`, `x-ext-agent-*`, `x-ext-protocol-*`) are documented in the field description but **not enforced** by the schema or the controller — the policy engine rejects violations at runtime. |
| `filter.contextMeta` | object | — | Static operator-supplied metadata: `tags`, `scope`, `properties`. |

A chain activates a Policy through a filter entry `ref`; the controller
resolves the reference, copies the typed filter options into the rendered
native policy filter, and points `config_path` at the mounted document —
`/etc/praxis/policies/{namespace}_{name}.yaml` (chain-prefixed when the
Policy declares `files`), whole-mounted from the per-proxy policies ConfigMap
(see [generated resources](#generated-resources)).

## Validation split

Validation is split between the API server and the controller. This is the
contract; duplicating either side in the other is a defect.

### Enforced at admission (schema and CEL)

- Required fields (`image`, `listeners`, filter entry `name`, `ref` group and
  kind, `document`, …) and non-empty strings.
- Ranges: `replicas ≥ 1`, `port` 1–65535, `initTimeoutSeconds ≥ 1`,
  `maxBufferBytes ≥ 1`, response `status` codes 100–599.
- Enums: `service.type`, `failureMode`, `bodyAccess`.
- Patterns: Proxy name (DNS label, ≤63), chain name (DNS-1123 label, ≤63),
  listener name (IANA service name, ≤15), `bindAddress` (IPv4/IPv6 literal).
- Structural rules: unique list-map keys (chain names, listener names,
  `files` entry names), exactly one of `ref`/`inlineFilter`, exactly one of
  `secretRef`/`configMapRef` per `files` entry, exactly one of `when`/`unless`
  per condition.

These reject the object at `kubectl apply` — the Proxy or Policy never
exists with a violating spec.

### Enforced by the controller (runtime and business logic)

Reported in status, never by rejection — the object is stored and the
condition says why it is not converging:

- Duplicate filter entry names within a chain, or across the chains one
  listener flattens into a pipeline (`ValidationError`).
- An `iterative_request_router` (terminal) filter not last in its chain, or a
  chain ending in a terminal filter followed by another chain on the same
  listener (`ValidationError`).
- A listener referencing no filter chain, or an undefined chain name
  (`ValidationError`).
- A non-loopback `admin.address` without `allowPublicAdmin`
  (`ValidationError`).
- An invalid admin socket address, or an overlap between either admin
  listener and another listener (`ValidationError`). Use IPv4 literals or
  bracketed IPv6 literals. Metrics requires a port from 1 to 65535. The
  management address also accepts port 0 for dynamic allocation.
- A referenced Policy that does not exist (`ConfigRenderError`).
- An inline filter `config` setting a controller-reserved key
  (`ConfigRenderError`).
- A cluster `config` setting a key rendered from a typed cluster field, or
  containing a `praxis://files` URI (`ConfigRenderError`).
- A referenced Secret that is missing or lacks a key (`UnresolvedRefs`, with
  a 30-second retry poll).
- A declared file source that is missing or lacks an explicitly-requested
  key (`UnresolvedRefs`, with the 30-second retry poll).
- A `praxis://files` URI that is malformed, names a file the using entry does
  not itself declare (a sibling filter's declaration does not count), or uses
  the chain-root form without the entry declaring any files
  (`ConfigRenderError`).
- A `bindAddress` change that conflicts with the retained Service IP families
  (`ServiceFamilyConflict`).

### Not validated anywhere

- Whether an `inlineFilter.type` or rendered configuration is accepted by the
  Praxis build — the controller cannot know the runtime's registered filters
  (tracked in
  [#83](https://github.com/praxis-proxy/gateway-controller/issues/83)). At
  startup, bad configuration keeps the pod from becoming ready; a failed hot
  reload leaves the previous configuration serving while the pod stays ready.
- Policy document semantics — only YAML well-formedness is checked.
- `filter.contextHeaders` keys and header prefixes — documented in the field
  description, but neither the schema nor the controller enforces them; the
  policy engine rejects violations at runtime.

## Immutability: Service IP families

A Kubernetes Service's allocated IP families are immutable. The controller
derives the required families from the listeners' `bindAddress` values
(`0.0.0.0` → IPv4, `::` → either family, an IPv6 literal → IPv6) and, when a
spec change would drop a family the Service retains or add one it lacks,
rejects the change **before publishing** with `Programmed=False`,
reason `ServiceFamilyConflict` — the message names the conflict and the two
ways out: revert the `bindAddress`, or delete the Service to reallocate.
Configuration and workload are left at the last published revision.

## Generated resources

The controller owns and manages, per Proxy, all in the Proxy's namespace:

| Resource | Name | Notes |
|---|---|---|
| ConfigMap | `{proxy}-config-{layout-key}` | Key `config.yaml` — the rendered native configuration. Mounted read-only at `/etc/praxis/config`. The layout key covers file projections, Policy document filenames, ServiceAccount name, token projection declarations, the metrics bind and the collector endpoint. A changed key publishes under a new name and rolls the Deployment; the previous layout's ConfigMap is retained until rollout convergence. |
| ConfigMap | `{proxy}-policies-{layout-key}` (when Policies are referenced) | The rendered document of every referenced Policy, one key per document (`{namespace}_{name}.yaml`; chain-prefixed for file-referencing policies). Whole-mounted read-only at `/etc/praxis/policies`, where the rendered policy filter's `config_path` points. It uses the same layout key as the main configuration. Document-only edits preserving paths and mounts update in place without a rollout; the consumer must reload them. |
| Deployment | `{proxy}` | One `praxis` container running `praxis --config /etc/praxis/config/config.yaml`. Pod template annotation `praxis.io/startup-revision` changes only for restart-requiring settings. |
| Service | `{proxy}` | One port per listener (port name = listener name, `targetPort` by name). |

See the [rollout rules and three hashes](operations.md#the-three-hashes) for the
inputs that change the Pod template and the distinction between declaration
changes and content updates.

Children carry `app.kubernetes.io/managed-by: gateway-controller` and a
controller owner reference, so the cluster's garbage collector deletes them
with the Proxy. The controller refuses to adopt or overwrite an existing
object at these names that it does not control — a foreign object at a child
name is a conflict, reported as an error, never silently absorbed. When no
spec listener is reachable from the pod IP (every listener binds a specific
address or a wildcard of a family the pod IP lacks), the controller also
renders a dedicated readiness listener — a wildcard-bound
`static_response` health chain the kubelet's TCP probe targets; it cannot
route application traffic.

Referenced-but-unowned objects (Policies, Secrets) are not garbage collected
with the Proxy.

## Compatibility

`v1alpha1` is the shipped version. New fields land as optional; anything
removed or renamed is a migration, announced in advance. A field the schema
does not describe is pruned silently on write — or rejected outright when
the client requests strict field validation, kubectl's default — so only a
read-back proves a submitted field persists, which is what the integration
suite asserts. The exception is `inlineFilter.config`, which preserves
unknown fields (`x-kubernetes-preserve-unknown-fields`): filter-specific
keys persist there even though the schema does not name them.
