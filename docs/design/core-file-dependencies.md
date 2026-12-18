# External file dependencies for Core API filters

| Milestone | Scope | Status |
| --- | --- | --- |
| M1 | Same-namespace file references and Policy documents | Complete. Resolution, mounting, Policy publication, metadata cache/importer safety and source-event routing are verified. The pinned Policy attribute-file consumer and lifecycle checks pass under kind; reload behaviour remains consumer-specific. |
| M2 | Proxy-owned service account token projections | Identity, mounts, account resolution, aliases, withdrawal and controller status are implemented; checkpoints A–C, 2D-1 and 2D-3 passed. Operator documentation is corrected; final 2D-4 live verification awaits a restored kind cluster. Checkpoint D remains open. Cross-namespace Secret/ConfigMap sources remain blocked. Runtime credential consumption and rotation remain outside the boundary. |
| M3 | Cross-namespace Secret/ConfigMap delivery | Proposed; no detailed plan yet. |

The current implementation supports cross-namespace Policies without file
dependencies or with token-only files; those declaring Secret or ConfigMap
files report `ResolvedRefs=False`. Detailed
progress is tracked in the [milestone plans](../planning/core-file-references-plan.md).

Related work: [Core filter file dependencies #93](https://github.com/praxis-proxy/gateway-controller/issues/93).

## Overview

Core API users need to supply configuration files, credentials and TLS material
to Praxis filters without editing controller-managed Deployments.

This proposal adds named file references to filter and Policy configuration.
The Core controller resolves each reference, renders its filesystem path and
creates the matching read-only mount. `praxis://files/<reference-name>` identifies
a declared reference; `praxis://files` identifies the filter chain's shared file
root.

The [Prometheus Operator's fixed mount convention](https://github.com/prometheus-operator/prometheus-operator/blob/main/pkg/prometheus/common.go)
is the reference for controller-owned placement. This proposal also lets the
controller resolve references while rendering native Praxis configuration.

See [Existing filter examples](example-mappings.md) for mappings of the filters
listed in issue #93.

## Use cases

- **Configuration files:** mount a routing-overlay ConfigMap and set
  `intelligent_route.overlay_file` to its path. Render a referenced Policy as
  a file and set the native policy filter's `config_path`.
- **Credentials:** supply a metering token, provider API key or service-account
  credential from a Secret.
- **Credentials selected at request time:** start `credential_inject` with an
  empty credential table and a directory root. `intelligent_route` supplies the
  selected credential's namespace, Secret name and key. Core projects the
  declared Secrets in the layout the credential filter expects. A route
  reference alone does not authorize adding another Secret to the projection.
  See the [projected credential example](https://github.com/praxis-proxy/ai/blob/main/examples/configs/intelligent-route-projected-credentials.yaml).
- **TLS material:** supply CA bundles, client certificates and private keys
  through ConfigMaps or Secrets.
- **AI Gateway generation:** let the AI Gateway layer declare file references
  through Core, including references inside generated Policy documents.
- **Updates and cleanup:** rotate credentials, update configuration and remove
  dependencies through the API. Report missing dependencies, preserve user-owned
  sources and distinguish files being projected from the runtime applying them.

## Proposal

### Constraints

- **Read-only mounts:** Secret and ConfigMap files use mode `0644`, matching the
  current controller default. This version has no per-reference permission
  settings.
- **Secret handling:** Secret values must not appear in generated ConfigMaps,
  status, events or logs.
- **Local reference names:** names in a filter's `files` list must be unique
  within that filter configuration. Names in `Policy.spec.files` must be unique
  within that Policy. Different configurations may reuse names; lookup is local
  to the declaring configuration.
- **Shared roots within a chain:** filters in one chain share its projected
  sources. Different chains have separate roots. This separates layouts and
  reference resolution, but filters run in the same process and can access
  other mounted paths.
- **Resource-local sources:** Secrets and ConfigMaps must be in the namespace
  of the resource declaring the reference. Inline Proxy references use the
  Proxy's namespace; Policy references use the Policy's namespace.
- **Cross-namespace Policy use:** a Proxy may reference a Policy in another
  namespace and consume its declared dependencies. Proxy authors are trusted
  with this access. This version requires no Policy-side grant or back-reference.

For example, a Proxy in `gateway-system` using a Policy in `team-alpha` resolves
that Policy's Secrets and ConfigMaps in `team-alpha`. The Policy cannot select
sources outside its own namespace.

### File references and paths

The examples below show the Core API file-reference model.

```yaml
inlineFilter:
  type: external_metering
  files:
    - name: metering-auth
      secretRef:
        name: metering-provider
        key: token
  config:
    internal_auth_token:
      file: "praxis://files/metering-auth"
```

Each entry in `files` selects exactly one source through `secretRef`,
`configMapRef` or the `serviceAccountTokenRef` described below.
Secret and ConfigMap references require `name` and accept an optional `key`:

- With `key`, project that data entry as a file.
- Without `key`, mount all current and future keys in the source as a directory.
  Do not enumerate its current keys in the Pod specification.

The entry's own `name` is the file reference name. It does not rename the source
object or its keys on disk.

Reference names and chain names must be valid
[DNS-1123 labels](https://github.com/kubernetes/apimachinery/blob/master/pkg/util/validation/validation.go#L146),
enforced by the CRD schema. Chain names become
filesystem components; reference names are lookup aliases. 

| Reference | Resolves to |
| --- | --- |
| `praxis://files/<reference-name>` | The selected file, or the source directory if `key` is omitted. |
| `praxis://files` | The consuming chain's file root. |

These are the only supported URI forms. Unknown names, extra path segments,
trailing slashes, query strings and fragments are errors. 

Construct paths from the validated chain name and original source identity.
Source object names and keys retain their Kubernetes constraints. Before
publishing configuration, verify that Secret/ConfigMap paths remain beneath the
consuming chain's intended `files` directory and generated Policy documents
remain beneath `/etc/praxis/policies`. Projected token paths require a separate
Proxy-scoped root specified in the token projection plan. Reject an unsafe path rather than
cleaning it into a different path.

The controller replaces complete string values in native filter configuration
and the parsed `Policy.spec.document`. It does not interpolate references within
larger strings. Stored Policy documents retain their URIs; only rendered copies
contain resolved paths.

Secret and ConfigMap contents remain unchanged, including in cross-namespace
copies. The controller does not parse or rewrite reference-looking source data.

Within a chain, references to the same source share one projection: key-specific
references project the union of their keys, and if any reference omits `key`, the
whole source is projected once. Either way, each named reference still resolves to
its own selected file or source directory.

Feature documentation must recommend grouping related files into shared Secrets
or ConfigMaps, rather than using a separate source for each file. Reusing a
source reduces the number of projections and mounts within a chain.

#### Reference an individual file

A ConfigMap reference uses the same structure:

```yaml
inlineFilter:
  type: intelligent_route
  files:
    - name: routing-overlay
      configMapRef:
        name: routing-overlay
        key: overlay.json
  config:
    overlay_file: "praxis://files/routing-overlay"
```

Secret and ConfigMap files use this layout:

```text
/var/run/praxis/filter-chains/<chain-name>/files/<namespace>/<source-name>/<key>
```

For chain `inference` and a source in `grid-demo`, the metering example resolves to
`/var/run/praxis/filter-chains/inference/files/grid-demo/metering-provider/token`.

The namespace, source name and key all come from the original source, and
references to the same source are combined. Different sources that would occupy
the same directory are rejected — including a same-name Secret and ConfigMap in
one namespace under the same chain root.

#### Reference the chain's file root

A filter that locates files at request time can use the root directly:

```yaml
inlineFilter:
  type: credential_inject
  files:
    - name: granite-credentials
      secretRef:
        name: granite-provider
  config:
    credentials: []
    projected_credential_mount_base: "praxis://files"
```

In chain `inference`, `praxis://files` resolves to
`/var/run/praxis/filter-chains/inference/files`. Omitting `key` projects every
entry in `granite-provider`:

```text
files/
└── grid-demo/
    └── granite-provider/
        ├── one
        └── two
```

This matches the runtime's `<root>/<namespace>/<secret-name>/<key>` lookup.
The namespace identifies the original source and preserves the required layout;
it does not allow a reference to select a source outside its declaring resource's
namespace.

#### Reference files from a Policy

A Policy declares references in `spec.files` and uses their URIs in
`spec.document`:

```yaml
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: gateway-auth
  namespace: security
spec:
  files:
    - name: api-keys
      secretRef:
        name: consumer-keys
        key: keys.yaml

  document: |
    engine_settings:
      dispatch: policy

    plugins:
      - name: api-key-auth
        kind: identity/api-key
        hooks: [identity.resolve]
        on_error: fail
        config:
          credential:
            kind: header
            name: X-API-Key
          provider:
            kind: file
            path: "praxis://files/api-keys"
            refresh_secs: 5
            max_staleness_secs: 30

    global:
      authentication: [api-key-auth]
      authorization:
        pre_invocation:
          - "require(authenticated)"
      assertions:
        request:
          strip: [X-API-Key]
```

The controller parses and validates every document, but only modifies and
re-emits YAML when an entire decoded string value is a file reference that
needs replacement. If no values need replacement, it publishes the
original document byte-for-byte, preserving comments, whitespace, quotes and
document markers, even when `spec.files` declares unused sources. URI text in
comments, mapping keys or embedded text does not trigger rewriting. Parsing
is still required to recognise escaped URI values and reject malformed YAML,
duplicate keys, additional documents and undeclared references.

References resolve against that Policy's `spec.files`. In chain `inference`,
the provider path becomes
`/var/run/praxis/filter-chains/inference/files/security/consumer-keys/keys.yaml`.
The source Secret is in `security`, even if the Proxy is in another namespace.

The stored Policy retains its URIs. Each consuming chain receives a rendered
document whose file paths match that chain's mounts. The controller publishes
the native configuration and Policy documents together so new Pods receive a
consistent set, while old Pods retain the configuration they can use.

Content-only changes update in place. Changes to mounted sources or the set of
Policy document paths produce a new revision and a rollout. Previous generated
configuration remains available until its workloads no longer need it.

Native configuration and rendered Policy documents each have a 1 MiB ConfigMap
limit. If either output is too large, report the failure and preserve the last
published configuration and workload. Splitting documents across ConfigMaps is
outside this version's scope.

Publication naming, snapshot consistency, size accounting and revision inputs
are defined in the [file-reference implementation plan](../planning/core-file-references-m1-plan.md#policy-publication-implementation-contract).

#### Alternatives considered

| Approach | Pros | Cons |
| --- | --- | --- |
| User supplies the literal mount location, such as `/var/run/praxis/filter-chains/<chain>/files/<namespace>/<source>/<key>` | Removes URI rewriting and its YAML re-emission risks. The controller can publish the document verbatim while still validating dependencies and mounting sources. | Exposes the mount layout as a public compatibility contract. Chain-specific paths tie a reusable Policy to a deployment layout. Users must keep document paths aligned with file declarations. A layout change requires updating affected user-authored Policies and inline filter configs, or retaining the old mount paths for compatibility. |
| User supplies `praxis://files/<name>` or the chain-root form `praxis://files` | Keeps documents independent of physical mount locations. Named dependencies resolve against declared files, and a reusable Policy can resolve in each consuming chain. The controller can change mount locations without requiring users to rewrite document paths. Documents without reference values are published byte-for-byte after validation. | When reference values need replacement, the controller must rewrite and emit YAML while preserving unrelated meaning. This requires explicit handling and tests for scalar types, aliases, merge keys and document boundaries. Policies declaring files still need a document per consuming chain. |

**Decision (2026-12-07):** retain `praxis://` references. Literal paths simplify
the controller but move mount-layout coupling and compatibility obligations to
users. Keep the rewrite contained in the Policy rendering module and enforce
semantic preservation with regression and fuzz tests. YAML re-emission is
limited to documents whose reference values need replacement; declaring files
alone does not trigger it. Data-plane URI resolution is outside the current
scope.

### Proxy-owned service-account token projections

The Proxy administrator decides which service account tokens are available.
Filter authors reference those tokens without choosing the workload's identity
or creating additional projections. Users create the ServiceAccount and its
RBAC bindings; Core references them without managing their lifecycle.

All projected tokens use the Proxy Pod's selected ServiceAccount in the Proxy's
namespace. Multiple declarations can request different audiences or lifetimes,
but they do not provide different identities. The projection list is an
auditable inventory of additional Core-managed projections: every entry is
mounted, even if no filter references it.
Filters share one process, so this is not filesystem isolation between filters.

#### Example: declare a token and use it in an inline filter

The [file-dependencies guide](../guides/file-dependencies.md#complete-controller-example)
contains the complete Namespace, ServiceAccount, Policy and Proxy manifest and
the commands used to inspect it. This abbreviated fragment shows only the
controller fields. The static response body is an ordinary string used to
exercise URI rewriting; it is not an authentication client.

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: praxis-caller
  namespace: gateway-system
---
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: inference
  namespace: gateway-system
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  serviceAccountName: praxis-caller

  serviceAccountTokens:
    - name: backend-auth
      expirationSeconds: 3600
      # audience omitted: use the API server's default audience.

  listeners:
    - name: http
      port: 8080
      filterChains: [inference]

  filterChains:
    - name: inference
      filters:
        - name: inline-token
          inlineFilter:
            type: static_response
            files:
              - name: token-file
                serviceAccountTokenRef:
                  name: backend-auth
            config:
              status: 200
              body: "praxis://files/token-file"
```

| Name | Meaning |
| --- | --- |
| `praxis-caller` | Existing ServiceAccount used by the Proxy Pods. |
| `backend-auth` | Token projection declared by the Proxy administrator. |
| `token-file` | Local alias used by this filter to obtain its mounted token path. |

Kubernetes issues and rotates the token. Core supplies a read-only file and
replaces the URI with its path; it never copies token contents into generated
configuration, status, events or logs.

A custom server CA can use an ordinary ConfigMap file reference alongside the
token. Core needs no NeMo-specific mounting logic. Existing tokens stored in
Secrets continue to use `secretRef`.

#### Referencing the token from a Policy

A Policy uses the same reference shape in its files list:

```yaml
# Policy spec fragment; the Policy document is omitted.
spec:
  files:
    - name: policy-token
      serviceAccountTokenRef:
        name: backend-auth
```

The Policy document uses `praxis://files/policy-token` in a supported file-valued
setting. A Policy contains a Policy Engine document, not an arbitrary inline
filter configuration.

`backend-auth` is resolved against each consuming Proxy, including when the
Policy is in another namespace. The Policy cannot select another ServiceAccount
or override the audience or lifetime. One Proxy can provide the declaration
while another reports it missing. This differs from Secret/ConfigMap references,
which resolve in the namespace of the resource declaring them.

#### API rules and defaults

- `serviceAccountName` must select an existing same-namespace account. It is
  required when the token inventory is non-empty, and otherwise optional.
- Declaration names are unique DNS labels, up to 63 characters. Each file alias
  selects exactly one Secret, ConfigMap or declared token.
- Audience is optional and non-empty when supplied. Omission uses the API
  server's default audience; the receiver must accept the chosen audience.
- Requested lifetime defaults to one hour. Kubernetes accepts 600 through
  4294967296 seconds; cluster policy determines the lifetime actually issued.
- Selecting a ServiceAccount preserves Kubernetes' normal automatic token
  mounting behaviour, including with an empty projection inventory. Core leaves
  the Pod's `automountServiceAccountToken` unset, respecting the selected
  ServiceAccount's setting. Named projections are additional mounts; the default
  Kubernetes mount is not part of this inventory.
- Tokens are shared across chains through named aliases. The bare
  `praxis://files` URI remains the chain's Secret/ConfigMap directory; a token-only
  files list cannot use it as a token directory.

#### Withdrawal while references remain

> **Removing a projection is not credential revocation.** During a stalled
> rollout, old Pods can continue using and renewing tokens without a rollout
> completion deadline. To stop those Pods retaining access, the administrator
> must terminate them and ensure the old template does not recreate them. The
> controller does not force termination. Kubernetes' default token mount and
> the ServiceAccount's permissions are unaffected by removing a named projection.

Follow the [operator runbook](../runbooks/withdraw-service-account-token.md)
for ownership checks, pausing the affected Deployment, removing its old owned
ReplicaSet, verifying that its Pods are not recreated and recovering from the
intervention.

Removing a declaration is an explicit action by the Proxy owner. The controller
updates the Deployment and starts a normal rolling update even if filters still
reference the token or another configuration edit cannot be published. Keeping
the last working configuration must not restore the removed projection.

Dependent filters remain configured with their expected file paths. Replacement
Pods do not receive the withdrawn projection. The runtime may fail affected
requests or fail to start; the controller does not omit filters, supply another
credential or suspend the Proxy.

Existing Pods can retain the token while a rollout is in progress or stalled.
The controller reports progress and failure; it does not force Pod termination.
The administrator can terminate Pods directly. Removing a projection does not
promise immediate credential invalidation or removal of Kubernetes' default
token mount. Only the named Core-managed projection is withdrawn.

#### Dependency failures and status

A missing ServiceAccount prevents normal publication and is retried when the
account becomes available. It does not block withdrawal. A missing token
declaration reports an unresolved reference but permits otherwise valid
configuration to be deployed with the expected file absent.

Proxy status identifies affected chains, filter entries, Policy identities and
local aliases. Long diagnostic lists include an explicit omitted count.
`ResolvedRefs` reports dependencies, `Programmed` reports configuration
publication and `Ready` reports desired workload readiness.

A Proxy may declare up to 64 tokens. Its compact reference summary contains
one entry for every current declaration:

```yaml
status:
  serviceAccountTokens:
    - name: backend-auth
      referenceStatus: Referenced
      referenceCount: 2
      observedGeneration: 7
    - name: unused-auth
      referenceStatus: Unreferenced
      referenceCount: 0
      observedGeneration: 7
```

The summary reports declared inline-filter and Policy file aliases, including
aliases unused in configuration; it does not establish runtime token use.
`Referenced` means at least one declaration points to the token. `Unreferenced`
requires complete inspection. When a Policy cannot be inspected and no
reference is known, report `Unknown`. Inspect file declarations independently
of rendering their documents, and refresh the summary when a referenced Policy
changes even if the Proxy generation is unchanged. Each entry identifies the
Proxy generation evaluated. Removed token declarations disappear from the
summary; remaining aliases naming them use existing `ResolvedRefs` diagnostics.

`referenceCount` is an optional exact count from the same declaration scan,
with no additional API reads. Count each alias declaration per consuming filter
entry; repeated Policy uses count separately, while repeated URI occurrences
do not. A complete scan reports zero for Unreferenced and a positive count for
Referenced. Omit the count when inspection is incomplete, including when a
known reference establishes Referenced but other Policies could not be read.
Unknown never carries a count. Bounded debug output does not limit the count.

Consumer details stay in bounded structured debug logs: projection, chain,
filter, alias and optional Policy identity. Logs identify incomplete discovery
and never include token contents. There is no public per-token consumer list.

`TokenProjectionsApplied` separately reports whether the Deployment template
matches the requested identity and projections. It does not confirm that tokens
have been issued, consumers have reloaded them or all old Pods have terminated.
A reusable Policy is not globally marked broken because one Proxy lacks its
requested projection.

The [token projection implementation plan](../planning/core-file-references-m2-plan.md) contains
the precise validation, path, revision, status and reconciliation contracts,
followed by 18 implementation tasks and their verification steps.

References: [Kubernetes token projections](https://kubernetes.io/docs/concepts/storage/projected-volumes/#serviceaccounttoken-projected-volumes)
and [ServiceAccounts for Pods](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/).

### Deliver sources across namespaces

Kubernetes volumes can only reference Secrets and ConfigMaps in the Pod's
namespace, so for a Policy source in another namespace the controller creates a
copy in the Proxy's namespace. Secrets remain Secrets, ConfigMaps remain
ConfigMaps, and sources already in the Proxy's namespace are mounted directly.

Each copy is owned by the Proxy that consumes it. Chains that need the same
source share one copy. Copy names are stable, built from the source kind,
namespace, name and consuming Proxy. A user-owned object already at that name
is never adopted or overwritten.

Each managed copy mirrors all data keys from its source Secret or ConfigMap,
regardless of reference key selections. Pod volumes still project only the
requested keys, or the whole source when `key` is omitted. Changing key
selections does not prune the copy; changes and deletions in the original
source continue to synchronize.

All source keys therefore exist in the Proxy's namespace, even when a Policy
selects only one.

Mounted paths retain the original source identity, regardless of the copy's
name. A data update passes through copy synchronization, Kubernetes projection
and the consumer's reload mechanism. Adding source keys updates the copy without
changing the Pod template.

Copies remain as long as the desired Deployment or existing workloads need them.
Deleting the Proxy cleans up its copies, and confirmed source deletion removes
them too, even while references remain. The lifecycle below covers updates and
cleanup in detail.

### Observing source changes

The controller watches source metadata and reads actual contents directly when
reconciling. Source creation, updates and deletion refresh the consuming
Proxies, including when a dependency is created after its reference. Sources
need no extra labels and are not modified. Missing-source retry remains a
fallback.

Same-namespace references simplify identifying consumers; they do not
automatically restrict which namespaces the controller watches. Cache wiring,
reference indexes and event handling are detailed in
[the source-watch task](../planning/core-file-references-m1-plan.md#task-1f--metadata-watches--late-source-retry).

### Status and runtime application

Use the existing status contract:

- `ResolvedRefs` reports whether required sources and selected keys resolve.
- `Programmed` and `publishedRevision` report successful publication of the
  desired configuration and workload resources, including required copies.
- `Ready` reports desired workload readiness. `servingReplicas` counts ready
  replicas reported by the Deployment.

None confirms that current file contents reached every Pod or were applied by
Praxis. Source contents can change without changing the Proxy's generation.
The controller reports dependency and publication failures it observes; this
version provides no runtime acknowledgement of file updates.

The controller resolves references and manages mounts independently of filter
type. Source-content changes alone do not trigger a rollout. Filters control
when they reread files; applying an update may require a configuration reload
or Pod restart.

### Mounts, file layout and file updates

A running Proxy Pod receives every file as a read-only mount. Content arrives
through separate volumes:

- **Native configuration** — the rendered Praxis config.
- **Rendered Policy documents** — one rendered copy per referenced Policy per
  consuming chain when it declares files, with its `praxis://files` URIs resolved
  to paths. Policies without files share a document across chains.
- **File sources** — the referenced Secrets and ConfigMaps themselves, mounted
  directly (a same-namespace source) or through a managed copy (a cross-namespace
  Policy source).
- **Service-account tokens** — each Proxy-declared token is projected by
  Kubernetes beneath `/var/run/praxis/service-account-tokens`, independently of
  chain-local Secret/ConfigMap sources. The projection inventory is Proxy-owned.

```mermaid
flowchart LR
    subgraph sources["Cluster objects"]
        cfg["Native configuration"]
        pol["Rendered Policy documents"]
        src["Secret / ConfigMap sources"]
    end

    token["Kubernetes-issued tokens"]

    subgraph pod["Proxy Pod (read-only mounts)"]
        m1["/etc/praxis/config"]
        m2["/etc/praxis/policies"]
        m3["/var/run/praxis/filter-chains/&lt;chain&gt;/files/..."]
        m4["/var/run/praxis/service-account-tokens/&lt;name&gt;/token"]
    end

    cfg --> m1
    pol --> m2
    src --> m3
    token --> m4

    m2 -. "document path points at" .-> m3
```

A rendered Policy document does not contain the file; it contains the path to the
file source mounted alongside it. The runtime reads the document, then follows
that path to the mounted source.

#### Mounted file layout

Each filter chain has its own file root. Sources sit under it keyed by their
original namespace and name, so two chains never share a layout:

```text
/etc/praxis/policies/
├── <namespace>_<policy-name>.yaml          # Policy without files
└── <chain>_<namespace>_<policy-name>.yaml  # Policy with files
/var/run/praxis/filter-chains/<chain>/files/
└── <namespace>/
    └── <source-name>/
        └── <key>
```

#### How updates are applied

Two kinds of change follow two different flows. The distinction is whether the
set of mounts changes — not whether the bytes change. Both flows apply to source
Secrets and ConfigMaps and to their managed copies.

```mermaid
flowchart TD
    start["A referenced source or configuration changes"] --> q{"Does the mount layout change?<br/>(a source added, removed, renamed,<br/>or different keys selected)"}

    q -- "No: content only" --> c1["Same mounts, same paths"]
    c1 --> c2["Source data or document text updated in place"]
    c2 --> c3["Kubernetes refreshes the projected files on existing Pods"]
    c3 --> c4["No rollout. The runtime applies the change<br/>on its next reload, if it rereads files"]

    q -- "Yes: layout change" --> r1["New configuration revision prepared<br/>(previous revision left intact)"]
    r1 --> r2["Pods rolled: new Pods mount the new layout,<br/>old Pods keep the old one until replaced"]
    r2 --> r3["Each Pod's documents always match the mounts it has"]
```

**Content-only changes** — rotating a credential, or editing a Policy document
that still fits its existing mounts — update in place with no rollout. Whether
the change takes effect immediately depends on whether the filter rereads its
files; the controller guarantees only that the updated content reaches the Pod.

**Layout changes** — adding, removing or renaming a source, or selecting
different keys, or adding/removing the policy-documents volume — produce a new
configuration revision and a rollout. This keeps every Pod's documents
consistent with the sources it actually mounts: a Pod is
never handed a document that points at a file it has not been given.

The six flows below cover these cases in detail, including failure, recovery and
cleanup.

#### 1. Create a Proxy

1. Resolve every required source and selected key.
2. Prepare managed copies, native configuration and rendered Policy files.
3. Create the Deployment with matching configuration and mounts.

If a dependency is missing, report it and retry when it becomes available.
Withhold Deployment creation until all required dependencies resolve.

**Reason:** a new Pod needs its files before Praxis starts. Supplying a missing
dependency should be enough to resume deployment without another Proxy edit.

#### 2. Update an existing source's contents

1. Keep the same source identity, paths and mount definitions.
2. Synchronize any cross-namespace copy, including confirmed key removals.
3. Kubernetes updates the directory projection asynchronously.
4. The consumer reads or reloads the contents through its supported mechanism.

Adding or removing keys in a whole-source mount is a content update. The
directory reference remains valid; the consumer handles requests for missing
files. If an explicitly selected key disappears, report an unresolved
dependency. Existing Pods may retain older projected data.

**Reason:** rotating a credential, or adding a key to a whole-source mount, needs
no volume change. Projection and runtime application are separate steps. A
filter that caches file contents may need a configuration reload or Pod restart
before changed contents take effect.

#### 3. Edit configuration without changing mounts

1. Resolve and validate the desired references.
2. If a source or selected key is missing, report it and retain the last
   published configuration and Pod template.
3. Otherwise, update the current native configuration and rendered Policy files
   for Praxis to reload.

Policy document content edits use this flow when their file requirements fit
the existing mounts and the set of generated document paths is unchanged.
Mounted source data remain live while an invalid edit is pending.

**Reason:** compatible edits can hot reload. An unresolved edit must not
partially replace a working configuration.

#### 4. Add, replace or change mounts

Use this flow when the rendered volume or mount definitions change: adding a
source, changing projected keys or paths, or switching between selected-key and
whole-source projection. Also use it when generated Policy document paths are
added, removed or renamed, even when the policy-documents volume is already
mounted. Source references already satisfied by existing mounts do not require
it unless they also change the generated document set.

A configuration revision contains the generated native configuration and
rendered Policy files for a mount layout.

1. Resolve the desired sources and prepare copies. If a dependency is
   unresolved, retain the previous configuration and mounts.
2. Prepare a new configuration revision. Leave the previous revision unchanged.
3. Update the Pod template to reference the new revision and required mounts.
4. Kubernetes replaces Pods through its normal Deployment rollout. Old Pods
   keep the previous generated configuration; new Pods receive the new
   configuration and mounts together.
5. Observe the rollout and retain objects still needed by the desired Deployment
   or existing workloads.

The startup command and container paths stay the same. For example,
`proxy-config-r1` and `proxy-config-r2` both expose
`/etc/praxis/config/config.yaml` in their respective Pods. Revisions group
generated configuration with mounts; Secret and ConfigMap source values remain
live.

If the rollout fails, report failure on the Proxy and keep reconciling the same
desired revision. Preserve objects still needed by workloads. This version has
no automatic rollback. Kubernetes owns Deployment status; availability depends
on rollout strategy and readiness checks.

**Reason:** updating a shared ConfigMap could make an old Pod reload paths
that only replacement Pods mount. Separate revisions keep each Pod's generated
configuration consistent with its mounts.

#### 5. Remove a reference from a Proxy or Policy

1. Validate the edit. If configuration still uses the removed reference name,
   report an error and retain the previous configuration.
2. Combine the remaining requirements within each chain. Keep projections
   needed by other references.
3. Apply the configuration update or rollout flow, as appropriate.
4. Remove generated configuration and copies only when no desired Deployment
   or existing workload needs them. Preserve user-owned sources.

**Reason:** removing a reference must not delete its source or break old Pods
that still need its files during a rollout.

#### 6. Delete a referenced source

1. Confirm source deletion and report the unresolved dependency on each
   consuming Proxy.
2. Delete its managed copies, even while references remain. Report temporary API
   read failures without deleting copies.
3. Keep the required reference in the desired mount plan. Do not hide the error
   by removing it, and do not force a Proxy shutdown or restart.
4. Keep reconciling. If the source returns, recreate the required copy and resume
   synchronization without another Proxy edit.

Report the original source kind, namespace and name, but never its contents.
Existing Pods may retain mounted data, while new Pods cannot start if a required
volume source is unavailable. If a credential file is missing, `credential_inject`
returns HTTP 503 for affected requests rather than crashing.

**Reason:** this version reports dependency loss and lets Kubernetes and the
consumer determine its runtime effect. Copy deletion follows the original
source's lifecycle; it does not guarantee immediate credential revocation.

### Configuration revision reuse and cleanup

Only mount-layout changes create a new configuration revision. Names are
deterministic for that layout, so retries reuse objects. Compatible
configuration edits hot reload through the current revision.

The controller uses normal Deployment reconciliation, with no revision queue,
serialized user edits or automatic rollback.

Retain generated configuration needed by the desired Deployment or existing
workloads, including Pods and ReplicaSets that need it to create Pods. Delete
unused controller-owned revisions and copies. A completed rollout normally
releases the old revision, but an abandoned revision can be collected during
another rollout if nothing needs it.

**Reason:** versioning prevents the configuration-versus-mount race; reuse and
cleanup prevent an indefinite history of unused objects. Revisions still needed
by workloads remain, so there is no fixed two-ConfigMap limit.

References: [Deployment rollout behaviour](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/#updating-a-deployment),
[versioned configuration during rollouts](https://kubernetes.io/docs/tutorials/configuration/updating-configuration-via-a-configmap/#update-configuration-via-an-immutable-configmap-that-is-mounted-as-a-volume)
and [Secret volume updates](https://kubernetes.io/docs/concepts/configuration/secret/#using-secrets-as-files-from-a-pod).

## Acceptance criteria

Unit tests, envtest integration tests and e2e tests must collectively validate
the six numbered scenarios in [Mounts, file layout and file updates](#mounts-file-layout-and-file-updates),
including their defined failure, recovery and cleanup behaviour. E2E tests must
verify file consumption and the stated update and rollout behaviour in a running
Proxy.

Detailed test cases, fixtures and test implementation belong in the individual
task breakdowns.

## Future considerations

[Kubernetes projected volumes](https://kubernetes.io/docs/concepts/storage/projected-volumes/)
could consolidate several sources into fewer mounts. This is an implementation
choice independent of the public API. Consolidation must preserve the documented
paths and update behaviour, including adding keys to a whole-source reference
without a Pod rollout.

Policy-owner grants or back-references could restrict which Proxies or namespaces
may consume a Policy and its dependencies. This is beyond this version's trust
in Proxy authors.

Filter metadata identifying file-valued fields could enable validation to reject
hard-coded paths. This would extend the discovery work proposed in
[Praxis #1594](https://github.com/praxis-proxy/praxis/issues/1594).

## Decision history

- **2026-12-08:** replace automatic source labelling with metadata-only source
  watches, reference indexes and direct content reads. Finalise Proxy-owned
  token declarations, consuming references,
  explicit-identity automatic-mount opt-in and normal rolling withdrawal.
  The token projection plan records the implementation contract and tasks.

- **2026-12-08:** keep user-facing behaviour and examples in this design;
  retain publication algorithms, cache wiring and token reconciliation details
  in the milestone implementation plans and tasks.

- **2026-12-08:** supersede the earlier automatic-mount opt-in decision (which
  would have had Core set `automountServiceAccountToken` based on inventory size;
  it was never implemented). Leave
  Pod automountServiceAccountToken unset and retain Kubernetes behaviour for
  every inventory size. The inventory and withdrawal concern additional named
  Core-managed projections, not Kubernetes' default mount.
