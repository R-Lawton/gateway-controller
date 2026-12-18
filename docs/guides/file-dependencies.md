# File dependencies for filters and Policies

Use `praxis://files/<name>` to give a filter or Policy access to a Kubernetes
ConfigMap, Secret or named ServiceAccount token. You declare the file and its
local alias; the controller mounts it read-only and supplies its path.

## Quickstart: allow or block requests with a ConfigMap

This example puts one setting in a ConfigMap and reads it from a Policy:
`allow_requests: true` allows a fixed HTTP response, and `false` blocks it.
You need a Kubernetes cluster with the controller installed, `kubectl` and
`curl`. See [Getting started](../getting-started.md) for cluster setup.

The example uses a dedicated `file-demo` namespace and a pinned Praxis image
that includes the Policy Engine. It needs no upstream server or certificates.

### 1. Create the configuration

Save this as `file-demo.yaml`:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: file-demo
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: request-settings
  namespace: file-demo
data:
  settings.yaml: |
    data:
      demo:
        allow_requests: true
---
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: file-demo
  namespace: file-demo
spec:
  files:
    - name: settings
      configMapRef:
        name: request-settings
        key: settings.yaml
  document: |
    engine_settings:
      dispatch: policy
    global:
      attribute_files:
        - "praxis://files/settings"
      authorization:
        pre_invocation:
          - "require(data.demo.allow_requests == true)"
---
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: file-demo
  namespace: file-demo
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  listeners:
    - name: http
      port: 8080
      filterChains: [demo]
  filterChains:
    - name: demo
      filters:
        - name: file-policy
          ref:
            group: praxis.io
            kind: Policy
            name: file-demo
        - name: response
          inlineFilter:
            type: static_response
            config:
              status: 200
              body: "Allowed by the file-backed policy"
```

`settings` is the Policy's local alias. `request-settings` is the ConfigMap,
and `settings.yaml` is the key containing the file. The Policy Engine loads
that file through
[`global.attribute_files`](https://github.com/praxis-proxy/policy/blob/main/docs/content/apl/attributes.md)
and checks its value on each request.

Apply the manifest and wait for the Proxy:

```bash
kubectl apply -f file-demo.yaml
kubectl -n file-demo wait --for=condition=Ready proxies.praxis.io/file-demo --timeout=120s
```

### 2. Send a request

In one terminal, forward a local port to the Proxy:

```bash
kubectl -n file-demo port-forward service/file-demo 18080:8080
```

Leave that command running. In another terminal:

```bash
curl -i http://localhost:18080/
```

Expect HTTP 200 and the body `Allowed by the file-backed policy`.

### 3. Change the file and check the result

In `file-demo.yaml`, change the ConfigMap's `allow_requests` value to `false`
and apply it again:

```bash
kubectl apply -f file-demo.yaml
```

The Policy Engine reads this attribute file at startup. First wait for
Kubernetes to project the update: repeat this command until the file shows
`allow_requests: false`:

```bash
kubectl -n file-demo exec deployment/file-demo -- /bin/cat /var/run/praxis/filter-chains/demo/files/file-demo/request-settings/settings.yaml
```

Then recreate the demo Pod to load the changed setting:

```bash
kubectl -n file-demo delete pod -l app.kubernetes.io/instance=file-demo
kubectl -n file-demo rollout status deployment/file-demo --timeout=120s
```

Stop the old port-forward command with Ctrl-C and run it again. Repeat the
`curl` request: expect HTTP 403.

ConfigMap changes may take time to reach the mounted file. The Policy Engine
reads this file at startup. If requests still return HTTP 200 after replacing
the Pod, wait until the replacement Pod's file shows `allow_requests: false`,
then replace it again. Stop the old port-forward command with Ctrl-C and run
it again before repeating the `curl` request.

Set `allow_requests` back to `true`, apply the manifest and repeat the Pod
replacement and port-forward steps to restore HTTP 200.

The token examples add references to an existing Proxy. You can edit the
Proxy section of `file-demo.yaml` or use your own Proxy, substituting its
namespace, name and filter chain. Keep its other required configuration and
apply the edited manifest. Use
[Check the configuration](#check-the-configuration) after making changes.

## ServiceAccount tokens

Choose a filter or Policy Engine component that supports a token file. You will
need its documented token-file setting and a receiver that accepts
Kubernetes-issued ServiceAccount tokens.
These steps configure the mounted file and its references; supply the
consumer's authentication settings from its own documentation.

### Complete controller example

The following manifest is a complete controller example. It creates the
namespace, selected ServiceAccount, token-only Policy and Proxy. The static
response body contains the `praxis://files` URI only to exercise controller
rewriting; it is not an authentication client. Inspect the Deployment,
three read-only token mounts and rewritten ConfigMaps with the commands below.

