# Status Reference

This reference documents the status the controllers write for `praxis.io/v1alpha1`
Proxy and Policy resources: every condition type, every reason string the
controllers emit, every status field, and — most importantly — what each claim
does **not** mean. Status is the contract between the controller and whoever
reads it; overstated status is a defect.

The condition types are declared in
[`api/praxis/v1alpha1/common_types.go`](../api/praxis/v1alpha1/common_types.go);
the reasons are written by
[`pkg/controller/praxis/proxy_controller.go`](../pkg/controller/praxis/proxy_controller.go)
and
[`pkg/controller/praxis/policy_controller.go`](../pkg/controller/praxis/policy_controller.go).

Conditions follow the Kubernetes `metav1.Condition` shape (`type`, `status`,
`reason`, `message`, `observedGeneration`, `lastTransitionTime`). Reason strings
are stable identifiers: alert and tooling on the **reason**, not the message,
which is human-oriented and may be truncated to the API server's 32 KiB
condition limit (`truncateToRuneBoundary`, `maxConditionMessageLen`).

## Proxy status

A Proxy's status is written by exactly one controller (the proxy controller).
The four general condition types are set on it. `TokenProjectionsApplied` is present when the Proxy requests an explicit ServiceAccount or token projections, and while their removal is pending publication.

### Condition types

| Type | Meaning |
|---|---|
| `Accepted` | The spec is valid and the configuration rendered. |
| `ResolvedRefs` | Every referenced object (Policy, Secret) was found with the required keys. |
| `Programmed` | The rendered configuration and workload were written to the cluster. |
| `Ready` | The Deployment finished rolling out the startup revision. |
| `TokenProjectionsApplied` | The owned Deployment template matches the requested identity and additional token projections. |

The intended steady state is `Accepted=True`, `ResolvedRefs=True`,
`Programmed=True`, `Ready=True`, with `status.observedGeneration` equal to
`metadata.generation`. A Proxy converges through these conditions in order:
publication stages run in order; workload readiness is also observed when a
publication stage is blocked.

### Reason vocabulary

Every reason the proxy controller writes, and what it claims:

| Condition | Status | Reason | Claims |
|---|---|---|---|
| `Accepted` | `True` | `Valid` | The spec passed controller validation and the native configuration rendered. |
| `Accepted` | `False` | `ValidationError` | The spec failed controller-side validation. All four conditions are set `False` with this reason. |
| `Accepted` | `False` | `ConfigRenderError` | Rendering the native configuration failed (for example: a referenced Policy does not exist, or an inline filter or cluster config sets a controller-reserved key). |
| `ResolvedRefs` | `True` | `ResolvedRefs` | All references resolved: Policies during rendering; Secrets (TLS certificates, `secretEnv`) and file sources (the Secrets and ConfigMaps behind `praxis://files`) against the cluster. |
| `ResolvedRefs` | `False` | `ConfigRenderError` | Rendering failed — reported here even when every reference resolves (for example, an inline filter or cluster config setting a controller-reserved key). |
| `ResolvedRefs` | `False` | `UnresolvedRefs` | A referenced Secret or file source (Secret or ConfigMap behind `praxis://files`) is missing, lacks a required key, or cannot be read (for example, `Forbidden`). The controller requeues every 30 seconds to poll for it. |
| `ResolvedRefs` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |
| `Programmed` | `True` | `ConfigPublished` | The configuration, any policy documents, the Deployment and the Service were all published. `publishedRevision` was assigned. |
| `Programmed` | `False` | `ConfigMapPublicationFailed` | The controller failed to publish the configuration ConfigMap and will retry. |
| `Programmed` | `False` | `PolicyDocumentsPublicationFailed` | The controller failed to publish the policy documents ConfigMap and will retry. |
| `Programmed` | `False` | `DeploymentPublicationFailed` | The controller failed to publish the Deployment and will retry. |
| `Programmed` | `False` | `ServicePublicationFailed` | The controller failed to publish the Service and will retry. |
| `Programmed` | `False` | `ServiceFamilyConflict` | A `bindAddress` change conflicts with the IP families the Service controlled by this Proxy retains; the change is rejected before anything is published. Services not controlled by this Proxy produce an ownership conflict error instead. |
| `Programmed` | `False` | `ConfigMapSizeLimitExceeded` | The rendered native configuration or the collected policy documents exceed the ConfigMap admission limit; the publication is rejected before any child is written, so the previously published configuration and its `publishedRevision` are retained. |
| `Programmed` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |
| `Ready` | `True` | `DeploymentReady` | The Deployment rolled out the startup revision, including the declared token volumes and mounts: replicas, updated replicas, and ready replicas all equal the desired count. |
| `Ready` | `False` | `NoReadyReplicas` | The Deployment is missing, or zero of the desired replicas are ready. |
| `Ready` | `False` | `RollingOut` | The Deployment has not reached the requested startup settings and replica readiness. A rollout may be in progress, or publication may be blocked before the requested workload changes can be applied. |
| `Ready` | `False` | `ValidationError` | The spec failed validation (set together with the other conditions). |
| `TokenProjectionsApplied` | `True` | `Applied` | The stored owned Deployment template matches the requested identity and managed token inventory. |
| `TokenProjectionsApplied` | `False` | `DeploymentNotFound` | No Deployment owned by this Proxy was found. |
| `TokenProjectionsApplied` | `False` | `NotApplied` | The owned Deployment template does not match the request. |
| `TokenProjectionsApplied` | `False` | `ApplyFailed` | A Deployment write failed. |
| `TokenProjectionsApplied` | `Unknown` | `ReadFailed` | The Deployment template could not be read. |

