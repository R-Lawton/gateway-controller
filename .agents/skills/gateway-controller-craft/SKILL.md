---
name: gateway-controller-craft
description: "The control-plane correctness discipline for this repository (praxis-proxy/gateway-controller, a Kubernetes controller managing Proxy and Policy CRDs). Layer on top of the generic agent-skills for ANY work here — writing or modifying controller, API, manifest, or test code; reviewing PRs and diffs; creating, triaging, or discussing issues; investigating controller behaviour; designing features or API changes; writing controller documentation. Covers the eight axes every change is assessed against: cache footprint and resource access, reconciliation and convergence, watches and dependency changes, scale and resource size, status correctness, ownership and deletion, API and security boundaries, and verification suite selection."
---

# Gateway Controller Craft

## Overview

This repository is the control plane for the Praxis AI Gateway data plane:
Kubernetes controllers that translate user-facing CRDs into the ConfigMap,
Deployment and Service the runtime needs. Two API layers share one tree (see
Layout in AGENTS.md): praxis (`praxis.io` Proxy and Policy — the proxy
controller renders config, publishes children, tracks policies; the policy
controller validates documents, computes UsedBy) and the aigateway facade
(`aigateway.praxis.io` AIGateway and Tenant), whose AIGateway reconciler
renders and owns a Proxy while the Tenant reconciler still only validates
and patches status. Describe what the code does today, layer by layer —
the facade lowers incrementally, and a claim true of one reconciler may
not be true of the other.

This skill is the **domain layer on top of the generic agent-skills**. The
generic skills encode process (review before merge, tests as proof, spec before
code); this skill encodes what *this* codebase is actually at risk of getting
wrong. Every change, review, issue, and investigation here is assessed against
eight axes.

**Stance: be adversarial where it matters.** The axes are not a checklist for
confirming that a change looks right. Walk each one trying to *break* the
change: construct the missed watch window, the concurrent status write, the
policy deleted and recreated at the same generation, the list that grows with
the tenant, the Secret that leaks into a log line. A review that cannot say
how it tried and failed to break the change has not reviewed it. Apply this
rigour where failure has consequences — reconciliation, status truth,
ownership, security boundaries — including to your own work before proposing
it; skip it for trivial or stylistic changes, where manufacturing objections
is noise, not rigour.

The mechanical conventions (status `Patch` over `Update`, `apimeta.SetStatusCondition`
with unset `LastTransitionTime`, log levels, the apiserver/controller validation
split) live in `AGENTS.md`.
The suite-selection rules live in `test/README.md`. This skill covers the
*semantics* those mechanics must achieve; it does not restate them.

## Layering on agent-skills

| Generic skill active | This skill adds |
|---|---|
| `code-review-and-quality` | The eight axes below become the domain review axes alongside its five generic ones |
| `doubt-driven-development` | Its adversarial cross-examination is the stance this skill takes on every axis |
| `test-driven-development` | Axis 8 decides *which suite* can prove the behaviour before the test is written |
| `spec-driven-development`, `api-and-interface-design` | Axes 5 and 7 govern status design and CRD boundaries |
| `debugging-and-error-recovery` | The trigger questions are the inventory for localising which layer failed |
| `security-and-hardening` | Axis 7's Secret, RBAC, and status-trust specifics |
| `performance-optimization` | Axis 4's controller-specific costs: cache, API volume, contention |
| `observability-and-instrumentation` | Conditions are the user-facing signal; metrics are the operator's — the signal rule below demands both |

## Applying the axes by activity

| Activity | How to apply |
|---|---|
| Writing controller / API / test code | Axes 1–3 and 5–7 while implementing; axis 8 to choose the suite |
| Reviewing a PR or diff | All eight, as review axes; cite code for every finding |
| Creating or triaging an issue | State which axes the change touches, the expected behaviour, and how it will be verified (which suite, which scenario) |
| Investigating behaviour | Walk the trigger questions as an inventory; the answer must name a mechanism in the code, not an intention |

---

## Axis 1 — Cache footprint and resource access