Save it as `file-dependencies-example.yaml`:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: file-deps-example
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: runtime
  namespace: file-deps-example
---
apiVersion: praxis.io/v1alpha1
kind: Policy
metadata:
  name: token-policy
  namespace: file-deps-example
spec:
  files:
    - name: policy-token
      serviceAccountTokenRef:
        name: backend-auth
  document: |
    engine_settings:
      dispatch: policy
    routes:
      - llm: praxis://files/policy-token
        authorization:
          pre_invocation:
            - require(meta.method == 'GET')
---
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: token-example
  namespace: file-deps-example
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  serviceAccountName: runtime
  serviceAccountTokens:
    - name: backend-auth
      audience: backend.example.com
      expirationSeconds: 1800
    - name: default-audience
    - name: unused-auth
      audience: unused.example.com
  listeners:
    - name: http
      port: 8080
      filterChains: [main]
  filterChains:
    - name: main
      filters:
        - name: token-policy
          ref:
            group: praxis.io
            kind: Policy
            name: token-policy
        - name: inline-token
          inlineFilter:
            type: static_response
            files:
              - name: inline-token
                serviceAccountTokenRef:
                  name: backend-auth
            config:
              status: 200
              body: "praxis://files/inline-token"
```

Apply and inspect it:

```bash
kubectl apply -f file-dependencies-example.yaml
kubectl -n file-deps-example get proxy,policy,serviceaccount
kubectl -n file-deps-example rollout status deployment/token-example --timeout=180s
kubectl -n file-deps-example get proxy token-example -o yaml
kubectl -n file-deps-example get deployment token-example -o yaml
kubectl -n file-deps-example get configmaps -o yaml
```

The Proxy status should report `Accepted=True`, `ResolvedRefs=True`,
`Programmed=True/ConfigPublished`, `Ready=True/DeploymentReady` and
`TokenProjectionsApplied=True/Applied`. The Deployment should select
`serviceAccountName: runtime` and contain read-only mounts beneath
`/var/run/praxis/service-account-tokens/` for all three declarations. The
`backend-auth` projection has audience `backend.example.com` and lifetime
`1800`; `default-audience` omits `audience` and uses the API server's default;
`unused-auth` is still mounted because declarations are an inventory, not a
reference-driven list. The native and Policy ConfigMaps should contain the
absolute `backend-auth` path and no `praxis://files/...` URI.

A token-only Policy can be in another namespace. Set the Policy's namespace to
`file-deps-policy`, keep its `serviceAccountTokenRef` unchanged, and set the
Proxy filter reference's `namespace` to that Policy namespace. The token still
resolves against the consuming Proxy's `file-deps-example` inventory. A Policy in
another namespace cannot declare Secret or ConfigMap files for this Proxy.
Create that namespace with `kubectl create namespace file-deps-policy` before
applying the moved Policy, and apply the updated Proxy reference afterwards.

The selected ServiceAccount is created and managed separately from the Proxy.
Its RBAC bindings, receiver authentication settings and token validation are
also separate. The controller creates neither accounts nor bindings. With an
empty token inventory, `serviceAccountName` remains optional and Kubernetes'
automatic mount follows the selected account. An account with
`automountServiceAccountToken: false` suppresses that default mount while
explicit named projections remain additional mounts.