### What each failure path writes

Failure paths do not reset every condition. A condition whose stage did not
run retains its value from the last successful reconcile. Each condition's
`observedGeneration` shows which spec generation it was computed for — but
generation alone does not flag staleness: without a spec change, a
reconcile that sets `ResolvedRefs=False` can leave `Programmed=True`
reporting the same generation, and a cluster change no event re-checks (a
Secret deleted after the last successful reconcile) is invisible to status
until the next reconcile. Read the conditions together.

| Path | Conditions written | Other conditions |
|---|---|---|
| Spec invalid (`ValidationError`) | All four set `False` | — |
| Render failed (`ConfigRenderError`) | `Accepted=False`, `ResolvedRefs=False`; `Ready` refreshed | `Programmed` retains its previous value |
| Unresolved Secret (`UnresolvedRefs`) | `ResolvedRefs=False`; `Ready` refreshed | `Accepted=True` (set for this generation before the check); `Programmed` retains its previous value |
| Oversized output (`ConfigMapSizeLimitExceeded`) | `Programmed=False`; `Ready` refreshed | `Accepted=True`, `ResolvedRefs=True` from this generation. `desiredRevision` records the rejected render; `publishedRevision` is retained. |
| Family conflict (`ServiceFamilyConflict`) | `Programmed=False`; `Ready` refreshed | `Accepted=True`, `ResolvedRefs=True` from this generation |
| Child write failed | `Programmed=False`, `Ready` refreshed | `desiredRevision` records the attempt. `publishedRevision` retains the last successful revision or stays empty if none succeeded. |
| Success | All four recomputed | — |

On the validation, render, unresolved-reference, oversized-output, and
family-conflict paths the reconcile does **not** requeue on error: the status
is the report, and the next reconcile comes from the next spec change, the
Policy event path (creating, editing, or deleting a referenced Policy
enqueues every referencing proxy), or, for unresolved references, the
30-second poll. Owned Deployment updates also trigger a reconcile. Unexpected
errors (API failures) are returned to the workqueue and retried with backoff.

On blocked publication paths the controller also attempts to refresh
`servingReplicas` and `Ready` from the owned Deployment. An invalid spec keeps
`Ready=False/ValidationError`; an unavailable workload read leaves the last
observation in place and is retried. These observations do not advance
`publishedRevision` or mark the configuration programmed.

On render, blocking-reference, oversized-output, family-conflict and child
write failures, the refreshed `Ready` message identifies the condition and
reason blocking publication for the current generation. It also reports
replica counts when available. A ready workload does not confirm that the
latest filter configuration is active. When the workload is not ready, the message directs
the user to resolve the publication failure before further workload changes
can be applied; `RollingOut` alone does not establish that a rollout has
started. Failure conditions from older generations and non-blocking token
reference diagnostics do not add this context to the current observation.

For an incomplete rollout, `Ready` reports "Deployment progress deadline
exceeded" when the Deployment has observed its current generation and reports
`Progressing=False/ProgressDeadlineExceeded`. The reason remains `RollingOut`
or `NoReadyReplicas`, according to the number of ready replicas. An older
Deployment observation does not add this diagnostic, and a completed rollout
reports `Ready=True/DeploymentReady`.

For example, adding a missing Policy reference without changing startup
settings sets `Accepted=False` and `ResolvedRefs=False` with reason
`ConfigRenderError` at the current generation. `Programmed=True/ConfigPublished`
retains the previously published generation, while `Ready=True/DeploymentReady`
is refreshed at the current generation if the existing workload remains ready.
Both revision fields stay unchanged because rendering failed before a new
revision could be computed.

### Status fields

