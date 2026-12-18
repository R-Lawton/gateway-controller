# Operations Guide

How the controller behaves in operation: what changes reach the running
gateway and how, what happens when things fail, and the resource-access and
security posture it runs with. The [status reference](status-reference.md)
covers what status reports; this covers what the controller actually does.

For administrator intervention during a stalled token withdrawal, use the
[ServiceAccount token withdrawal runbook](runbooks/withdraw-service-account-token.md).

## Configuration changes: the reload matrix

Kubernetes [triggers a Deployment rollout](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#updating-a-deployment)
when its Pod template (`.spec.template`) changes. The controller makes restart
requirements visible through a startup-revision annotation and layout-keyed
ConfigMap names. A change to `publishedRevision` alone does not trigger a rollout.

### The three hashes

| Hash | Inputs | Purpose |
|---|---|---|
| Desired/published revision | Rendered main configuration, `spec.image`, `spec.secretEnv` declarations, `spec.serviceAccountName`, and the canonical token projection plan. | `status.desiredRevision` records publication intent. The same hash becomes `status.publishedRevision` after publication succeeds. |
| Startup revision | `spec.listeners`, `spec.admin`, `spec.insecureOptions`, image, Secret environment declarations, ServiceAccount name, and the canonical token projection plan, plus `spec.runtime.logging` and `spec.telemetry` **when set** — unset fields contribute nothing, so a controller upgrade does not roll proxies that use neither. | Written to the Pod template's `praxis.io/startup-revision` annotation. A changed value triggers a rollout. |
| Mount-layout key | File source kinds, namespaces and names, consuming chains, selected keys, whole-source selections, mount paths, generated Policy document filenames, ServiceAccount name, the canonical token projection plan, metrics bind and collector endpoint. | Determines generated ConfigMap names. Changed names change the Pod template's volume references and trigger a rollout. |

The desired/published revision hashes the rendered **main** configuration, not
every mounted file. Referenced Secret and ConfigMap contents, issued token values,
and generated Policy document contents are excluded from all three hashes.
Listener TLS mounts are covered by the startup revision rather than the
mount-layout key. File projections and Policy document filenames are sorted;
validation-only required keys are excluded from the layout key.

A change to `admin.metricsAddress` or `telemetry.otlpEndpoint` selects a new
ConfigMap pair. A pod restarting during the rollout keeps its old configuration
alongside its original readiness probe and Secret references. The controller
prunes superseded ConfigMaps after the rollout completes.

The controller computes `desiredRevision` before publication and assigns
`publishedRevision` after the configuration, Deployment and Service writes
succeed. These values reach stored status only when the status patch succeeds.
Publication does not wait for a rollout to finish or for Pods to reload files.
See the [status reference](status-reference.md#status-fields) for status patch
semantics and readiness reporting.

The inputs are defined by `desiredRevision` and `startupRevisionWithTokens` in
[`proxy_config.go`](../pkg/controller/praxis/proxy_config.go), and
`mountLayoutKey` in [`filerefs.go`](../pkg/controller/praxis/filerefs.go).
[`proxy_controller.go`](../pkg/controller/praxis/proxy_controller.go) publishes
the ConfigMaps and builds the Pod template.

### Rollout triggers

These outcomes assume the edit passes validation and reference resolution, and
publication succeeds.

| Change | Mechanism | Pod impact |
|---|---|---|
| Filter chain contents — filters, inline configs, conditions, chain-level conditions, policy filter options (with file projections and Policy document filenames unchanged); `clusters` | ConfigMap update only | **Hot reload**: Praxis's config watcher reloads without restarting pods. |
| Inline-filter or Policy `files` — a change to effective sources, selected keys or mount paths | New layout-keyed ConfigMaps and pod template | **Rollout**: publish a new main configuration and, where needed, documents ConfigMap so surviving pods do not reload paths they cannot mount. Retain the previous ConfigMaps until rollout convergence. Reordering file declarations alone preserves the layout and projection order. |
| Generated Policy document filenames — adding, removing or changing a mounted document path | New layout-keyed ConfigMaps and pod template | **Rollout**: keep the main configuration and its referenced documents together for each layout. |
| `listeners` (name, port, bind, TLS), `admin` (either address), `insecureOptions`, `image`, `secretEnv` | Pod template change (startup revision) | **Rollout**: replacement pods start with the new settings; old pods drain. |
| `runtime.logging` (output, nonBlocking) | Pod template change (startup revision) | **Rollout**: the runtime initializes its log subscriber once per process; a reload validates the block but does not re-initialize it. |
| `telemetry` (serviceName, otlpEndpoint, samplingRatePpm) | Pod template change (startup revision) | **Rollout**: the runtime initializes its tracing provider once per process and ignores telemetry changes on reload, so the rollout is the only signal an edit took effect. |
| `runtime.logOverrides` | ConfigMap update only | **Hot reload**: the config watcher re-applies module levels without restarting pods. Reordering the list also renders identical config. |
| `metrics.filterDuration` | ConfigMap update only | **Hot reload**: the config watcher re-applies metric collection settings without restarting pods. |
| `serviceAccountName` | All three hashes change; Pod ServiceAccount and ConfigMap references change | **Rollout**: replacement pods use the new identity. |
| `serviceAccountTokens` — add, remove or rename a projection; change its audience or effective requested lifetime | All three hashes and token projection volumes change | **Rollout**: replacement pods use the new projection declarations. |
| Reorder token declarations, or replace an omitted lifetime with `expirationSeconds: 3600` | Canonical token plan stays unchanged | None — no hash or Pod template change. |
| Existing Policy document content, with mounts, filenames and rendered main configuration unchanged | Update the documents ConfigMap in place | No rollout; the consumer must reload the document. Proxy revisions stay unchanged. |
| Contents of an existing mounted Secret or ConfigMap; rotation of an existing projected token | Kubernetes refreshes mounted files | No rollout or hash change; the consumer must reread the files. |
| Contents of a Secret used by `secretEnv` | No template change | No rollout or hash change; existing containers retain their environment values until restarted. |
| `replicas` | Deployment scale | **Scale**: no template change, no restart. |
| `service.type` | Service update only | None — the Service type changes; pods are untouched. |

Notes:

- [ConfigMap projection is asynchronous](https://kubernetes.io/docs/concepts/configuration/configmap/#mounted-configmaps-are-updated-automatically): the kubelet propagates the updated
  volume to running pods on its own schedule, so a hot reload is not
  immediate. The e2e suite allows four minutes for the propagation plus
  reload.
- A filter-chain change during a **startup-only** rollout (for example, a listener
  or image edit) applies to replacement pods at startup and to surviving pods
  via hot reload — the ConfigMap name is unchanged. During a **layout** rollout
  it does not reach
  surviving pods: they still mount the previous layout's ConfigMap, which the
  controller no longer updates, so they keep the old configuration until
  replaced.
- Bad configuration at startup prevents the pod becoming ready: the readiness
  probe (a TCP connect against a listener the kubelet can reach) only passes
  once Praxis has bound its listeners. A failed **hot** reload leaves Praxis
  serving its previous configuration.
- Mounted-file refresh does not prove that a filter applied the change. The
  consumer must reread or reload the file; a value cached at startup remains
  unchanged until that consumer is rebuilt or restarted.
- Policy document contents are published separately from the main configuration.
  A document-only edit that preserves mounts, filenames and rendered main
  configuration can publish different Policy content while `desiredRevision`
  and `publishedRevision` stay unchanged. These fields are not digests of all
  mounted content or proof of runtime reload.

### Token declarations and rotation

[`planServiceAccountTokens`](../pkg/controller/praxis/serviceaccount_tokens.go)
sorts `spec.serviceAccountTokens` by name and defaults the requested lifetime to
3600 seconds. Reordering declarations or explicitly setting that default leaves
all three hashes unchanged. Changing a projection's name, audience or effective
requested lifetime changes the plan, even if no filter currently references it.
The issued lifetime is determined by cluster configuration.

The hashes contain the projection plan, not issued token values. Kubernetes
[rotates the token at the existing path](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#serviceaccount-token-volume-projection);
the consuming filter or client must reread the file to use the replacement.
Rotation does not change the Pod template or Proxy revisions.

## Rollback

To roll back configuration, restore the Proxy spec (for example, re-apply the
previous manifest) — and, if a referenced Policy's `spec.filter` was edited,
restore that Policy too: rendering copies the policy's filter options into
the proxy's ConfigMap, so restoring the Proxy alone does not revert them. The
controller converges back: filter-only changes hot reload back;
restart-requiring changes roll out replacement pods.

A Deployment rollback (`kubectl rollout undo`) is **not** a configuration
rollback: it only returns the pod template, while the live ConfigMap still
carries the current rendered configuration. Replacement pods started by a
Deployment rollback load the *current* config. After a layout-keyed rollout
it is worse: the controller prunes the previous layout's ConfigMaps once the
rollout completes, so the undone template can reference a ConfigMap that no
longer exists — its replacement pods cannot mount any configuration.
Reconciliation restores the controller's template on the next event. Restore
the Proxy spec instead.

## Unresolved references

Listener certificate Secrets and inline/Policy file-source Secrets and
ConfigMaps are watched. Creation, data or metadata updates, deletion and
recreation enqueue the consuming Proxies without a Proxy or Policy edit.
Source indexes include unresolved references, so a later-created source can
recover them; kind and namespace are part of each key. An unreferenced source
enqueues no Proxies. Metadata-only edits still recheck resolution but do not
change revisions or roll Pods.

The reconcile retains its 30-second unresolved-reference poll as a fallback.
Secrets referenced only by `secretEnv` have no event routing: recovery polls
while unresolved, and deletion after resolution is noticed on a later reconcile.
Policies are watched: their create, edit, deletion, and
recreation events enqueue the referencing proxies. Proxy updates that
change only `.status` reconcile nothing: the proxy controller filters
them out, and the policy controller's Proxy watch enqueues policies
only on Proxy creation, deletion, and spec (generation) changes. The
behavior when a reference is missing:

- A referenced **Policy** missing at render time fails the render:
  `Accepted=False`, `ResolvedRefs=False` (reason `ConfigRenderError`), and the
  last valid configuration stays published — running pods keep serving it.
  When the Policy is created, its create event enqueues every referencing
  proxy, which re-renders (`enqueuePolicyCreateProxies`); when it is deleted,
  the delete event enqueues the same re-render — it finds the referencing
  proxies through the Proxy-side reference index, which outlives the Policy —
  and that re-render fails the same way while `Programmed` retains its value:
  it reports that a configuration reached the ConfigMap, which the failed
  render left untouched.
- A referenced **Secret** (TLS certificate or `secretEnv`) missing or lacking
  a key: `ResolvedRefs=False` (reason `UnresolvedRefs`), and the reconcile
  requeues every **30 seconds** (`unresolvedRefRequeueInterval`) to poll for
  it. A Secret that cannot be read (for example, `Forbidden`) reports the
  same way. Nothing is published while a reference is unresolved — the
  controller does not publish a pod that would block on a missing Secret
  volume or env key. The last valid configuration stays published and its
  pods keep serving it; a replacement pod depends on the Secrets the
  retained Deployment references, so an unresolved reference in a spec
  change that has not published does not block replacement — only a Secret
  the published configuration itself needs, once missing, does.
- A declared **file source** (an inline or Policy `files` Secret or ConfigMap) missing
  or lacking an explicitly-requested key: the same `UnresolvedRefs` reporting
  and 30-second fallback poll, with source events triggering earlier checks.
  A reference that selects a single `key` requires it
  even when a sibling reference mounts the whole source; a whole-source
  projection tolerates any contents. Messages name the chain, kind, source,
  and key — never values. A `praxis://files` URI that is malformed or names
  an undeclared file fails rendering instead (`ConfigRenderError`).
- Editing a referenced Policy bumps its generation, which re-renders every
  referencing proxy. Deleting a referenced Policy enqueues them too (see
  above); a delete and recreate close enough together can be collapsed by
  the workqueue into a single reconcile that sees only the replacement.
  Recreating a Policy is announced by the create event, which re-renders
  referencing proxies and re-records the new incarnation's UID.

Across many broken proxies, each polls every 30 seconds — real API server
load to budget for.

## Resource access and RBAC

The manager's ClusterRole (`config/rbac/role.yaml`, generated from the
controller's markers) grants exactly:

| Resource | Verbs |
|---|---|
| `proxies`, `policies` (praxis.io) | get, list, watch (+ create/update/patch/delete on `proxies`) |
| `proxies/status`, `policies/status` | get, update, patch |
| `proxies/finalizers` | update |
| `configmaps`, `services`, `deployments` | get, list, watch, create, update, patch, delete |
| `secrets` | get, list, watch — read only; never create, update, label or delete |

The access posture behind those grants:

- **Secret contents are never cached.** Each reference resolves as one direct
  `Get` through the uncached reader. The manager does run one cluster-wide
  Secret watch, for listener certificates and file sources, but it is metadata-only
  (`PartialObjectMetadata`): the informer holds names, namespaces, labels and
  resource versions, never `data`. A cache transform additionally strips
  annotations and managed fields, because `kubectl apply` records the whole
  object — `data` included — in
  `kubectl.kubernetes.io/last-applied-configuration`.
- **ConfigMap and Secret metadata watches are unfiltered**, retaining metadata
  for all such objects cluster-wide in the shipped manager. Source and TLS
  reference indexes bound event fan-out to affected consumers. User-owned
  sources are never labelled or changed. ConfigMap metadata has the same
  annotation/managed-field stripping as Secret metadata, and its informer also
  delivers owned ConfigMap events. Contents are read through the direct reader,
  including native and Policy-document publication reads in embedded managers
  that omit `ClientOptions()`. Pruning lists metadata through that same informer.
- **Deployment and Service caches are label-scoped** on
  `app.kubernetes.io/managed-by: gateway-controller`. Direct reads keep foreign
  and unlabelled children visible to ownership guards and permit the
  `default/kubernetes` Service family read. ServiceAccounts have their own
  unscoped metadata-only watch and direct content reads.
- **Proxy and Policy informers stay unscoped** — their count is the
  controller's own usage.
- Lists against the custom resources go through Policy-reference, ProgrammedBy,
  TLS, ServiceAccount and file-source field indexes. Source lookup first finds
  inline consumers and Policies by kind/namespace/name, then consuming Proxies
  through the Policy-reference index. It does not scan every Proxy or Policy.

## Secret handling

The controller checks only **key presence** for referenced Secrets (`tls.crt`
/ `tls.key` for certificates, the named key for `secretEnv`). Secret values
never appear in status, conditions, logs, or the rendered configuration. The
workload receives Secret material only through Kubernetes' own projection:
environment variables (`secretEnv`) and volume mounts (TLS certificates).

Changing the content of a **listener certificate** Secret enqueues the proxies
that reference it, which re-resolve the reference and update `ResolvedRefs`.
The certificate itself reaches the runtime through the
[kubelet's projected-volume refresh](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod).
Rotation changes none of the three hashes and triggers no rollout. The runtime
must reread the file to serve the replacement; see the
[listener TLS guide](guides/listener-tls.md) for supported-runtime behaviour.

Secret file-source changes also enqueue their inline and Policy consumers.
Successful re-resolution does not prove a runtime reload: consumers of mounted
files must reread them. Secrets referenced only by `secretEnv` do not enqueue
Proxies when their content changes.
[Secret environment values remain fixed until the container restarts](https://kubernetes.io/docs/tasks/inject-data-application/distribute-credentials-secure/#define-container-environment-variables-using-secret-data).
Any `spec.secretEnv` change
edits the pod template and rolls out new pods (the field is part of the
startup revision).

## Security posture

The manager Deployment (`config/manager/manager.yaml`) runs:

- non-root, with a read-only root filesystem
- all capabilities dropped, `seccompProfile: RuntimeDefault`,
  `allowPrivilegeEscalation: false`
- leader election, health probes on `:8081`
- resource requests 10m CPU / 64Mi memory, limits 500m / 128Mi

The ClusterRole grants `list` and `watch` on `secrets` cluster-wide, which any
watch-based certificate rotation requires. Treat it as a privileged grant:
`PartialObjectMetadata` is a request-side content negotiation, not an
authorisation boundary, so anything able to use the manager's ServiceAccount
token can read the contents of every Secret in the cluster. Clusters with
admission policy that forbids `list`/`watch` on `secrets` cannot run the
manager as shipped.

Apply RBAC before the image when upgrading. The Secret informer starts with
the controller, after this replica wins the leader election; if the grant is
missing, the cache never syncs, the manager exits on the two-minute
`CacheSyncTimeout`, and the whole controller crash-loops rather than failing
only the Secret path. Both probes are liveness/readiness pings and do not
distinguish this state.

The management and metrics listeners are unauthenticated. Publishing a
non-loopback management address requires `insecureOptions.allowPublicAdmin`.
The separate metrics listener accepts non-loopback binds independently.
Restrict access to trusted scrapers. See the
[API reference](api-reference.md#admin-and-insecure-options).

The other `insecureOptions` — `allowPrivateEndpoints` and
`allowPrivateUpstreams` — relax the runtime's private-address (SSRF)
protections; see the [API reference](api-reference.md#admin-and-insecure-options).

Condition messages that quote spec content (validation errors, render errors,
unresolved references) are truncated to the API server's 32 KiB condition
limit on a rune boundary.

## Deletion and cleanup

- **Children** (ConfigMap, Deployment, Service) carry controller owner
  references and the managed-by label; the cluster's garbage collector
  deletes them with the Proxy.
- **Referenced-but-unowned objects** (Policies, Secrets) are not touched by
  Proxy deletion.
- **Policy status**: dropping a policy reference from a Proxy spec removes
  the proxy from the policy's `programmedBy` — including references from
  other namespaces, found through the `programmedBy` field index — and a
  policy left with no proxies reports `Programmed=False` (`NotRendered`).
  Deleting a Proxy converges the same way: the policy controller prunes
  `programmedBy` entries whose proxy no longer references the policy, and a
  delete the controller never observes heals at the informer resync (ten
  hours by default) or the next event touching the policy — the same
  backstop `usedBy` relies on.

## Known limitations

Current behavior, tracked in issues — documented as-is, not promised:

- **Secret/ConfigMap file sources are same-namespace only**
  ([#93](https://github.com/praxis-proxy/gateway-controller/issues/93)).
  Inline-filter `files` and Policy `files` are fully wired — resolved,
  mounted, and rewritten (see the [reload matrix](#configuration-changes-the-reload-matrix)) —
  but only against Secret and ConfigMap sources in the proxy's own
  namespace. Token-only Policies can be in another namespace: their token
  references resolve against the consuming Proxy's declarations. See the
  [file dependencies guide](guides/file-dependencies.md#reference-rules).
- **Filter types are not validated against the Praxis build**
  ([#83](https://github.com/praxis-proxy/gateway-controller/issues/83)):
  an unknown filter type renders and publishes; the pod fails to start.
- **No per-pod reload acknowledgement**: `publishedRevision` records
  completed writes; nothing observes that a running pod reloaded a
  hot-reloaded configuration (see [status non-claims](status-reference.md#non-claims)).

## Scaling notes

- ConfigMap, Secret and ServiceAccount metadata caches grow with cluster-wide
  resource counts, independently of how many sources Proxies reference.
  ConfigMap and Secret payloads and annotations are excluded. Source-reference
  indexes bound event fan-out to affected consumers, not informer memory.
- A rendered proxy ConfigMap embeds the rendered entry of every referenced
  policy (its typed filter options), and the per-proxy policies ConfigMap
  embeds a copy of each referenced document, so N proxies referencing one
  policy duplicate its rendered options and its document N times.
  `usedBy`/`programmedBy` grow with usage on the policy
  side.
- N proxies referencing one popular policy each patch that policy's status;
  optimistic-lock conflicts convert to workqueue retries. A policy
  referenced by very many proxies serializes its status writes.
- Every proxy with an unresolved Secret reference polls every 30 seconds
  (see [unresolved references](#unresolved-references)).

Measured limits: the e2e suite proves single-proxy convergence, hot reload,
and listener rollout on kind, with a four-minute budget for ConfigMap
projection plus reload. Multi-thousand-proxy behavior is inferred, not
measured.

## Operator metrics

The manager serves Prometheus metrics on plain HTTP port 8080 (disabled by
default; the shipped Deployment enables it): reconcile outcomes per
controller, unresolved-reference polling load, failed child publications by
stage, the number of Proxies with failed publications and policy status-write
conflicts by writer. The
[README](../README.md#operator-metrics) documents the full set, what each
metric claims, and how to scrape it.