Remove the temporary example with:

```bash
kubectl delete namespace file-deps-example
kubectl delete namespace file-deps-policy --ignore-not-found
```

### Select the account and declare the token

Create an account in the Proxy's namespace, or use an existing one. Save this
as `service-account.yaml`:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: praxis-caller
  namespace: file-demo
```

```bash
kubectl apply -f service-account.yaml
```

Add these fields to the existing Proxy's `spec`, keeping its image, listeners
and filter chains:

```yaml
serviceAccountName: praxis-caller
serviceAccountTokens:
  - name: backend-auth
    audience: backend.example.com
    expirationSeconds: 3600
```

Replace the audience with one accepted by your receiver. Configure the receiver
to validate Kubernetes-issued tokens and authorise this ServiceAccount; a
projection does not configure the receiver or grant permissions. Manage any
required RBAC bindings separately. The controller does not create accounts,
bindings or token Secrets.

All declarations use the selected account in the Proxy's namespace. Each is
mounted even when unused. The requested lifetime defaults to 3600 seconds;
accepted requests range from 600 to 4294967296 seconds, and cluster configuration
determines the issued lifetime. Omit `audience` to use the API server's default
audience. A non-empty token inventory requires `serviceAccountName`.

### Reference it from an inline filter

Add this entry to the existing filter's `inlineFilter.files`:

```yaml
- name: backend-token
  serviceAccountTokenRef:
    name: backend-auth
```

In that filter's `inlineFilter.config`, set its documented token-file option to
`praxis://files/backend-token`. Keep the filter's other required settings,
including routing and receiver TLS trust.

`backend-token` is the filter's local alias; `backend-auth` is the Proxy's
projection declaration. Core rewrites the URI to:

```text
/var/run/praxis/service-account-tokens/backend-auth/token
```

The same declaration provides the same path across filter chains. The token is
mounted read-only.

### Reference it from a Policy

Add this alias to an existing Policy's `spec.files`:

```yaml
- name: policy-token
  serviceAccountTokenRef:
    name: backend-auth
```

In that Policy's `spec.document`, use `praxis://files/policy-token` in a
token-file setting documented by the component configured in the Policy
Engine document. The URI resolves to the same token path above. Apply your
edited Policy manifest before applying the Proxy that references it.

Reference the Policy from the Proxy's chain as usual:

```yaml
- name: token-policy
  ref:
    group: praxis.io
    kind: Policy
    name: file-demo
    # Set namespace if the Policy is outside the Proxy's namespace.
```

Each consuming Proxy must declare `backend-auth` independently. The Policy
cannot add projections, select another account or override audience or lifetime.
A token-only Policy can be in another namespace: token references always resolve
against the consuming Proxy. A cross-namespace Policy declaring any Secret or
ConfigMap files remains blocked, including unused declarations.

### Missing declarations and account changes

A missing token declaration sets the consuming Proxy's `ResolvedRefs=False` and
identifies the affected chain, filter, local alias and Policy where applicable.
An otherwise valid configuration still publishes with the expected token path,
but no corresponding projection is created. The consumer may fail to start or
serve requests. Add the declaration to the Proxy to recover. This is separate
from a missing/unreadable ServiceAccount, missing Secret/ConfigMap source or key,
or a render error, which blocks publication. An omission on one Proxy does not
make the shared Policy globally invalid.

The Proxy is rechecked automatically when its selected ServiceAccount is
created, changed, deleted or recreated. Account label/annotation edits do not
themselves trigger a rollout. Named projections are additional mounts;
Kubernetes' default token mount still follows the ServiceAccount's automatic
mounting setting.

### Withdrawal limits

> **Removing a declaration does not revoke credentials.** A stalled rollout can
> leave old Pods using and renewing the projected token. The administrator must
> terminate the affected old Pods and prevent their old ReplicaSet from
> recreating them when access must stop. The controller does not force
> termination. Kubernetes' default token mount and the ServiceAccount's
> permissions remain independent.
> Progress deadline failure does not impose a deadline for old Pod termination.