| Field | Writer | Meaning |
|---|---|---|
| `observedGeneration` | proxy controller | The generation inspected by the last reconcile that persisted this field. Set in memory at the start of reconciliation; unexpected errors can leave its previous stored value. Per-condition `observedGeneration` is stage-scoped, so a retained condition may carry an older generation. |
| `desiredRevision` | proxy controller | A 12-hex-character digest of the rendered main configuration, image, `secretEnv` declarations, ServiceAccount name, and canonical token projection plan. Computed once rendering and reference resolution succeed, **before** children are written: it records intent. |
| `publishedRevision` | proxy controller | The digest assigned only after the ConfigMap, Deployment, and Service writes all succeeded. Records completed publishes, never partial ones. `desiredRevision` differing from `publishedRevision` is the publication-drift signal: the spec rendered, but the publish has not completed. |
| `servingReplicas` | proxy controller | Ready replicas reported by the Deployment (`0` when the Deployment is missing). Kept alongside the `Ready` condition deliberately: `Ready` is the boolean gate whose message is human-oriented, while `servingReplicas` is the numeric signal automation can read without parsing condition messages. |
| `serviceAccountTokens` | proxy controller | One entry per current token declaration, sorted by name, describing references in inline filters and referenced Policies. New inventories are limited to 64 declarations. |

Inventories admitted before this limit may exceed 64. They remain readable and
receive complete status; reduce them to 64 or fewer when changing the inventory.

Each token status has `name`, `referenceStatus`, `observedGeneration`, and an
optional `referenceCount`. `Referenced` means at least one typed file alias
names the token. `Unreferenced` means all inline and Policy declarations were
inspected and none name it. `Unknown` means inspection was incomplete and no
reference was found. The count is present only when inspection is complete,
including an explicit zero for `Unreferenced`. It counts aliases per filter
entry, including unused aliases and repeated Policy entries; repeated URI uses
in configuration do not increase it. A Policy edit can change this status
without changing the Proxy generation. It does not detect hardcoded paths or
prove runtime use.

`TokenProjectionsApplied` observes the stored Pod template, independently of
`Ready` and `Programmed`. It does not attest to automatic Kubernetes token
mounts, issuance, consumption, rotation, revocation, or replacement of old Pods.
The condition remains while withdrawal is pending and is removed after a
successful publication with neither an explicit identity nor managed tokens.
If the controller cannot establish that the Proxy snapshot is current, it
leaves the previous status in place and retries.

These are values on the reconcile path: each is set in memory when its stage
runs, and the stored status carries it only once that path's status patch
succeeds — a failed or conflicted patch leaves the previously stored values
in place.

For example, if revision A was published and the Deployment write for
revision B fails, the first failed attempt sets
`Programmed=False/DeploymentPublicationFailed` at the current generation.
`desiredRevision` is B and `publishedRevision` stays at A. Earlier writes in
the same attempt may already have changed resources. The controller retries
with backoff. A successful retry sets `Programmed=True/ConfigPublished` and
advances `publishedRevision` to B.

Each failed write increments `gateway_controller_publication_failures_total`
for its stage. The gauge `gateway_controller_publication_failed_proxies`
counts that Proxy once until publication succeeds or the Proxy is deleted.
A reconcile blocked before publication leaves the count unchanged for that
Proxy. The gauge tracks child writes even if the status patch fails. On the
first observation after a restart, the controller uses the stored `Programmed`
reason if it cannot attempt publication. The count can be stale if a status
patch failed or a later check replaced the failure reason, for example with
`ServiceFamilyConflict`. The next publication attempt corrects the count.

Equality of the two revision fields alone cannot prove that the latest
spec was published. The publication ordering and status patch are in
[`ProxyReconciler.reconcile`](../pkg/controller/praxis/proxy_controller.go).

## Policy status

Policy status has **two writers**, split by field:

| Field / condition | Writer |
|---|---|
| `observedGeneration`, `effectiveRevision`, `usedBy`, `Accepted` | policy controller |
| `programmedBy`, `Programmed` | proxy controller (claims a render) and policy controller (prunes entries whose proxy no longer references the policy, including on Proxy deletion) |

Both patch with optimistic locking (`MergeFromWithOptimisticLock`): because a
merge patch replaces the conditions list wholesale, a patch computed from a
stale read conflicts instead of erasing the other writer's condition, and the
workqueue retries from a fresh read.

### Condition types

| Type | Meaning |
|---|---|
| `Accepted` | The `spec.document` parses as YAML. |
| `Programmed` | A published proxy configuration renders this policy. |

### Reason vocabulary

