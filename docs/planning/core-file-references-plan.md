# Core API File References — Milestone Overview

Let Core API users declare file dependencies on inline filters and Policies,
resolve them to deterministic paths, and mount the backing Secrets and
ConfigMaps read-only without manual Deployment edits. Extend this mechanism
with Proxy-owned service-account token projections for integration consumers.

## User outcomes by milestone

These are milestone completion outcomes. The detailed M1/M2 plans begin with
stage-by-stage capability tables showing what is implemented and what remains
unverified.

| Milestone | What a Core API user can do when complete | Current boundary |
| --- | --- | --- |
| M1 — Same-namespace files | Reference same-namespace Secrets/ConfigMaps from inline filters and Policies, receive read-only mounts and dependency status, and have source events re-resolve affected consumers. | Complete. Operator guidance, file-backed Policy decisions, source recovery, mount-layout rollouts and revision cleanup are verified. Reload behaviour remains consumer-specific. |
| M2 — ServiceAccount tokens | Select workload identity, project tokens at resolved inline/Policy alias paths, withdraw projections under failure conditions and follow verified withdrawal guidance. | Checkpoints A–C, 2D-1 configuration checks and 2D-3 workload withdrawal/recovery passed. Operator examples and the runbook remain in 2D-4. Cross-namespace Secret/ConfigMap sources remain blocked. |
| M3 — Cross-namespace sources | Consume a Policy's Secret/ConfigMap dependencies across namespaces through synchronised, controller-owned copies. | Proposed; not required for M2 token aliases. |
| M4 — Revision lifecycle | Benefit from broader revision reuse/cleanup and reload refinements, including interaction with cross-namespace copies. | Proposed; M1 already provides mount-layout isolation and M2 must implement token withdrawal. |

Tracking issue: [#93](https://github.com/praxis-proxy/gateway-controller/issues/93).
Design: [core file dependencies](../design/core-file-dependencies.md) and
[filter mappings](../design/example-mappings.md).

This document defines milestone scope. Implementation tasks, progress,
validation requirements and known blockers belong in the detailed milestone
plans.

## M1 — Same-namespace file references

Support inline-filter and Policy file references, URI resolution, read-only
mounts, rendered Policy-document publication, resolution status, and source
watches with late-source retry. Source watches retain metadata only, use direct
content reads and index consumers without labelling user-owned sources. Include
operator documentation and runtime verification.

Mount-layout isolation is part of M1: mount-changing edits need a new config
revision and rollout so existing pods retain config compatible with their
mounts. Cross-namespace Policies without file dependencies remain supported;
cross-namespace Secret/ConfigMap delivery belongs to M3.

See the [detailed M1 plan](core-file-references-m1-plan.md) for tasks, progress,
acceptance checks and remaining limitations.

## M2 — Proxy-owned service-account token projections

Prioritise projected tokens for integration before cross-namespace source
delivery. Build on M1 reference resolution, mounting and mount-layout isolation.

The Proxy administrator selects an existing same-namespace ServiceAccount and
declares the named token projections available to filters. Inline filters and
Policies reference those declarations through `serviceAccountTokenRef`; they
cannot create projections or override identity, audience or lifetime. Core does
not manage ServiceAccounts or receiver-specific RBAC bindings.

Cover declaration validation, automatic token mount behaviour, missing-account
and missing-declaration status/recovery, deterministic paths, additions,
audience/lifetime and identity changes, and withdrawal while references remain.
Verify generated ServiceAccount selection, audience/lifetime fields, mount
settings and alias paths, primarily through unit/envtest coverage. Include real
rollout and mount-specification removal checks, plus operator examples.
Withdrawal behaviour is required in M2 and
must not be deferred to the broader revision lifecycle milestone.

Removing a declaration updates the Deployment and initiates a rollout even
when dependent references remain unresolved. Preserve the filter entries and
their expected paths, allowing runtime failures; last-known-good preservation
must not retain the removed projection. Report the affected chain/filter and
Policy uses on each consuming Proxy, plus rollout progress or failure. Updating
the Deployment does not imply that old Pods have terminated or issued tokens
are immediately invalidated. Use normal Deployment rolling behaviour, including
when replacement stalls. The controller reports the stall and continues
reconciliation; forced Pod termination is the administrator's decision.

Dependencies: M1 machinery; cross-namespace Secret/ConfigMap copying is not
required. Cross-namespace Policy reference handling must distinguish a token
declaration on the consuming Proxy from a source in the Policy's namespace.

The [detailed M2 plan](core-file-references-m2-plan.md) contains the finalised
contract and 12 active tasks (eleven complete, one pending). The agreed
controller boundary retires 2D-2's runtime rotation proof and replaces 2D-1's
Guardrails authentication fixture with controller resource/configuration checks.
It defines defaults/bounds, Proxy-scoped token paths, revision rules, status and
ServiceAccount metadata watches/direct reads. Pod automatic mounting is left to
Kubernetes and the selected ServiceAccount, including with an empty inventory.
Named projections are additional mounts; withdrawal does not remove Kubernetes'
default token mount. Tasks 2A-1 through 2A-3 are implemented and reviewed;
2A-3 is merged in #149 (`389e01e`) and 2A-4 is committed as `8ad06c6`, using
the Secret metadata-watch foundation merged in #146 (`e3ef03f`). Checkpoint A
and inline and Policy token aliases are implemented; checkpoint B passed.
Task 2C-1a implements the narrow withdrawal mechanism and core concurrency
tests; 2C-1b verifies the controller failure matrix. Task 2C-2 completes
projection/reference status and real-apiserver lifecycle checks. Checkpoint C
passed on 2026-12-17; verification and review evidence is recorded in the M2 plan.
M1 ConfigMap conversion and general source routing are implemented and verified
in the combined 1F change. Its cache/importer and source-routing stages retain
separate acceptance checks in the M1 plan. M1 operator guidance and runtime
acceptance checks are complete, including file-backed Policy decisions and
source/removal lifecycle coverage. M2's runtime requirements remain separate.

Checkpoint B, after account resolution and both token-reference handoffs, is
the first usable alias-based flow for controlled integration. Broader use also
requires checkpoint C's withdrawal guarantees and 2D-1's generated resource
and configuration checks. Task 2D-3 verifies real workload withdrawal,
stalled-rollout diagnostics and recovery. Operator guidance remains a completion
requirement. Consolidated Task 2D-4 retains the prominent warning and verified
revocation runbook, including administrator action when a stalled rollout
leaves old Pods using and renewing withdrawn tokens.

The controller selects identity, renders projections and paths, and reconciles
workload changes and status. Task 2D-1 verifies generated ServiceAccount,
projection and mount specifications and matching inline/Policy paths.
Kubernetes issues and projects tokens and executes rollouts. Guardrails
authentication, token rotation behaviour and runtime
credential consumption are outside this milestone's acceptance criteria. No
runtime reread documentation is required.

## M3 — Cross-namespace delivery

Deliver file dependencies across namespaces through controller-managed copies.
Cover copy ownership, synchronization and cleanup, cross-namespace Policy file
consumption, and source discovery across namespaces.

## M4 — Revision lifecycle and reload refinements

Build on M1 mount-layout isolation with broader revision reuse and garbage
collection, compatible-edit reload guarantees, and interactions between
revisions and cross-namespace copies.
