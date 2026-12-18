# M2 — Proxy-owned service account token projections

Status (2026-12-17): Tasks 2A-1 through 2A-4, 2B-1, 2B-3, 2C-1a,
2C-1b, 2C-2, revised 2D-1 and 2D-3 are complete. Eleven of 12 active tasks
are complete; 2D-4 remains pending. Task 2D-2 is retired by the scope decision
below, not completed. Checkpoints A, B and C are complete. Next: 2D-4.
Task checkboxes are the canonical M2 task list, following the M1 convention.
No additional GitHub issues have been created for these tasks.

M1 update (2026-12-11): ConfigMap cache/importer safety and general source-event
routing are implemented and verified in the combined 1F change. Tasks 1G and 1H
complete the operator guide and runtime acceptance checks. M1's file-backed
Policy test does not prove token authentication, rotation or withdrawal.

Reference visibility decision (2026-12-14): Task 2C-2 also adds a compact
per-token reference state and debug logs identifying declared consumers. This
is implemented and verified; it does not expand the withdrawal mechanism in 2C-1a.

Tracking: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93).
Source: [design](../design/core-file-dependencies.md#proxy-owned-service-account-token-projections).
Milestones: [overview](core-file-references-plan.md).

## User capabilities by implementation stage

Each row describes the outcome once that stage's implementation and required
checks are complete. Later capabilities are cumulative. The table is a usability
guide; task checkboxes below remain the completion record.

| Stage | What a Core API user can do | Current status and limits |
| --- | --- | --- |
| 2A-1 / 2A-2 — API and planner | Submit validated ServiceAccount/token declarations with deterministic projection plans. | Implemented; these two stages alone do not mount tokens. |
| 2A-3 — Identity and token mounts | Select a ServiceAccount, declare additional token projections and configure a compatible consumer with the mounted absolute token path. | Implemented; inline aliases are added by 2B-1. Runtime token consumption and rotation are not proven. |
| 2A-4 / checkpoint A — Account resolution | Get dependency status when the selected account is missing/unreadable and automatic reconciliation when that account is created, changed, deleted or recreated. | Implemented; checkpoint A passed. Account metadata edits do not cause a rollout. |
| 2B-1 — Inline token aliases | Declare `files[].serviceAccountTokenRef` on an inline filter and use `praxis://files/<alias>` instead of hardcoding its token path. | Implemented. |
| 2B-3 / checkpoint B — Complete alias flow | Use the Core API to declare the Proxy's token inventory, reference it from inline filters or Policies through local file aliases, and see affected-use diagnostics and recovery. | Implemented. Policies cannot create projections or override their parameters. Cross-namespace Secret/ConfigMap files remain blocked. The withdrawal mechanism and controller failure matrix are implemented in 2C-1a/2C-1b; real workload withdrawal and recovery are verified in 2D-3. |
| 2C / checkpoint C — Withdrawal guarantees and visibility | See whether each declared token is referenced, remove a declaration even alongside an unrelated invalid edit, and distinguish projection application from publication and rollout readiness. | Complete: withdrawal, reference states/counts, projection/rollout reporting and envtest lifecycle checks are verified. Old Pods can retain access during a stalled rollout; mount removal does not revoke credentials. |
| 2D-1 — Generated token configuration | Have the selected ServiceAccount, requested token projection fields and read-only mount settings reflected in generated resources, with matching inline/Policy alias paths. | Complete. Resource/configuration assertions are covered primarily by unit/envtest tests, with a small kind check of workload specifications and ConfigMaps. |
| 2D-3 — Workload withdrawal and recovery | Observe mount withdrawal, stalled rollout reporting, recovery and automatic-mount behaviour on a real cluster. | Complete. Generated specifications and live rollout/status transitions are verified. The controller does not force old Pods to terminate or promise immediate credential invalidation. |
| 2D-4 / checkpoint D — M2 complete | Follow verified examples and the operator runbook, including intervention when old Pods retain token access. | Pending. Requires all active M2 checks, including generated configuration and real rollout evidence. |

**Scope decision (2026-12-17):** Controller acceptance ends at identity selection,
correct projection/read-only mount specifications and rendered aliases,
workload reconciliation and truthful status. Token issuance, token validity
and kubelet file materialisation are outside controller acceptance. Real
rollouts are exercised separately in 2D-3. Guardrails bearer-token delivery, consumer
authentication and runtime rotation tests are excluded; 2D-2 is retired without
a completion claim. Runtime reread documentation is not required. The earlier
NeMo receiver work does not satisfy revised 2D-1 and should be removed rather
than retained as unused test infrastructure.

## Outcome and boundaries

The Proxy administrator selects an existing same-namespace ServiceAccount and
declares every projected token. Inline filters and Policies consume named
projections through local file aliases. Removing a declaration changes the
Deployment even if its consumers remain configured. Normal rolling behaviour
applies; the controller reports impact and stalls rather than terminating Pods.

M1 mounting, Policy publication, revision isolation and acceptance checks are
complete. M2 does not require M3 Secret/ConfigMap copying or M4 general revision
garbage collection.
Never introduce an import from the Core layer into the AI Gateway layer.

No ServiceAccount/RBAC creation, token minting by the controller, token Secrets,
automatic rollback, per-filter filesystem isolation or receiver-specific logic.
No changes to Go dependencies or CI are planned. Implementation uses applicable
agent-skills, the canonical `.agents/skills/gateway-controller-craft/SKILL.md`
and the Go agent required by repository instructions; planning does not change
Go code.
Do not run git commands, commit, push or publish tracker changes without the
user's authorisation. All generated output accompanies its API/RBAC change.

## Agreed contract

- Users manage ServiceAccounts and receiver authorisation. The account must be
  in the Proxy namespace; all projections use that one workload identity.
- `spec.serviceAccountTokens` is an inventory of up to 64 additional Core-managed
  projections, including entries with no consumers. Kubernetes' default token
  mount is outside this inventory. Policies cannot expand or override it.
- References in Policies resolve on each consuming Proxy, regardless of the
  Policy namespace. Secret/ConfigMap references retain their existing rules.
- A declaration removal overrides last-known-good workload preservation.
  Keep dependent filters and their expected file paths; runtime failures are
  acceptable. Another invalid edit must not prevent removing the projection.
- Use normal Deployment rolling behaviour. Existing Pods can retain tokens
  while replacement stalls. Report the stall; administrators decide whether to
  terminate Pods. Mount removal is not immediate credential invalidation.
- **Automatic mounting decision:** leave Pod `automountServiceAccountToken`
  unset for every inventory size and with or without explicit account selection.
  Let Kubernetes apply its normal behaviour and the selected ServiceAccount's
  automount setting. Do not force either true or false. Selecting identity alone
  must not suppress the default mount. Removing the last named declaration
  withdraws only that additional projection, not the Kubernetes default mount.

## Implementation contract

These decisions complete the design for M2. Implement tasks against this
contract; change the design first if implementation evidence requires a change.

### API and validation

- Add optional `ProxySpec.ServiceAccountName` (string). When provided it is a
  non-empty Kubernetes ServiceAccount name, a DNS subdomain of at most 253
  characters. Require explicit selection when the token inventory is non-empty.
  Otherwise omission preserves current workload identity behaviour.
- Add `ServiceAccountTokens` as a map-list keyed by DNS-label `name` (1–63
  characters). Each entry has optional non-empty `audience` and optional int64
  `expirationSeconds`, default 3600, minimum 600, maximum 4294967296 (2^32),
  matching the pinned Kubernetes projection validation. Admission defaults
  describe a requested lifetime; cluster configuration controls issued lifetime.
- Extend `FileReference` with `serviceAccountTokenRef: {name: ...}` using the
  projection-name constraints. Exactly one of the three source fields is set.
  Token references have no namespace, key, audience or lifetime override.
  A missing projection is a runtime dependency failure, not an admission rule:
  admission must allow removing a still-referenced declaration.
  - **Exactly-one CEL rule:** the existing two-way XOR idiom
    (`has(self.secretRef) != has(self.configMapRef)`) does **not** extend to
    three fields — a chained `!=` evaluates XOR-parity and admits all three
    being set. Replace the rule and its doc comment on `FileReference` with a
    count-based rule:
    `(has(self.secretRef) ? 1 : 0) + (has(self.configMapRef) ? 1 : 0) + (has(self.serviceAccountTokenRef) ? 1 : 0) == 1`,
    message `exactly one of secretRef, configMapRef or serviceAccountTokenRef must be set`.
    This is a new idiom in this API; no existing type uses it. Rewrite the
    comment, do not append. The originally planned list/filter count exceeds
    the Kubernetes 1.37 CRD rule-cost budget for Policy files; the equivalent
    scalar count avoids imposing a new list limit.

### Layout and revision identity

- Use one read-only directory mount per declared projection, shared across
  chains: `/var/run/praxis/service-account-tokens/<projection-name>/token`.
  Unlike Secret/ConfigMap mounts, this is Proxy-scoped. Explicitly extend the
  renderer's allowed path roots; validate components rather than cleaning an
  unsafe path. Existing source paths and `praxis://files` chain-root semantics
  remain unchanged; token files are addressed through named aliases. Token-only
  files lists do not satisfy the bare-root requirement for a Secret/ConfigMap
  source; reject that root URI rather than render an unmounted directory.
- Token paths depend only on the declaration name, so dangling references
  still render the expected absent path after removal. No undeclared token
  volume is generated. Use `sat-` plus the first 32 hex characters of SHA-256
  of the declaration name for a stable, valid volume name (names can be up to 63
  chars, so `sat-<name>` could exceed the 63-char volume-name limit; hashing
  avoids that). Declaration names are already unique (map-list keyed by `name`)
  and a 128-bit hash makes collisions cryptographically unreachable, so
  collision detection is defensive only — a cheap guard, not a branch to invest
  test effort in.
- Keep token plans separate from `sourceProjection`: token declarations are
  Proxy-owned, not per-chain Secret/ConfigMap sources. Sort by declaration name
  and materialise lifetime defaults before revision computation and rendering.
  Mount mode is 0644, matching the mode of existing Secret/ConfigMap credential
  mounts: the Proxy runtime UID is not fixed by the controller, so a tighter
  0400 could make the token unreadable by the process. Tokens are not isolated
  between filters anyway (one shared process), so 0644 does not weaken an
  existing boundary. Directory mounts use no `subPath`.
- Incorporate the canonical inventory and selected identity into desired and
  startup revision inputs. Token changes also extend the mount-layout key used
  for the native/Policy ConfigMap pair, preventing a simultaneous config edit
  from exposing new token paths to old Pods. Revision calculations need not
  preserve pre-release hashes or ConfigMap names; existing development
  deployments may roll out. Reference-list reordering and Kubernetes token
  rotation cause no rollout.

### Reporting and recovery

- Collect affected uses as typed internal records: chain, filter entry, local
  file alias, projection name and optional Policy namespace/name. Collect
  declarations even if the alias is unused in configuration. Repeated Policy
  entries produce diagnostics for each entry, while documents remain cached.
- Initially report affected uses through existing Proxy `ResolvedRefs`
  condition messages; no new public per-filter status schema. Sort/deduplicate
  deterministically and retain the existing message length bound, with an
  explicit total/omitted count when needed. Never claim complete discovery
  when a Policy could not be read. Do not set a reusable Policy globally
  unresolved merely because one consuming Proxy lacks a projection.
- Task 2C-2 adds optional `status.serviceAccountTokens`, a map-list keyed by
  `name`, with one entry per current `spec.serviceAccountTokens` declaration.
  Each entry contains `name`, `referenceStatus`, optional `referenceCount` and
  `observedGeneration` for the Proxy generation evaluated. Define `referenceStatus` as
  `Referenced`, `Unreferenced` or `Unknown`; this is not a consumer list.
  A typed `files[].serviceAccountTokenRef` on an inline filter or a referenced
  Policy establishes a reference, even if its alias is unused in configuration.
  This does not discover hardcoded file paths or establish runtime token use.
  `Referenced` needs one known reference. `Unreferenced` requires complete
  inspection of the Proxy's inline and Policy file declarations. If a Policy
  cannot be inspected and no reference is known for a token, report `Unknown`.
  Publish an exact `referenceCount` only after complete inspection: zero for
  Unreferenced and a positive count for Referenced. Omit it for Unknown and
  for Referenced based on partial discovery; a known reference proves presence
  but not the total. Count each typed token-file alias declaration per consuming
  filter entry, including repeated uses of a Policy. Multiple URI occurrences
  do not increase the count. Accumulate counts during the same reference scan,
  independently of bounded log samples, without extra API reads or retaining
  a consumer list. Preserve the difference between an omitted count and zero.
  Evaluate declarations independently of document/config rendering, after the
  withdrawal mechanism and before validation/render/publication early exits;
  an unrelated render failure must not leave a stale Unreferenced claim for
  the current generation. Reuse Policy snapshots within the reconcile rather
  than fetching once per filter. Sort entries by name, remove entries when
  their declarations are removed, and omit the field for an empty inventory.
  References to undeclared names remain in existing `ResolvedRefs` diagnostics.
- Log known references at debug level (`V(1)`), with Proxy namespace/name,
  projection name, chain, filter, alias and optional Policy namespace/name.
  Use structured fields, bound records per reconcile with an omitted count,
  and identify incomplete discovery. Do not retain or expose a public consumer
  list, log token contents, or add a normal-level record on every reconcile.
- Add condition `TokenProjectionsApplied` on the Proxy. True means the
  owned Deployment Pod template matches the requested identity and additional
  Core-managed inventory. It does not attest to Kubernetes' automatic mount or
  mean every running Pod has lost an old
  token. Use True/Applied when matching, False/DeploymentNotFound for no owned
  Deployment, False/NotApplied for a known mismatch and False/ApplyFailed for a
  failed write. On inability to read the template report Unknown/ReadFailed.
  Omit this condition on Proxies with no explicit identity or managed tokens;
  retain it during withdrawal and remove it after successful publication with
  neither explicit identity nor managed tokens. No new public per-filter status
  fields are added.
  Define condition/reason constants in the Core API; use status MergeFrom
  patches with current observedGeneration and normal condition timestamps.
- ServiceAccounts use metadata-only watches, an index of explicit Proxy account
  selections and uncached APIReader GETs. Reuse the M1 metadata-watch pattern;
  add only get/list/watch RBAC for serviceaccounts, with no object mutation or
  token-request permission. Account create/update/delete/recreate events enqueue
  only same-namespace consumers. Retain the existing unresolved-reference retry
  interval as fallback; no new polling setting or full-object cache is needed.
  Missing accounts block new normal publication but never block withdrawal.
  Distinguish NotFound from API errors; neither deletes the account.
- Missing token declarations are non-blocking dependency diagnostics: retain
  filters, publish otherwise valid configuration with absent paths and mount
  only the inventory. `ResolvedRefs=False` can coexist with successful
  publication. Existing missing Secret/ConfigMap behaviour remains blocking.

## Integration approach and risks

Current `reconcile` returns before Deployment publication on validation,
rendering and reference errors. Add a narrow withdrawal operation immediately
after reading the Proxy and before these exits. It reads the existing Deployment
uncached, verifies its controller-owner UID, and removes only dedicated
controller-managed token volumes no longer in the desired inventory, plus
their mounts. It does not create a Deployment, add tokens, switch identity,
rewrite configuration, change replicas or alter rollout strategy. Do not modify
automountServiceAccountToken or remove Kubernetes' default token mounts on this
fallback path. Normal publication subsequently
converges all fields on the same reconcile when it can.

Dedicated volumes must be recognised by both their reserved deterministic
name and their token-only projected source shape. Refuse unowned Deployments.
Patch from a fresh object with optimistic concurrency so a concurrent owner edit
cannot restore a removed projection through a stale patch. Retrying is
idempotent, including after a controller restart. No persisted in-memory token
inventory is required; the owned Pod template records currently mounted volumes.

On fallback-only withdrawal, keep publishedRevision unchanged and report normal
publication failure independently from token projection application. Do not
overwrite a known error with Programmed=True because one patch succeeded.
Refresh serving replica/rollout observations on error paths too. Normal full
publication includes token inputs in revision reporting; no partial operation
claims to publish an otherwise invalid configuration.

Preserve existing ConfigMaps and unrelated mounts on withdrawal. General GC and
automatic rollback remain out of scope. Do not broaden the existing file-source
early-return rules as an accidental consequence of allowing token failures.

## Commands and evidence

Commands below are verified against the current Makefile. Record execution
evidence under the owning task. Use red/green tests for each behaviour change.

- Focused controller/unit work: `go test -race ./pkg/controller/praxis`.
- Generated API/RBAC: `make generate manifests`.
- Admission/controller integration: `make test-integration` (envtest; no kubelet).
- Full unit checkpoint: `make test-unit`.
- Build/lint checkpoint: `make build` and `make lint`.
- Dependency validation: `make tidy`, then `go mod tidy -diff`. Retain necessary
  tidy corrections and inspect `go.mod`/`go.sum`; do not restore a known untidy
  classification merely to keep the diff unchanged.
- Runtime checkpoint: `make kind-up`, then `make test-e2e` against that cluster.
  The supported runtime image override is `PRAXIS_IMAGE`; without it the suite
  uses the image pinned by the AI Gateway layer. `PRAXIS_E2E_IMAGE` was removed.
- `make verify` invokes git status internally and expects committed generated
  output. Run only with git permission and at the appropriate clean-checkout
  checkpoint; do not claim it passes over uncommitted generated changes.

## Task order and handoff

Implement in the order below. Each task includes its own tests; runtime tasks
add full-system evidence. API generation is part of the owning task, not a
later cleanup. Each handoff contains this contract plus only the task's source
files and immediate dependency tests. Re-read local source: the code graph
indexes the parent repository and line numbers may differ in this worktree.
Size tasks by coherent behaviour and review risk rather than a five-file cap.
Retain the repository's 750-line production-code limit per PR and keep generated
CRDs/deepcopy/RBAC with their source change. A consolidated handoff may contain
internal red/green stages; split independent behaviour if the actual diff is
too large. Do not expose partially supported API behaviour as a completed feature.
Every code/manifest handoff runs focused race tests, `make test-unit`,
`make test-integration`, `make lint`, `make tidy` and `go mod tidy -diff`, plus
generation/build/runtime checks required by its scope.

**Consolidation (2026-12-10):** the original 18 tasks now form 13 handoffs.
Completed 2A-1–2A-3 and the withdrawal mechanism/matrix remain separate. The
following old IDs identify acceptance checks inside their consolidated owner;
they are not additional tasks to implement later.

| Consolidated task | Original acceptance-check owners |
| --- | --- |
| 2B-1 — API and inline token references | 2B-1, 2B-2 |
| 2B-3 — Policy references and dependency diagnostics | 2B-3, 2B-4 |
| 2C-2 — Projection status and controller lifecycle | 2C-2, 2C-3 |
| 2D-1 — Real-Pod token projection | Replaces 2D-1a/2D-1b under the scope decision above |
| 2D-4 — Operator examples and revocation runbook | 2D-4, 2D-5 |

The capability table at the top defines the usability boundaries. Checkpoint B
is the first controlled-integration point; broader use also requires checkpoint
C and revised 2D-1. The active lifecycle and documentation checks below remain
mandatory; retired runtime-consumer checks do not gate completion.

### 2A — Workload identity and inventory

#### Task 2A-1 — Admit explicit identity and token declarations

- [x] Add the specified Proxy fields, comments and admission constraints; test
  omitted/explicit identity, unique names, invalid names, default lifetime,
  lifetime boundaries (599/600 and 4294967296/4294967297), explicit versus
  omitted defaults and empty audience. Cover declaration removal, including the
  last declaration. The still-referenced removal assertion belongs to 2B-1,
  where token references are introduced.
- [x] Regenerate Proxy CRD/deepcopy output; retain the existing API shape when
  new fields are absent. No controller validation duplicates schema rules.

**Dependencies:** finalised contract above. **Scope:** medium.
**Files:** `api/praxis/v1alpha1/proxy_types.go`,
`test/integration/proxy_serviceaccount_crd_test.go` (new), generated outputs.
**Verify:** `make generate manifests`; `make test-integration`.

**Review evidence (2026-12-08):** Reviewed local changes against base
`f52053376e9ec7cef9791f909e3c961c97c25cd6`; no blocking code findings.
`make generate manifests`, `make test-integration` (179/179 specs, race enabled)
and `make build` passed. Generation and tests required sandbox escalation for
Go-cache access and envtest. Temporarily bypassing the generated identity CEL
guard made the `inventory without identity` admission test fail as expected;
the generated schema was restored byte-for-byte. No controller functionality
is claimed by this task. Checkpoint A and later tasks remain open.

#### Task 2A-2 — Build the canonical token plan

- [x] Implement pure planning of sorted declarations, stable safe paths,
  deterministic volume names, explicit lifetime defaults and token-only volumes.
- [x] Prove reordered declarations yield identical output, unused declarations
  remain present, invalid/colliding plans fail, no `subPath` is emitted and no
  source object or credential bytes are required.

**Dependencies:** 2A-1. **Scope:** small.
**Files:** `pkg/controller/praxis/serviceaccount_tokens.go` and
`serviceaccount_tokens_test.go` (new).
**Verify:** `go test -race ./pkg/controller/praxis`.

**Evidence (2026-12-08):** Tests were written first; the focused race test
initially failed to compile because the planner did not exist. After
implementation, `go test -race ./pkg/controller/praxis` passed (6.710s) and
`make lint` passed with zero issues. `make tidy` passed; it moved the existing
`k8s.io/utils` requirement from direct to indirect without changing its version
or `go.sum`. That unrelated `go.mod` change was reverted to preserve the
pre-task file, so a future tidy will make that same classification change.
The planner does not access Kubernetes or wire into workloads. Hash collision
checking is defensive; duplicate names exercise the collision guard without
injecting a hash function. Checkpoint A and later tasks remain open.

**Review evidence (2026-12-08):** Reviewed local changes against base
`c84cf225d76961824e25a82bbc5e008e0a6df95c`; no blocking code findings.
`go test -race -count=1 ./pkg/controller/praxis` passed (6.173s), `make lint`
reported zero issues, and gopls reported no diagnostics on the two new files.
Reversing the planner's sort comparator made the canonical-order test fail;
the source was restored byte-for-byte before the uncached passing test run.
`make tidy` reproduced only the pre-existing `k8s.io/utils` classification
change described above; it was restored after inspection. This is not a
tidy-clean checkout: the classification needs correction before the
`verify-tidy` gate can pass. Task 2A-2's checkboxes are supported; Checkpoint A
and later tasks remain open.

**Tidy correction (2026-12-08):** Retained the `make tidy` correction in
`go.mod`: `k8s.io/utils` is indirect, used through `client-go`, with no version
or `go.sum` changes. `go mod tidy -diff` now exits successfully with no diff.
This supersedes the earlier decision to restore the classification; the
corrected `go.mod` must accompany the change for CI's tidy check to pass.

#### Task 2A-3 — Publish identity and token mounts

- [x] Thread the token plan through `buildPodTemplate`/`buildVolumes` and
  Deployment reconciliation. Emit selected identity but leave Pod
  automountServiceAccountToken nil for empty and populated inventories. Test
  omitted/explicit identity, including identity-only use. Keep normal rolling
  strategy and respect the selected ServiceAccount's automatic-mount setting.
- [x] Extend canonical startup/desired/layout revision inputs: inventory and
  identity changes roll onto a matching ConfigMap pair; reorder is a no-op.
  No-feature Proxies retain normal Pod identity and automount behaviour.

**Dependencies:** 2A-2. **Scope:** medium.
**Files:** `proxy_controller.go`, `proxy_config.go`, `filerefs.go`,
`serviceaccount_tokens_test.go`, `proxy_hot_reload_test.go` under
`pkg/controller/praxis`.
**Verify:** `go test -race ./pkg/controller/praxis`.

**Evidence (2026-12-08):** Behavioural tests failed before implementation for
identity, token volumes, revisions and ConfigMap-pair isolation. Tests check
identity and inventory edits, equivalent defaults and ordering, and
retain the old ConfigMap pair while a new layout rolls out. Configuration-only
edits still hot-reload with token projections present. An envtest API-server
probe confirmed the ServiceAccount alias is mirrored on stored templates; a
regression test covers unchanged reconciliation with that default.
`go test -race ./pkg/controller/praxis` passed (7.109s); `make test-integration`
passed (179/179 specs); `make lint` passed with zero issues; `make tidy` and
`go mod tidy -diff` passed with no changes to the pre-task `go.mod` or `go.sum`.
These checks do not prove kubelet mounting or rotation. Checkpoint A and later
tasks remain open.

**Revision simplification (2026-12-08):** Removed pre-release hash and name
compatibility and made token-plan arguments explicit. Layout tests now check
stable empty inputs and exclude validation-only keys. `go test -race
./pkg/controller/praxis` and `make test-integration` (179/179 specs) passed;
`make lint` reported zero issues. Existing development deployments can roll
onto newly named ConfigMaps.

**Review fixes (2026-12-09):** Runtime E2E reads the ConfigMap named by the
Deployment. Post-edit tests verify the selected identity and alias, automount,
and the complete canonical token-volume and mount inventory. Isolated Go
overlays retaining the previous account failed both identity-change and
identity-removal assertions; overlays retaining token parameters failed the
audience and lifetime assertions. Unsuffixed controller-owned ConfigMaps remain
protected until rollout and eligible for cleanup afterwards.

`go test -race -count=1 ./pkg/controller/praxis` passed (6.310s);
`make test-integration` passed (179/179 specs); `make lint` reported zero issues;
`make tidy` and `go mod tidy -diff` passed without changing `go.mod` or
`go.sum`. The focused `make test-e2e` hot-reload scenario passed (1/1 selected)
on isolated kind clusters using the Makefile's pinned Praxis image: Kubernetes
v1.31.0 (95.077s), then the repository-pinned kind v0.33.0 with Kubernetes
v1.37.0 (78.844s). Thirteen unrelated E2E specs were not selected; both clusters
were removed after their runs. This scenario verifies runtime configuration
reload and listener rollout; it does not verify token projection or rotation.
Checkpoint A and later tasks remain open.

**Review and rebase closeout (2026-12-09):** Both independent follow-up reviews
approved the 2A-3 fixes. The formerly surviving identity and token-source
mutations now fail the stored-value assertions. After rebasing onto main at
`e3cc51f`, commit `af8dd75` retains the task's additions/removals and main's E2E
`praxisImage()` helper changes. Controller race tests, 187/187 integration
specs, `make lint`, `make tidy`, tidy diff validation, manager build and E2E
compilation passed. Runtime E2E was not rerun during the rebase. No ServiceAccount
lookup/watch, token aliases, failure-path withdrawal or token-rotation claims
are included in this completion status.

#### Task 2A-4 — Resolve existing ServiceAccounts

- [x] Read explicit accounts through APIReader with get/list/watch RBAC. Add a
  ServiceAccount metadata watch and Proxy selection index through layer setup.
  Events enqueue same-namespace consumers; missing/unreadable accounts block
  normal publication with useful status and unresolved retry as fallback.
- [x] Cover NotFound, Forbidden/transient error, later creation, deletion and
  recreation, unreferenced accounts and equal names in different namespaces.
  Assert no SA/RBAC mutation, token request or full-object informer is used.

**Dependencies:** 2A-3 and the merged #146 metadata-watch pattern. **Scope:** medium.
The ConfigMap conversion and general file-source routing in M1 1F are not code
dependencies of this task. Reuse the existing watch/index/direct-read pattern;
keep M1's remaining acceptance checks open until separately verified. Account
resolution does not complete general file-source routing or token rotation.
**Files:** `proxy_controller.go`, `policy_controller.go`, `manager_options.go`,
`serviceaccount_watch_test.go`, `proxy_hot_reload_test.go` and
`manager_options_test.go` under `pkg/controller/praxis`; the ServiceAccount
integration tests, Core import guide and generated Core RBAC.
**Verify:** `go test -race ./pkg/controller/praxis`; `make manifests`;
`make test-integration`, plus the common handoff checks above.

**Evidence (2026-12-10):** Tests were written before the implementation; the
initial watch/index tests failed to compile before those symbols existed.
Real-manager envtest verifies metadata-watch delivery, selection changes,
namespace isolation, no typed ServiceAccount informer with default client
options, and unchanged revisions, ConfigMap names and Deployment after account
metadata edits. Unit tests cover missing, forbidden and transient reads,
bounded status, retry and preservation of published state. The instrumented
manager issued no account, RBAC or token-request writes in the tested flows.

`make manifests`, `go test -race -count=1 ./pkg/controller/praxis` (5.471s),
`make test-unit`, `make test-integration` (195/195 Ginkgo specs and the separate
real-manager test), `make build`, `make lint` (zero issues), `make tidy` and
`go mod tidy -diff` passed. `go.mod` and `go.sum` were unchanged; generated Core
RBAC adds only ServiceAccount get/list/watch. Envtest does not prove RBAC
enforcement, token issuance, runtime consumption or rotation. Checkpoint A,
the remaining M1 watches, token references and failure-path withdrawal remain open.

### Checkpoint A — Inventory works without consumers

- [x] `make test-unit` and `make build` pass. Envtest observes selected identity,
  declared mounts and recovery. Existing no-feature Proxies retain behaviour.
- [x] Review paths/revisions and Kubernetes-default mounting before adding consumers.

**Evidence (2026-12-10):** `make test-unit` and `make build` passed. The
isolated envtest manager read back `worker`, nil automount, the stored token
projection (path `token`, empty default audience, 3600-second lifetime, mode
0644) and the read-only directory mount without subPath. Existing planner,
revision, default-mount and unchanged-reconcile tests pass. Envtest does not
prove RBAC enforcement, token issuance, runtime consumption or rotation.

### 2B — Inline-filter and Policy references

#### Task 2B-1 — Token-reference API and inline resolution

Consolidates original 2B-1 and 2B-2. Implement admission and inline resolution
in order, retaining both sets of tests in this handoff.

**Admission:**

- [x] Add `FileReference.ServiceAccountTokenRef` and three-way exactly-one
  validation. Reuse the declaration name constraints; no override fields.
- [x] Test Proxy and Policy admission for all valid source choices, all
  conflicting pairs, all three set, none set, invalid names and unknown fields
  being rejected or pruned according to the verified generated schema. Cover
  removal of a still-referenced declaration (deferred from 2A-1), including the
  final declaration; admission must permit the dangling reference.

**Inline resolution:**

- [x] Extend local file resolution to produce the declaration's stable token
  path. A named token reference is excluded from per-chain Secret/ConfigMap
  projection planning and source-object resolution.
- [x] Missing declarations produce typed dependency diagnostics and the same
  expected path, not fatal URI errors or implicit volumes. Unknown local aliases
  and malformed URIs retain their existing fatal behaviour. Test bare-root URIs
  with token-only files (rejected) and mixed files (Secret/ConfigMap root only).
- [x] Carry the inline dependency-status and unresolved-metric behaviour from
  2B-3 into this handoff where needed for truthful inline results. Share that
  diagnostic model; do not add a temporary resolver or alternative API. Both
  2B handoffs must pass checkpoint B before the reference feature is complete.

**Dependencies:** checkpoint A. **Scope:** medium.
**Files:** `api/praxis/v1alpha1/common_types.go`, generated Proxy/Policy CRDs
and deepcopy, `test/integration/proxy_serviceaccount_crd_test.go`,
`proxy_config.go`, `filerefs.go`, `serviceaccount_tokens.go`,
`serviceaccount_tokens_test.go`, `proxy_config_test.go` and `proxy_controller.go`
where inline status needs wiring. Controller files are under
`pkg/controller/praxis`. Keep the combined reference feature on a testable branch
until 2B-3 also supplies Policy handling; do not publish a half-supported API.
**Verify:** `make generate manifests`; `go test -race ./pkg/controller/praxis`;
`make test-integration`, plus the common handoff checks above.

**Evidence (2026-12-10):** `make generate manifests`, `go test -race -count=1
./pkg/controller/praxis`, `make test-unit`, `make test-integration` (199/199
specs and isolated manager), `make build`, `make lint`, `make tidy`, `go mod
tidy -diff` and `make verify-praxis-core-consumer` passed. Tidy made no module
changes. Envtest rejected the initial list/filter CEL rule at CRD installation
(cost exceeded by 1.6x); the scalar count passed Proxy and Policy admission for
each source, all conflict combinations and invalid names. Strict unknown-field
rejection and non-strict pruning were checked for each token override. Tests
cover dangling declaration removal, local aliases, token-only and mixed roots,
independent inventory, missing-token publication and recovery, bounded diagnostics,
metrics and blocking-source preservation. Envtest also verifies missing-token
publication and recovery. A Go overlay changing token planning
to fail made `TestInlineTokenAliases` fail as expected. At that handoff Policy
token resolution and checkpoint B remained open; no runtime token claim follows
from envtest.

#### Task 2B-3 — Policy token references and dependency diagnostics

Consolidates original 2B-3 and 2B-4. Complete Policy resolution and the shared
per-Proxy failure/recovery semantics in one handoff.

**Policy resolution:**

- [x] Apply the shared resolver to Policy documents and allow cross-namespace
  Policies whose files are token-only. Mixed cross-namespace Secret/ConfigMap
  dependencies remain blocked until M3; no partial publication bypasses them.
- [x] Preserve Policy snapshot/document caching and YAML semantic-preservation
  rules. Test one Policy used by two Proxies with different inventories, repeated
  entries/chains, unused aliases and token-only versus mixed cross-namespace use.

**Dependency diagnostics:**

- [x] Collect affected entry identifiers, Policy identity and local aliases,
  including repeated uses and references unused in native config. Sort and
  format bounded messages with explicit omitted counts; clear stale diagnostics
  on recovery and avoid global Policy failure for Proxy-specific omissions.
- [x] Distinguish non-blocking missing declarations from blocking SA/source/
  render failures. Otherwise valid config publishes with absent token paths,
  no implicit projection and `ResolvedRefs=False`; Secret/ConfigMap gates remain.
  Existing unresolved-reference metrics must still report these failures even
  when publication succeeds; verify this alongside condition transitions.

**Dependencies:** 2B-1. **Scope:** medium.
**Files:** `proxy_config.go`, `policy_document.go` if required,
`policy_document_test.go`, `proxy_policy_layout_test.go`, `serviceaccount_tokens.go`,
`serviceaccount_tokens_test.go`, `proxy_controller.go` under
`pkg/controller/praxis`, and `test/integration/proxy_serviceaccounts_test.go`.
**Verify:** `go test -race ./pkg/controller/praxis`; `make test-integration`,
plus the common handoff checks above.

### Checkpoint B — References have explicit authority

- [x] `make test-unit` and `make test-integration` pass. Both reference paths
  work; Policy edits cannot expand inventories or change token parameters.
- [x] Inspect rendered ConfigMaps and diagnostics for token contents. Confirm
  original Secret/ConfigMap admission, paths and preservation tests still pass.

**Evidence (2026-12-10):** The race, unit and integration suites, build, lint,
tidy and Core consumer checks passed. Envtest covered two Proxies sharing a
cross-namespace token-only Policy, independent status, publication, recovery and
unchanged token parameters after Policy edits. Source declarations remain gated.
Compiler overlays omitting cached-entry diagnostics or bypassing the source gate
failed the focused tests. Envtest does not demonstrate runtime token consumption.

### 2C — Updates and withdrawal

> **Split rationale:** this is the highest-risk slice and its risk is in logic,
> not file count. It remains split
> into the withdrawal mechanism (2C-1a) and the exhaustive early-exit scenario
> suite (2C-1b). Implement and get 2C-1a green before starting 2C-1b. Do not
> collapse them back into one task.

#### Task 2C-1a — Withdrawal mechanism: owned patch, concurrency, idempotency

- [x] Add the narrow owned-Deployment patch described above. Pin its exact
  insertion point: immediately after the Proxy is read and **before** every
  existing early return in `ProxyReconciler.reconcile` (validation, render,
  dependency and size gates). Read the existing Deployment uncached, verify the
  controller-owner UID, and remove only dedicated controller-managed token
  volumes no longer in the desired inventory, plus their mounts. Patch from a
  fresh object with optimistic concurrency so a concurrent owner edit cannot
  restore a removed projection through a stale patch. Retrying is idempotent,
  including after a controller restart. Refuse unowned Deployments. Do not
  create a Deployment, add tokens, switch identity, rewrite configuration,
  change replicas, alter rollout strategy, or touch `automountServiceAccountToken`
  or Kubernetes default token volumes.
- [x] Core unit tests for the mechanism only: happy-path volume+mount removal,
  owner-UID mismatch refused, optimistic-concurrency conflict retried, repeated
  reconcile is a no-op, no Deployment present is a no-op. Leave the full
  early-exit scenario matrix to 2C-1b.

**Dependencies:** checkpoint B. **Scope:** medium; highest-risk slice.
**Files:** `token_withdrawal.go`, `token_withdrawal_test.go` (new),
`proxy_controller.go` under `pkg/controller/praxis`.
**Verify:** `go test -race ./pkg/controller/praxis`.

**Evidence (2026-12-14):** `withdrawServiceAccountTokens` runs immediately
after the Proxy read, before validation. It reads the Deployment through
`APIReader`, checks the Proxy controller reference and recognises dedicated
token volumes using their token-only source shape and canonical mount path/hash.
Mount indexing makes detection linear in volumes and mounts. Only obsolete
volumes and their mounts are patched, with a resource-version precondition.
Tests cover realistic default projections and unrelated workload preservation,
last-token removal, foreign ownership/no writes, no Deployment/no creation,
idempotency, a concurrent owner change, a concurrent template edit and a fresh
reconciler retry. One validation-failure test proves the insertion point and
preserved published revision; the complete early-exit matrix remains 2C-1b.

The package race suite, final full unit/integration suites (201 Ginkgo specs
plus isolated watch tests), lint, build, tidy and `make verify` pass. A compiler
overlay removing optimistic locking made both conflict tests fail; the original
implementation passes. No API, generated output or dependency changes were
required. This task does not establish kubelet withdrawal or add the status
fields planned for 2C-2. Stop here before starting 2C-1b.

#### Task 2C-1b — Withdrawal early-exit scenario matrix

- [x] With the mechanism from 2C-1a in place, prove withdrawal fires on every
  early-return path: dangling inline/Policy references, malformed Policy YAML,
  missing Policy/source/account, invalid config, oversized output, API
  conflicts, retry, restart, last declaration removal, last declaration plus
  identity removal, no Deployment and an unowned Deployment occupying its name.
  Assert withdrawal leaves automatic-mount settings and Kubernetes default
  volumes untouched on every path.

**Dependencies:** 2C-1a. **Scope:** medium.
**Files:** `pkg/controller/praxis/token_withdrawal_reconcile_test.go` keeps the
reconciliation matrix separate from the existing mechanism tests. No production
changes or test seams were needed.
**Verify:** `go test -race ./pkg/controller/praxis`.

**Evidence (2026-12-14):** twelve fallback rows exercise controller validation,
malformed/missing Policy, missing ServiceAccount/Secret/ConfigMap, both native
and Policy output-size limits, cluster-family reads, retained Service families,
native ConfigMap publication failure, and removal of the last declaration plus
identity. Each starts from a published baseline and verifies exactly the removed
token volume/mount, preserved default projection and automount setting, old
ConfigMaps and unchanged published revision. Repeated reconciliation and a fresh
reconciler must leave the projection removed without additional Deployment writes.

Separate tests cover inline/Policy dangling aliases that remain non-blocking,
API read/conflict recovery, missing/foreign Deployments and a late Service-write
failure after Deployment publication. Dangling-alias checks inspect the currently
mounted ConfigMap, not a retained old revision. Late publication permits normal
template updates while preserving old ConfigMaps and published revision on failure.

A compiler overlay disabling withdrawal made all twelve fallback rows fail.
The original implementation passes the package race suite; the unit/integration
regression suites, lint, tidy, build and `make verify` pass. Only tests changed.
These cases use the controller's fake Kubernetes client: real-apiserver lifecycle
proof remains 2C-2, and actual Pod mount/withdrawal evidence remains 2D-3.
Stop here before starting 2C-2.

#### Task 2C-2 — Projection status and controller lifecycle

Consolidates original 2C-2 and 2C-3. Status semantics and their real-apiserver
lifecycle proof ship together; envtest does not establish kubelet behaviour.

Evidence: `token_status_test.go` covers reference counts, partial
discovery, bounded logs, template conditions, failed withdrawal and status
conflicts. `proxy_token_status_test.go` exercises Policy edits and inline
withdrawal/recovery and progressing/stalled workload observations with envtest.
`proxy_policy_tokens_test.go` covers cross-namespace Policy consumption and
token lifecycle; `proxy_token_conflict_test.go` exercises a real API-server
Deployment conflict, restart-style recovery and retained ConfigMaps. Envtest
does not establish kubelet or runtime behaviour.

**Projection status:**

- [x] Add the per-token `status.serviceAccountTokens` reference states, optional
  exact reference counts and generation semantics defined above, without exposing consumer lists.
  Collect declared references before render/validation failure exits, after
  withdrawal, and keep this observation separate from token mount application.
  Add bounded structured debug logs identifying the known filter/Policy uses.
- [x] Implement `TokenProjectionsApplied` and API reason constants. Compute its
  result from the actual owned template; do not report desired changes applied
  on a failed patch. Keep publishedRevision unchanged on fallback-only removal.
- [x] Refresh readiness/serving observations on failure exits and report
  rolling/stalled Deployment progress without forced Pod deletion. Assert that
  patch success, desired workload readiness and credential revocation are never
  conflated; old ready replicas cannot establish desired rollout completion.

**Controller lifecycle through envtest:**

- [x] Verify published configuration and Deployment mounts through add, edit,
  remove, restore and consumer removal for inline and Policy uses. Combine
  withdrawal with an unrelated rejected edit and verify subsequent reconciles
  never restore the projection. Reorder/default equivalence is a no-op.
- [x] Assert condition transitions, generation/revision handling, per-Proxy
  diagnostics, ownership protection, stale-cache/API conflict recovery and
  preservation of previous ConfigMaps. Envtest does not claim kubelet rotation.
- [x] Verify referenced and unreferenced declarations, unused aliases,
  cross-namespace Policy aliases, incomplete Policy discovery (including a
  known inline reference alongside an unreadable Policy), and rendering errors
  with readable file declarations. A Policy reference edit must refresh status
  without a Proxy generation change. Verify counts for repeated Policy entries
  and multiple aliases to one token, explicit zero for Unreferenced, and omitted
  counts during incomplete discovery even with a known reference. Bounded log
  output must not truncate counts. Check deterministic ordering, declaration
  removal/empty inventory, and that logs identify consumers without token
  contents and respect their output bound.

**Dependencies:** 2C-1b. **Scope:** medium.
**Files:** `api/praxis/v1alpha1/proxy_types.go` (reference-status types and constants),
`pkg/controller/praxis/proxy_controller.go`, `token_withdrawal.go`,
`token_withdrawal_test.go`, `proxy_ready_test.go` in that controller directory,
`test/integration/proxy_serviceaccounts_test.go` and `proxy_cache_scoping_test.go`
only if a cache-specific regression needs it. Include generated deepcopy/CRD
output and update `docs/status-reference.md` when the API is implemented.
**Verify:** `go test -race ./pkg/controller/praxis`; `make test-integration`,
plus the common handoff checks above.

### Checkpoint C — Withdrawal overrides preservation

- [x] Unit and integration suites pass; `make build` and `make lint` pass.
- [x] Review removal under every early exit, not only the happy rendering path.
  Prove no SA/RBAC mutation, automatic rollback or forced Pod deletion occurs.

**Verification (2026-12-17):** `make test-unit GO_TEST_FLAGS=-count=1`
passed with race detection and fresh execution. `make test-integration
GINKGO=/tmp/gateway-checkpoint-c-ginkgo` passed all 225 Ginkgo specs (none
pending or skipped), plus the standalone envtest tests. The temporary CLI was
built from the module's Ginkgo dependency (`go build -o
/tmp/gateway-checkpoint-c-ginkgo github.com/onsi/ginkgo/v2/ginkgo`) to match
v2.36.0; the existing local CLI was v2.34.0. `make build`, `make lint`,
`make tidy` and `go mod tidy -diff` in both modules passed. Focused controller
and log-shutdown race tests and gopls diagnostics also passed. Two lint blockers
were fixed: deferred status observation was extracted into a private helper,
and the log-shutdown test now wraps write errors and reports short writes
separately. Full unit/integration checks passed after those fixes.

**Review evidence:** `prepareTokenReferences` calls
`withdrawServiceAccountTokens` before validation, rendering, dependency checks
and publication in `proxy_controller.go`. The withdrawal patch in
`token_withdrawal.go` reads the Deployment directly, checks controller-owner
identity and live Proxy UID/generation, and uses optimistic concurrency. It
only removes identified obsolete token volumes and mounts. The twelve rows in
`TestWithdrawalBeforeReconcileGates` assert that other Deployment fields,
default token mounts, old ConfigMaps and published revision survive failure,
retry and restart. Inverting the withdrawal no-op guard through a temporary
compiler overlay made all twelve rows fail; repository source was unchanged
by that experiment. Freshness, owner/conflict and envtest tests cover stale
Proxies, foreign Deployments, rejected edits and recovery. Source review found
no ServiceAccount/RBAC mutation, automatic rollback or Pod deletion; generated
RBAC grants ServiceAccount reads only and no Pod access. Projection failures
surface through `TokenProjectionsApplied` reasons; workload observations remain
separate in `Ready` and `servingReplicas`.

**Limits:** Integration evidence covers the 64-declaration admission limit and
an existing 65-entry inventory after schema tightening, not cluster-scale
throughput. Envtest models Deployment status; real workload rollout observations
remain in 2D-3. Token validity, file materialisation, filesystem enforcement,
rotation and credential revocation are outside controller acceptance.
Verification applies to the current working files. No git commands,
commits, public updates or clean-checkout `make verify` were performed.

### 2D — Runtime evidence and documentation

#### Task 2D-1 — Verify generated token resources and configuration

Acceptance covers controller output: ServiceAccount selection, token projection
fields, read-only mount settings, and inline/Policy paths matching those mounts.
Most coverage belongs in unit/envtest tests. The small kind scenario inspects
generated resources and configuration only. It performs no container exec,
file read/write probe or TokenReview request.

- [x] Verify that the selected ServiceAccount, declared audience/requested
  lifetime, projection path and read-only mount setting reach the Deployment
  template. Retain unit coverage in `serviceaccount_tokens_test.go` and
  `proxy_hot_reload_test.go`, and envtest coverage in
  `proxy_serviceaccounts_test.go` and `proxy_policy_tokens_test.go`.
- [x] Verify inline and Policy aliases resolve to paths matching generated
  mounts, using the published native and Policy ConfigMaps. Retain the existing
  unit/envtest alias coverage, including cross-namespace Policy handling, plus
  a small kind scenario checking controller-owned workload specifications and
  both published ConfigMaps. Do not read container files to make this assertion.
- [x] Preserve ownership-chain assertions and cleanup of test resources. Remove
  the superseded receiver infrastructure, exec/output-capture helpers, token
  reads, TokenReview clients and filesystem write probes. Do not add test-only
  RBAC or inspect token bytes.

**Dependencies:** checkpoint C. **Scope:** small.
**Files:** `test/e2e/proxy_serviceaccounts_test.go`; most resource, alias and
status cases already exist in unit/envtest suites. Keep production APIs,
controllers, dependencies, default runtime image and unrelated tests unchanged.
**Verify:** `make test-unit`, `make test-integration`, `make lint`, `make build`
and the focused kind scenario after checking the intended local context.
Full-suite E2E remains appropriate for rollout/lifecycle work in 2D-3; it is
not required again solely to remove the independent credential probes.
**Boundary:** these assertions establish controller output, not issued-token
identity/validity, projected file contents, filesystem enforcement, Guardrails
requests or runtime credential consumption. No rotation proof or runtime
reread documentation is required.

**Earlier verification (2026-12-17):** The broader version passed unit tests,
225 integration specs plus standalone envtest tests, build/lint and a full
IPv4 E2E run (16 passed; one IPv6-only spec skipped). That version included
credential and filesystem probes subsequently removed at the user's request.
Its TokenReview, token-content and filesystem results are not acceptance
criteria or claims made by the current test. Historical logs remain under
`/tmp/gateway-2d1-projection/`.

**Current verification (2026-12-17):** `make test-unit
GO_TEST_FLAGS=-count=1`, `make test-integration
GINKGO=/tmp/gateway-checkpoint-c-ginkgo` (225 specs plus standalone envtest
tests), `make build`, `make lint` (zero issues), gopls diagnostics and the
focused kind scenario all pass. The focused race-enabled scenario
`Proxy service account token configuration` passes in about two seconds on
`kind-gateway-controller-dev`. It inspects resource specifications and both
published ConfigMaps without waiting for runtime readiness or reading tokens.
Logs are under `/tmp/gateway-2d1-config/`. Completion refers only to the
controller resource/configuration scope. No production code, dependencies,
RBAC or unrelated test helpers changed; no git commands or public updates
were performed.

#### Task 2D-2 — Retired: runtime rotation proof

Removed from controller acceptance by the 2026-12-17 scope decision. No
implementation or completion claim is required. Kubernetes rotation and the
runtime's use of changed credentials are outside this plan's test boundary.

#### Task 2D-3 — Prove withdrawal and failure reporting on a real cluster

- [x] Remove a declaration while leaving a consumer. Observe updated Deployment
  template and replacement Pod specifications without that mount; verify
  projection/rollout conditions and affected-entry diagnostics. Cover a
  replacement that cannot become ready and the controller reporting the stall
  without deleting old Pods.
- [x] Restore the declaration or remove the consumer and verify recovery.
  Assert no token contents are placed in generated configuration. Exercise
  default audience omission separately from custom audience. Verify the default
  mount remains in Pod specifications with explicit identity and an empty
  inventory; also verify a ServiceAccount that disables automount is respected,
  while declared explicit projections remain configured. Removing the last named
  declaration must not remove an independently supplied default mount. Inspect
  resource specifications, rollout observations and controller status; do not
  add container exec or token-validity checks.

**Dependencies:** 2D-1, 2C-2. **Scope:** small.
**Files:** `test/e2e/proxy_serviceaccounts_test.go`,
`pkg/controller/praxis/proxy_controller.go`,
`pkg/controller/praxis/proxy_ready_test.go`, `docs/status-reference.md`.
**Verify:** `make test-e2e`. Admin Pod deletion, if needed for fixture cleanup,
is explicitly a test action and must not be attributed to the controller.

**Verification and parent review (2026-12-17):** The new lifecycle scenario
leaves inline/Policy consumers in place while removing their declaration,
checks generated ConfigMaps and affected-alias diagnostics, and observes a
replacement Pod without the named projection. It restores the declaration
with an omitted audience and separately checks automatic-mount compatibility,
including a ServiceAccount that disables automount. No credential contents,
container filesystem probes or token-validation APIs are used.

The stall fixture patches only the test Deployment's progress deadline to
15 seconds and requests an intentionally unavailable image through Proxy.
The real Deployment reports `Progressing=False/ProgressDeadlineExceeded`.
The old ready Pod remains throughout a ten-second observation while the new
Pod lacks the withdrawn projection; `servingReplicas=1`,
`TokenProjectionsApplied=True/Applied` and `Ready=False/RollingOut` describe
different facts at the current Proxy generation. Restoring the declaration
and pinned image recovers readiness without manually deleting Pods.
This is bounded workload evidence, not a credential-revocation claim.

The first runs exposed a controller gap: Ready did not mention an observed
Deployment deadline failure. The fix adds a fixed diagnostic to incomplete
rollouts only after the Deployment has observed its current generation,
preserving existing reasons and replica counts. Unit regressions failed on
both serving and zero-ready stalls before the fix, then passed with stale
status, ordinary progression, unrelated failure and completed-rollout cases.
Arbitrary upstream condition messages are not copied. The E2E waits for the
Deployment watch to propagate the updated Proxy diagnostic.

Final checks all pass: `make test-unit` (race enabled),
`make test-integration GINKGO=/tmp/gateway-checkpoint-c-ginkgo` (225 specs
plus standalone manager tests), `make build`, `make lint` (zero issues),
gopls checks, `make tidy` and `go mod tidy -diff` in both modules. Root and
consumer module files and controller manifests/RBAC match the pre-task
snapshots. The focused kind
run passed all three selected specs; the full command
`KUBECONFIG=/tmp/gateway-2d3/kubeconfig make test-e2e
GINKGO=/tmp/gateway-checkpoint-c-ginkgo` passed 18 specs with one existing
IPv6-only skip on `kind-gateway-controller-dev`. The existing cluster was
reused and the rebuilt manager image loaded and rolled out before these runs.

Logs are under `/tmp/gateway-2d3/`: `deadline-unit-red.log`,
`deadline-unit-green.log`, `focused-parent-final.log`, `e2e-parent-final.log`
and the `*-parent-final.log` unit/integration/build/lint/diagnostic/tidy logs.
The full run observed baseline Pod `3b9573b2-47ed-4392-a9be-15f875cca068`,
withdrawn replacement `a88f38af-a511-4b0e-8cc3-6e1e289f8895`, retained/recovered
Pod `85d771f9-6340-4cab-9755-04fc9d64916c` and stalled replacement
`dbdd80c2-8b78-4394-9aa4-178a98625526`. The stalled Deployment was generation
7; Proxy conditions observed generation 4. No token-fixture namespaces remain
after cleanup (`cleanup-parent-final.log`). Parent review found no remaining
2D-3 acceptance gaps. Task 2D-4 and checkpoint D remain open.

#### Task 2D-4 — Operator examples and credential-revocation runbook

Consolidates original 2D-4 and 2D-5. The prominent withdrawal warning and
verified operator runbook remain mandatory acceptance criteria.

**Checkpoint-B guide (2026-12-10):** The existing
[file dependencies guide](../guides/file-dependencies.md#serviceaccount-tokens)
now covers declaration and alias syntax, namespace rules, defaults, status and
current withdrawal limits. Native consumer settings remain explicit placeholders.
This early guide update does not complete the projection-verified examples or
operator runbook below.

**Examples and handoff guidance:**

- [ ] Add a complete verified example with SA, Proxy, projection and inline/Policy
  file aliases, plus the commands used to inspect the generated workload and
  status. Keep application-specific authentication settings outside the example.
  Do not add runtime reread documentation or require a Guardrails receiver.
- [ ] Document namespace resolution, unused declarations, defaulting, automatic
  mounting compatibility, status and normal rolling withdrawal. Link the
  withdrawal section to the operator runbook below.

**Withdrawal versus credential revocation:**

- [ ] Put a prominent warning at the start of the design and operator-guide
  withdrawal sections: removing a declaration does not revoke credentials.
  A stalled rollout can leave old Pods using and renewing tokens without a
  rollout completion deadline. Administrators must terminate affected old Pods
  to stop that access; the controller will not force termination.
- [ ] Provide an operator runbook to identify the affected projection and old
  Pods, inspect rollout status, terminate them when required and verify they are
  not recreated from an old ReplicaSet/template. Distinguish manual operator
  actions from controller behaviour. Explain that default token mounts and SA
  permissions remain independent, and that token invalidation also depends on
  the receiver's validation; do not promise immediate or identity-wide revocation.
- [ ] Check the warning/runbook against the real stalled-rollout evidence from
  2D-3. A reader must be able to determine the required operator intervention
  without reading implementation tasks. Do not add forced termination or other
  controller behaviour as part of this documentation task.

**Dependencies:** 2D-1, 2D-3. **Scope:** medium.
**Files:** `docs/guides/file-dependencies.md`, `docs/design/example-mappings.md`,
`docs/design/core-file-dependencies.md`, this plan and milestone overview.
**Verify:** compare examples to generated schemas and real-Pod fixtures; check
relative links and distinguish implemented behaviour from remaining limitations.
Walk through the runbook against the 2D-3 fixture, verify documented commands
and observed outcomes, and review that both withdrawal sections begin with the
warning and make the operator's responsibility explicit.

### Checkpoint D — M2 complete

- [ ] All 12 active tasks have recorded verification evidence for the revised
  controller boundary; unit/integration and real-Pod projection/lifecycle
  checks pass. Retired 2D-2 is excluded and is not counted as completed.
  Build/lint pass; generated output accompanies source changes.
- [ ] The prominent warning and operator runbook from 2D-4 are present and
  verified against stalled-rollout evidence; a general lifecycle caveat is
  insufficient to satisfy this documentation requirement.
- [ ] Human review approves API defaults, status semantics, migration behaviour
  and withdrawal implementation. No required claim relies only on a fake client.
- [ ] Update #93 progress only after showing the exact public content. Commit,
  push and clean-checkout verification require the user's git authorisation.

## Scheduling and model handoff

Tasks are deliberately ordered for serial implementation: revised 2D-1, then
2D-3, then 2D-4. No parallel agent work is needed to execute this plan. The
highest-risk decisions are the withdrawal
fallback, revision compatibility and truthful condition semantics; review those
at checkpoint C before handing the runtime slices to a simpler model.

Each implementation handoff must require applicable agent-skills, the canonical
`gateway-controller-craft` skill and the repository's Go-agent workflow, and
state task ID, dependencies already landed,
owned files, acceptance criteria, exact verification command, and prohibitions
on unrelated changes. Never hand off an entire milestone as one task. The
finalised contract above is the baseline for every handoff; do not re-decide it
inside an implementation task without updating the design.

## Source notes

Inspected source boundaries: `ProxySpec`, `FileReference`, `renderedConfig`,
`renderFilterEntry`, `inlineFileResolver`, `renderPolicy`, `planChainProjections`,
`mountLayoutKey`, `computeStartupRevision`, `ProxyReconciler.reconcile`,
`reconcileDeployment`, `buildVolumes` and `updateReadyStatus`.

Kubernetes v0.37.2 API comments confirm default audience and requested 3600-second
lifetime. Pinned [v1.37.2 projection validation](https://github.com/kubernetes/kubernetes/blob/v1.37.2/pkg/apis/core/validation/validation.go)
confirms lifetime bounds of 600 through 4294967296 seconds. Core leaves Pod
automatic mounting unset so Kubernetes respects the selected ServiceAccount's
setting. Explicit projections are independent of automatic mounting; see the official
[ServiceAccount configuration](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/)
and [projection documentation](https://kubernetes.io/docs/concepts/storage/projected-volumes/#serviceaccounttoken-projected-volumes).
Task 2D-1 validates generated workload specifications and published paths;
support for a particular credential-consuming filter is not an acceptance
requirement.