**Trigger question:** *What does this change read or watch, through which client, and what does that cost?*

- Inventory every `Get`/`List`/`Watch` the change adds. For each: cached client
  or direct client, and why is that correct here? Count live (uncached or
  `APIReader`) `Get` calls per reconcile for the same object across stages and
  repeated references: reuse objects already fetched or written by
  `CreateOrUpdate`, deduplicate per-reconcile source reads without retaining
  data across reconciles, and read non-managed cluster objects (such as
  `default/kubernetes`) through `APIReader` rather than `Client` so scoped
  caches in downstream importers never hide them.
- Deployment and Service caches are label-scoped on managed-by (see
  `CacheOptions()`). A scoped cache hides unlabelled and foreign children, so
  `ClientOptions()` disables cache-backed reads for these types. Otherwise a
  child can appear absent and reconciliation loops on `AlreadyExists`.
  Test a foreign object occupying the name and a child missing the label.
  Owned children retain owner references and `setManagedByLabel`; event cache
  selection does not replace ownership checks.
- ConfigMaps and Secrets use unscoped metadata-only informers. ConfigMap
  ownership events and file-source events share one metadata informer;
  listener TLS and file-source events share the Secret metadata informer.
  Cache transforms strip annotations and managed fields because last-applied
  annotations can contain the full payload. Importers omitting `CacheOptions()`
  must supply equivalent transforms; `AddToManager` cannot install them on an
  existing cache. Metadata-only requests reduce retained data, not API authority.
- Secret and ConfigMap contents are read through `APIReader` (wired from
  `mgr.GetAPIReader()` in `AddToManager`), independently of `ClientOptions()`.
  The GETs inside both ConfigMap publication `CreateOrUpdate` calls must use
  this reader too. ConfigMap pruning lists metadata through the existing
  informer. A typed cached ConfigMap/Secret Get or List starts a second informer
  retaining full objects; test absence without creating that informer in the
  test. `DisableFor` remains a defence for the shipped manager's typed reads.
- Source indexes include kind and namespace/name, derived from inline Proxy
  files and Policy files even when rendering fails or a source is absent.
  Source events map through those indexes, then through the Policy-reference
  index to consuming Proxies; Secret routing also retains TLS consumers.
  Data-only changes must pass resourceVersion-based filtering. Retain the
  30-second unresolved-reference poll as fallback. SecretEnv-only references
  still rely on polling while unresolved and another event after resolution.
- Any type touched through the cached client starts an informer for it —
  cluster-wide unless scoped. Say what each new cached type adds to memory and
  watch traffic.
- **Event filtering is not cache filtering.** Predicates and map funcs decide
  which events enqueue reconciles; `cache.ByObject` decides what the cache
  holds. A watch with tight predicates still pays for the informer it sits on;
  a scoped cache hides objects the event path might expect to see.
- Retained payloads: what does the change hold across the reconcile (rendered
  documents, list results), and can any of it be Secret or credential
  material? Secret reads check key presence only; data never reaches status,
  logs, or rendered config.
- RBAC must match actual access: Secrets require `get`, `list`, and `watch`,
  never source mutation. Treat the cluster-wide read grant as privileged even
  with metadata-only requests. `make manifests` regenerates `config/rbac/role.yaml`;
  `make verify` catches drift between markers and committed manifests.

## Axis 2 — Reconciliation and convergence

**Trigger question:** *If this reconcile ran twice, a thousand times, or crashed halfway through, what would the cluster look like — and what guarantees the next reconcile?*

- Idempotency: desired state is computed from the spec and applied with
  `CreateOrUpdate`; an unchanged reconcile must not write. API-server-defaulted
  fields are rendered explicitly (`buildPodTemplate` emits defaults like volume
  `defaultMode` so a re-render matches the stored object;
  `TestReconcileProxy_UnchangedReconcileSkipsDeploymentUpdate` guards this).
  Any newly defaulted field needs the same treatment or every reconcile churns
  an update. Canonical ordering is the same discipline: `sortProjections`
  fixes file-projection order so a pure reordering of declarations — an
  identical mount layout — does not rewrite the pod template and roll the
  Deployment.