Removing a declaration while leaving aliases is accepted and retains their
expected paths. The controller removes the named projection from its owned
Deployment template even when unrelated configuration errors block publication.
Withdrawal read or patch failures are retried.

When old Pods must stop retaining a withdrawn projection, follow the
[stalled token withdrawal runbook](../runbooks/withdraw-service-account-token.md).
It covers identifying the owned ReplicaSets and Pods, terminating the affected
workload and recovering while keeping the projection withdrawn.

## Inline Secret example: upstream client certificates

Use the native
[`load_balancer` filter](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/load_balancer.md)
with a client certificate and private key accepted by your upstream. You need
the controller, `kubectl`, the `file-demo` namespace from the quickstart, local
PEM files `client.crt` and `client.key`, and a reachable TLS upstream that
trusts that client certificate. Its server certificate must be trusted by the
runtime and match its hostname. `api.example.com` below is a placeholder: replace
both occurrences with your upstream hostname and adjust the port if needed.
This configures file references; it does not demonstrate authentication without
those prerequisites. The linked native filter documentation describes current
source; compatibility with this particular image digest has not been verified.

Create the Secret in `file-demo` without printing its contents:

```bash
kubectl -n file-demo create secret tls upstream-client \
  --cert=./client.crt --key=./client.key
```

Save the following as `inline-secret-proxy.yaml`. It creates a separate Proxy
named `inline-secret` and uses the same pinned image as the quickstart:

```yaml
apiVersion: praxis.io/v1alpha1
kind: Proxy
metadata:
  name: inline-secret
  namespace: file-demo
spec:
  image: ghcr.io/praxis-proxy/praxis@sha256:02a5e7f8b7999516e5311cb80deb40b43dd30ef98e0a1a8c92d6d6fdd15ace2b
  listeners:
    - name: http
      port: 8080
      filterChains: [demo]
  filterChains:
    - name: demo
      filters:
        - name: route
          inlineFilter:
            type: router
            config:
              routes:
                - path_prefix: /
                  cluster: backend
        - name: backend
          inlineFilter:
            type: load_balancer
            files:
              - name: client-cert
                secretRef:
                  name: upstream-client
                  key: tls.crt
              - name: client-key
                secretRef:
                  name: upstream-client
                  key: tls.key
            config:
              clusters:
                - name: backend
                  endpoints: ["api.example.com:443"]
                  tls:
                    sni: api.example.com
                    verify: true
                    client_cert:
                      cert_path: "praxis://files/client-cert"
                      key_path: "praxis://files/client-key"
```

The [router](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/router.md)
selects `backend`. `client-cert` and `client-key` are local aliases;
`upstream-client` and its keys identify the Secret. Apply and inspect it:

```bash
kubectl apply -f inline-secret-proxy.yaml
kubectl -n file-demo get proxies.praxis.io inline-secret -o yaml
kubectl -n file-demo wait --for=create deployment/inline-secret --timeout=120s
kubectl -n file-demo rollout status deployment/inline-secret --timeout=120s
```

Check conditions as described below. Once the upstream and trust are configured,
test requests against it separately; a ready Deployment does not prove mTLS.

## Check the configuration

After applying your Proxy manifest, inspect its conditions. The command below
targets the quickstart's `file-demo` Proxy; use `inline-secret` for the inline
Secret example:

```bash
kubectl -n file-demo get proxies.praxis.io file-demo -o yaml
```

For the current `metadata.generation`, check each condition's
`observedGeneration` and message:

- `Accepted=True` means controller validation and configuration rendering succeeded.
- `ResolvedRefs=True` means its dependencies resolved.
- `Programmed=True` with reason `ConfigPublished` means configuration was published.
- `Ready=True` with reason `DeploymentReady` means the Deployment is ready.

These conditions do not establish that a runtime consumed or reloaded a file.
A missing token declaration can leave `Programmed=True` alongside
`ResolvedRefs=False`; correct the declaration before proceeding.