| Condition | Status | Reason | Claims |
|---|---|---|---|
| `Accepted` | `True` | `Valid` | The document parses as YAML. The controller does not validate policy document *semantics* — only the policy engine that loads the document can do that. |
| `Accepted` | `False` | `InvalidDocument` | The document is not valid YAML; the message is the parse error. |
| `Programmed` | `True` | `Rendered` | The policy's rendered filter entry — its `config_path` and typed filter options — is part of a proxy's **published** configuration. |
| `Programmed` | `False` | `NotRendered` | No proxy references this policy in its desired spec — set when the last referencing proxy dropped the reference or was deleted; either writer uses this reason, so the condition stays coherent. Pruning follows the desired spec, not published configurations: if the last referencing proxy drops the reference but its replacement render fails, the entry is pruned while the last published ConfigMap still contains the policy. |

A newly created Policy that no Proxy references has only an `Accepted`
condition; `Programmed` appears once a proxy publishes a configuration that
renders it.

For `Programmed=True` (`Rendered`), the condition's `observedGeneration`
reports the policy generation **the render consumed** — not necessarily the
policy's current generation. The render and the status write read the
cluster at different times; if the policy is edited in between, the
condition still reports the consumed one rather than claiming the newer,
unrendered generation. For `Programmed=False` (`NotRendered`), no render is
involved: the condition reports the policy's current generation at the time
of the last removal — a dropped reference or a pruned entry.
`programmedBy` entries are `namespace/name` strings of the referencing
proxies.

### Status fields

| Field | Writer | Meaning |
|---|---|---|
| `observedGeneration` | policy controller | The generation this policy reconcile inspected. |
| `effectiveRevision` | policy controller | A 12-hex-character digest of the policy spec. A content identity, not a diagnosis: two policies with identical specs share a revision, and reverting an edit restores it, independently of the metadata generation counter. Nothing in this controller consumes it; it is exposed for tooling that needs to correlate spec content. |
| `usedBy` | policy controller | `namespace/name` of every Proxy whose spec references this policy — computed from the specs, whether or not those proxies have published. Sorted. |
| `programmedBy` | proxy controller (claims), policy controller (prunes) | `namespace/name` of every Proxy whose **published** configuration renders this policy. Sorted. `usedBy` and `programmedBy` differ by publication: a proxy that references but has not (yet) published appears in `usedBy` only. Entries whose proxy no longer references the policy are pruned by the policy controller, so the two fields cannot disagree about who references the policy. |

## Non-claims

These are the claims the status deliberately does **not** make. Tooling that
reads them as stronger guarantees is wrong:

- **`publishedRevision` is not runtime acknowledgement.** It records that the
  configuration and workload were written. It does not confirm that any pod
  has reloaded the configuration. There is no per-pod reload confirmation.
- **Proxy revisions do not identify all mounted content.** Secret and ConfigMap
  source contents, issued token values and generated Policy document contents
  are excluded from the Proxy revision hash. A document-only Policy edit that
  preserves the rendered main configuration leaves `desiredRevision` and
  `publishedRevision` unchanged. See the
  [three hashes](operations.md#the-three-hashes) for revision and rollout inputs.
- **`Ready` reports Deployment rollout, not config-reload acknowledgement.**
  `DeploymentReady` means the rollout of the *startup revision* completed —
  the revision recorded in the pod template annotation. A filter-chain change
  that hot-reloads without a rollout does not flip `Ready` and is not
  acknowledged by any condition.
- **`servingReplicas` counts ready replicas** — replicas whose readiness probe
  passed. It does not confirm those replicas loaded `desiredRevision`.
- **`Accepted=True` does not mean the runtime can start.** Filter types are
  not validated against the Praxis build's registered filters (tracked in
  [#83](https://github.com/praxis-proxy/gateway-controller/issues/83)); a
  configuration the runtime rejects at startup keeps `Programmed=True` while
  the pod never becomes ready (`Ready=False`, `NoReadyReplicas`).
- **Policy `Programmed=True` does not mean the runtime loaded the policy.**
  The documents are published and mounted — the per-proxy policies ConfigMap
  is whole-mounted at `/etc/praxis/policies`, and the rendered `config_path`
  points into it — but the controller never observes the policy engine
  loading them: a document the runtime rejects at startup keeps
  `Programmed=True` while the pod fails readiness (`Ready=False`,
  `NoReadyReplicas`). See [Operations](operations.md#known-limitations).
- **`programmedBy` can lag a Proxy deletion the controller never observed** —
  the manager was down when it happened, or the enqueue was lost with it. The
  delete event itself prunes the entry on the reconcile it enqueues; a missed
  one heals only at the informer resync (controller-runtime defaults to ten
  hours) or the next event touching the policy — the same backstop `usedBy`
  relies on.

## Observing status

```console
kubectl get proxy <name> -o jsonpath='{.status.conditions}' | jq
kubectl get policy <name> -o jsonpath='{.status}' | jq
kubectl describe proxy <name>      # conditions table
kubectl get proxies -w             # print columns: Image, Replicas, Ready, Age
kubectl get policies -w            # print columns: Accepted, Age
```