- Ordering under partial failure: status may claim only completed work.
  `DesiredRevision` records intent before the writes; `PublishedRevision` is
  assigned only after the ConfigMap, Deployment, and Service writes all
  succeed. The policy-documents ConfigMap is published before the Deployment
  that mounts it, and a mount-layout change prunes the superseded ConfigMap
  pair only after the rollout converges (`pruneOrphanConfigMaps`). Reference
  resolution completes before anything is published — an unresolved reference
  is reported in status, never published as a pod that cannot start.
- Stale reads: the reconciler reads a cache that lags the apiserver.
  Distinguish generation (an edit) from UID (a delete + recreate).
  `recordProxyOnPolicy` fails on UID mismatch because a policy recreated at
  the same generation number would otherwise be silently mis-recorded.
- Errors: return them so the workqueue retries with backoff; combine
  independent failures (`errors.Join`) so one bad policy does not mask the
  others. `RequeueAfter` polls for dependencies whose creation cannot trigger
  a reconcile.
- Restart recovery: no reconcile may depend on in-memory state from a previous
  run; everything is re-derived from the cluster.
- Multiple writers: Policy status has two writers. The policy controller owns
  Accepted / EffectiveRevision / UsedBy, and its prune (`pruneProgrammedBy`)
  drops ProgrammedBy entries whose proxy no longer references the policy,
  reporting Programmed=False/NotRendered when the list empties; the proxy
  controller owns the positive claims — recording ProgrammedBy entries and
  Programmed=True — because only it observes a render. A merge patch replaces
  the conditions list wholesale, so cross-writer patches use
  `MergeFromWithOptimisticLock` and rely on the workqueue retry from a fresh
  read.
- For every window where a missed update could leave stale state, **name the
  mechanism that guarantees another reconcile**: a watch mapping, an `Owns`
  trigger, a requeue poll — or the periodic resync as a last resort, said
  aloud if it is the answer.

## Axis 3 — Watches and dependency changes

**Trigger question:** *Which events reach the queue, what does each enqueue, and what happens on create, update, delete, and recreate?*

- Inventory `For`/`Owns`/`Watches` per controller. Proxy: `For(Proxy)` with
  `ignoreStatusOnlyProxyUpdates`, `Owns(ConfigMap)` with `OnlyMetadata`,
  `Owns(Deployment, Service)`, Policy create/update/delete handlers, and
  metadata-only Secret, ConfigMap and ServiceAccount source watches.
  Policy: `For(Policy)`, `Watches(Proxy)` for spec changes.
- Deletion: a deleted Policy's tracking entries die with it, but the proxy
  side outlives the deletion — its published configuration still contains
  the document and no other watch enqueues it — so Policy deletes are mapped
  (`enqueuePolicyDeleteProxies`): referencing proxies re-render, fail on the
  missing reference, and report `ConfigRenderError` while the last valid
  configuration stays published. A deleted-and-recreated policy is *replaced,
  not updated*: the replacement is announced by the create mapping
  (`enqueuePolicyCreateProxies`) so referencing proxies re-render and record
  the new UID, and a delete and recreate close together collapse into one
  reconcile that sees only the replacement. The same create mapping picks up
  proxies referencing a policy that did not exist when they last rendered.
  An owned child's deletion triggers its parent's `Owns` reconcile, which
  recreates it.
- Combined informer updates: one update can carry both a spec change
  (generation bump) and a ProgrammedBy membership change;
  `mapPolicyUpdateToProxies` evaluates the branches independently, and the
  workqueue deduplicates a proxy that lands in both.
- Reference removal: dropping a policyRef must eventually clean ProgrammedBy
  on the old policy — including entries in other namespaces — found by listing
  the ProgrammedBy field index (`reconcilePolicyProgrammedBy`), not by walking
  the current spec. A gone proxy cannot clean up after itself: the policy
  controller's prune (`pruneProgrammedBy`) drops its entries on the reconcile
  the delete enqueues — the shared Proxy informer drops a deleted proxy
  before distributing its delete event — and unobserved deletes heal at the
  informer resync.