For token references, also inspect the Deployment:

```bash
kubectl -n file-demo get deployment file-demo -o yaml
kubectl -n file-demo rollout status deployment/file-demo --timeout=120s
```

Check that `spec.template.spec.serviceAccountName` is `praxis-caller`, that the
projected token has the requested audience and lifetime, and that the container
has a read-only mount at `/var/run/praxis/service-account-tokens/backend-auth`.
Successful conditions and rollout confirm configuration and workload updates.

## Reference rules

| Declaration or URI | Result |
| --- | --- |
| `configMapRef` with `name` and `key` | Mount that ConfigMap entry as a file. |
| `secretRef` with `name` and `key` | Mount that Secret entry as a file; use this for credentials and private keys. |
| Either source with `key` omitted | Mount the whole source; `praxis://files/<name>` resolves to its directory. |
| `serviceAccountTokenRef` with `name` | Resolve to a named token file from the consuming Proxy's inventory. No `key`, namespace or token-parameter overrides. |
| `praxis://files` | Resolve to the consuming chain's Secret/ConfigMap file root, provided this filter or Policy's own `files` list declares a Secret or ConfigMap. A sibling filter's list or token-only list does not qualify. |

Keep Secret/ConfigMap sources in the declaring Proxy's or Policy's namespace.
A Policy declaring either source kind must also be in the Proxy's namespace;
token-only Policies can cross namespaces. Set exactly one of `secretRef`,
`configMapRef` or `serviceAccountTokenRef` per reference. Alias names such as
`api-keys` are DNS labels (up to 63 characters), unique within each filter's
or Policy's `files` list. Projection declaration
names are also unique DNS labels. Group related source files in shared Secrets
or ConfigMaps to reduce mounts.

For the inline example, `praxis://files/client-cert` resolves to
`/var/run/praxis/filter-chains/demo/files/file-demo/upstream-client/tls.crt`.
Omitting `key` would resolve the alias to the directory
`/var/run/praxis/filter-chains/demo/files/file-demo/upstream-client`.
Bare `praxis://files` resolves to `/var/run/praxis/filter-chains/demo/files`.
In general the source path is
`/var/run/praxis/filter-chains/<chain>/files/<namespace>/<source>[/<key>]`.

URIs must occupy an entire string value. Appending `/key` or embedding a URI
inside a larger string is not supported; select the key in the declaration.
Malformed URIs and undeclared aliases fail rendering.
Source file contents are never scanned or rewritten. Policy documents without
reference values are published byte-for-byte after validation.

## Updates and troubleshooting

- Source data updates reach mounts asynchronously. Content-only updates do not
  roll Pods; the consuming filter must reread or reload the file. Attribute
  files are loaded at startup, so replace the Pod as shown above to apply changes.
- Changes to the mount layout or generated Policy document paths trigger a
  rollout. Policy document edits that preserve those paths and mounts update
  in place.
- Missing sources or required keys report `ResolvedRefs=False` with reason
  `UnresolvedRefs` and retain the previous publication. Correct the
  dependency; source creation, key updates, deletion and recreation trigger
  rechecks for affected inline and Policy consumers. Unresolved references
  also retry every 30 seconds. Source metadata edits recheck dependencies
  without changing the Pod template. Missing token declarations
  also report `ResolvedRefs=False`, but allow otherwise valid publication as
  described under [Missing declarations and account changes](#missing-declarations-and-account-changes).
  SecretEnv-only event routing is unchanged; unresolved references retain the
  polling fallback.
- Generated Policy documents have a combined limit of 1 MiB per Proxy, including
  separate copies for consuming chains. The native configuration has its own
  1 MiB limit. Oversize reports `Programmed=False` with reason
  `ConfigMapSizeLimitExceeded`; the previous publication is retained.

See the [file dependency design](../design/core-file-dependencies.md) for mount
layout and rollout details.

## Clean up the demo

When you have finished with the demo, remove its namespace and resources:

```bash
kubectl delete namespace file-demo
```