- Count reconciles per event: a policy spec change enqueues every referencing
  proxy (index lookup); a proxy change enqueues each referenced policy. State
  the fan-out and what bounds it.
- An event that changes nothing the controller consumes should enqueue
  nothing. Whether filtering happens in predicates or inside the map funcs,
  verify unrelated status writes do not fan out reconciles. For every
  `Watches` or `WatchesMetadata`, name its predicate explicitly and verify it
  drops events that cannot change what the reconciler reads (such as updates
  on an existence-only dependency, or resyncs with an unchanged
  `resourceVersion`).

## Axis 4 — Scale and resource size

**Trigger question:** *What does this cost at the expected scale — and is that scale stated, measured, or guessed?*

- State the expected scale before assessing (proxies per cluster, policies per
  proxy, tenants per cluster). **Distinguish measured limits** (cite the test
  or benchmark that demonstrates them) **from inferred risks** (label them as
  inferred).
- Unbounded lists: every `List` must go through a field index
  (`IndexPolicyRef`, `IndexProgrammedBy`) or be bounded another way. A
  full-namespace list of proxies or policies per reconcile is a defect at
  scale, even when a test at N=3 passes.
- Duplication: each proxy renders its referenced policy documents into its
  own generated policy-documents ConfigMap, so N proxies referencing one
  policy duplicate its document N times. The native config and the policy
  documents are separate ConfigMaps, each size-validated against the ConfigMap
  admission limit before publishing (`validateConfigMapSizes`). Status
  duplicates too (ProgrammedBy, UsedBy grow with usage). Quantify what a
  large tenant does to that.
- Patch shape: status writes are merge patches against a single object (plus
  optimistic lock on shared policies). Never patch a list of objects where
  per-object patches are possible. Bound everything user-influenced that lands
  in status: condition messages quoting spec content are truncated
  (`truncateToRuneBoundary`, `maxConditionMessageLen`) because the apiserver
  rejects oversized conditions.
- Cache memory and API request volume: Deployment/Service informers are
  label-scoped; ConfigMap, Secret and ServiceAccount metadata informers cover
  the manager's namespace scope (cluster-wide by default). Proxy and Policy
  stay unscoped because their count is the controller's own usage. Count Gets
  and Patches per reconcile; note that every proxy with
  unresolved references polls every 30s — across many broken proxies that is
  real apiserver load.
- Contention on shared resources: N proxies patch one popular policy's status;
  optimistic-lock conflicts convert to retries. Say what that retry storm
  looks like at the stated scale.

## Axis 5 — Status correctness

**Trigger question:** *What does each status field claim, who writes it, and could it be lying?*

- Field ownership: name the writer of every field the change touches. Policy
  status is split between two controllers (see Axis 2); Proxy status is
  single-writer. A new status field needs a named owner.
- **Configuration publication is not runtime acknowledgement.** `Programmed`
  (reason `ConfigPublished`) means the ConfigMap, Deployment, and Service
  writes all succeeded and `PublishedRevision` was assigned; `Ready` means
  the Deployment rollout completed for the startup revision
  (`updateReadyStatus` checks replicas, observed generation, and the
  startup-revision annotation). `DesiredRevision` records intent;
  `PublishedRevision` records completed publishes. A condition must never
  claim runtime behaviour the controller has not observed. The full reason
  vocabulary and what each failure path writes is documented in
  `docs/status-reference.md` — keep that file and the code in agreement.
- observedGeneration: every condition write carries it. The policy `Programmed`
  condition reports the generation the *render consumed* — never the policy's
  current generation — because the render and the status write read the cache
  at different times, and status must not claim an unrendered generation. On a
  shared resource written by N consumers (`Policy.Status.Programmed`), verify
  that a lagging consumer cannot regress `observedGeneration` backwards after
  an up-to-date consumer has already recorded a newer generation.
- Cross-controller validation parity and message bounds: when two controllers
  inspect the same spec field (such as `Policy.Spec.Document` validated by
  `PolicyReconciler` and rendered by `ProxyReconciler`), share one validator
  so one resource never reports `Accepted=True` for input the other rejects.
  Every error-derived condition message — on both `Proxy` and `Policy` — must
  be length-bounded (`truncateToRuneBoundary`, `maxConditionMessageLen`).
- Stale success vs. stage-scoped retention: an invalid spec resets all four
  conditions to False (`ValidationError`), while later failure paths write
  the conditions of the stages that ran and refresh workload readiness. On a
  render error `Programmed` retains the last published generation, while
  `Ready` is recomputed against the current generation by
  `refreshBlockedReadyStatus`. An unchanged startup configuration can remain
  `Ready=True/DeploymentReady` even though `Accepted` and `ResolvedRefs` are
  False; a changed startup configuration can report `Ready=False/RollingOut`
  while the old workload still serves. Read conditions together with their
  generations (`docs/status-reference.md`), and recompute every condition of
  every stage a path runs.
- Concurrent patches: merge patches replace the conditions array. Two writers
  on one object need optimistic lock plus retry, or strictly disjoint fields
  and a patch shape that cannot clobber — state which, and test it.

## Axis 6 — Ownership and deletion

**Trigger question:** *What happens to each object when its parent is deleted, replaced, or goes missing — and what refuses to be adopted?*

- Adoption safeguards: `ensureControlledBy` refuses to adopt or overwrite an
  existing child not controlled by this proxy — a conflict error, never a
  write. Any new owned kind needs the same guard inside its `CreateOrUpdate`
  mutate, including against a pre-existing foreign object occupying the name.
  Any pre-flight check that reads an existing child-named object before
  `CreateOrUpdate` (such as `retainedFamilyConflict`) must check
  `metav1.IsControlledBy` first, so a foreign object fails as an ownership
  conflict rather than a misleading spec-conflict status.
- UID identity: ownerReferences bind to UIDs (`SetControllerReference`), and
  the ProgrammedBy bookkeeping compares UIDs because a generation comparison
  cannot see delete + recreate at the same generation.
- Garbage collection: owned children (owner ref + managed-by label) are
  collected by the cluster when the proxy goes. envtest runs no
  kube-controller-manager, so only e2e proves cleanup. Superseded ConfigMap
  revisions from a mount-layout change are pruned by the controller itself,
  only once the rollout onto the kept names has converged and only among
  managed-by-labelled objects matching the revision name bases
  (`pruneOrphanConfigMaps` — an eager delete could remove a like-named
  user-owned ConfigMap).
- Finalizers: none today. If a change needs one (cross-namespace cleanup,
  external resources), the removal path must survive retries and crashes
  mid-cleanup, and an e2e scenario must cover delete-with-finalizer.
- Cross-namespace: owner references cannot cross namespaces; policy references
  can (namespace defaults to the proxy's), so ProgrammedBy entries can point
  across namespaces — cleanup finds them via the index, and malformed
  user-written entries are skipped safely (`parseProxyKey`; status is
  user-writable and untrusted).
- Deletion of referenced-but-unowned objects must reach their consumers:
  Policy events use the Policy-reference index; TLS and file-source events
  use their reference indexes. A Secret used only by SecretEnv has no event
  mapping. Name the watch or polling path for each dependency, including any
  stale state that persists after a successful reconcile stops polling.

## Axis 7 — API and security boundaries

**Trigger question:** *What does the apiserver enforce, what does the controller enforce, and what must never leak?*

- Validation split: schema constraints and CEL rules are enforced at
  admission; the controller validates only runtime dependencies and business
  logic (rendering, reference resolution). Do not duplicate apiserver
  validation in `Reconcile` — and do not push cluster-state-dependent rules
  into the schema where they cannot be evaluated.
- Defaulting and persistence: a field the schema does not describe is pruned
  silently, so only a read-back proves a submitted field persists — that is
  an integration-suite concern (see `test/README.md`). Comments on exported
  fields become `kubectl explain` text; describe what the field is.
- Compatibility: the shipped versions are v1alpha1. New fields are optional
  or gated; removing or renaming a field is a migration
  (`deprecation-and-migration`), not an edit. The praxis layer is also a Go
  module for downstream controllers — its exported surface is a contract,
  compiled against `examples/praxis-core-consumer` by `make verify` (see
  `docs/PRAXIS_CORE_IMPORT.md`); changing an exported symbol is an API
  change.
- Immutable fields: some are enforced at the API (the AI layer's `tenantRef`,
  `publishedName`); others are runtime facts the controller can only reject
  in status. Kubernetes makes Service IP families conditionally mutable — a
  secondary family can be added or removed, the primary cannot change — while
  `retainedFamilyConflict` is stricter than the apiserver: it rejects any
  change to the allocated family set *before* publishing, with a message
  naming the way out. A controller restriction is not a Kubernetes
  restriction; state which rule applies.
- Least privilege: Secret RBAC is get/list/watch only, with no mutation;
  metadata watches do not reduce that grant's authority. After `make manifests`,
  audit every verb in `config/rbac/role.yaml` against actual client calls in
  that layer — remove scaffold `create`/`update`/`delete` or `finalizers`
  verbs that have no callers. The manager Deployment runs non-root, read-only
  root filesystem, all capabilities dropped (`config/manager/manager.yaml`) —
  changes must not quietly need more.
- Sensitive data: Secret values never appear in status, logs, conditions, or
  rendered config — only key presence is checked. Anything quoting spec
  content into a condition message must be length-bounded
  (`truncateToRuneBoundary`).

## Axis 8 — Verification

**Trigger question:** *What proves this behaviour — and which of this repo's suites can actually prove it?*

Suite selection per `test/README.md`:

- **Unit (fake client):** pure logic — renderers, status computation, mapping
  funcs. Cannot prove apiserver defaulting, CEL validation, patch-conflict
  semantics, watch delivery, or garbage collection.
- **Integration (envtest — real apiserver + etcd, this repo's controllers
  running, no kube-controller-manager):** schema and CEL validation,
  defaulting read-back, controller reconciliation logic, all controllers
  together in one environment (`AddToManager` for both layers, then
  `mgr.Start`). Service ClusterIP and NodePort allocation are provable here
  — both happen in the API server's service storage, which envtest runs.
  Cannot prove garbage collection (no kube-controller-manager), Deployment
  status progression (status must be hand-set), RBAC enforcement
  (cluster-admin), kubelet probes, or actual traffic delivery.
- **E2E (kind, manager as it ships):** RBAC, cleanup and GC, finalizers, real
  rollouts, traffic actually served, config changes reaching the runtime (hot
  reload). When writing or reviewing a scenario, follow the
  [E2E authoring standard](../../../test/README.md#writing-an-e2e-scenario).

Rules:

- Assert condition **reason** as well as status — False for the wrong reason
  is a defect the status alone will not catch.
- A field the controller never reads belongs in the CRD tests, not the
  controller tests.
- Run `make test-unit` and `make test-integration` for any code or manifest
  change here — documentation and issue work needs no Go suite;
  `make test-e2e` needs a cluster (`make kind-up` first).
- Explicitly name what the chosen suite cannot prove. If an unprovable
  behaviour matters, an e2e scenario must cover it — or the gap is recorded
  in the issue or PR.

---

## Output discipline

Whatever the activity — review, issue, investigation, design note:

1. **Cite the code** (function or file) for every claim. "The controller
   retries" is an intention; "`recordProxyOnPolicy` returns an error on UID
   mismatch, so the workqueue retries" is a finding.
2. **State the expected scale** explicitly, and label each limit as measured
   (with the evidence) or inferred.
3. **Name the signal.** For every risk identified, name what would catch it at
   runtime — a failing test, a condition with a reason, a log line, a metric.
   Conditions are the user-facing signal (resource state); metrics are the
   operator's (reconcile error rate, workqueue depth, requeue volume). A
   control-plane failure mode with neither is a finding, not a footnote.
