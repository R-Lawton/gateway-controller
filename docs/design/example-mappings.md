# Existing filter examples

These examples map every filter listed in [issue #93](https://github.com/praxis-proxy/gateway-controller/issues/93)
to the [Core API file model](core-file-dependencies.md). Same-namespace Secret
and ConfigMap references and Proxy-owned projected service-account tokens are
implemented. Cross-namespace Secret/ConfigMap delivery is planned for M3. See
the [milestone plans](../planning/core-file-references-plan.md) for
implementation status.

The YAML shows filter configuration fragments, not complete Proxy manifests.
Surrounding routing, protocol filters, listeners and runtime feature selection
are omitted. Unless stated otherwise, the Proxy and source objects are in
`grid-demo`, and the consuming chain is `inference`. The named Secrets and
ConfigMaps must already exist with the specified keys and valid contents.

The controller resolves references while rendering native configuration. Only
the resolved paths reach Praxis; `files` declarations do not. Source contents
remain unchanged. The default file layout is:

```text
/var/run/praxis/filter-chains/inference/files/<source-namespace>/<source-name>/<key>
```

| Filter | Native file fields | Proposed representation |
| --- | --- | --- |
| [policy](#policy) | `config_path` | Render a referenced Policy document; resolve its own file references. |
| [intelligent_route](#intelligent_route) | `overlay_file` | ConfigMap key. |
| [credential_inject](#credential_inject) | `credentials[].file`, `projected_credential_mount_base` | Selected Secret keys or whole Secrets beneath the chain root. |
| [gcp_adc](#gcp_adc) | `credentials_file`; `GOOGLE_APPLICATION_CREDENTIALS` in ADC mode | Secret key with `source: key_file`; see the environment-variable limitation below. |
| [external_metering](#external_metering) | `internal_auth_token.file` | Secret key. |
| [openai_web_search_dispatch](#openai_web_search_dispatch) | `api_key.file` | Secret key. |
| [anthropic_web_search](#anthropic_web_search) | `api_key.file` | Secret key. |
| [ai_guardrails](#ai_guardrails) | `provider.token_file`, `provider.tls.ca_file` | Secret token and ConfigMap CA bundle; named service-account token references planned in M2. |
| [load_balancer](#load_balancer) | `clusters[].tls.ca.ca_path`, `clusters[].tls.client_cert.cert_path`, `clusters[].tls.client_cert.key_path` | ConfigMap CA bundle and Secret certificate/key. |
| [tcp_load_balancer](#tcp_load_balancer) | Same cluster TLS fields as `load_balancer`. | Same file references, in a TCP pipeline. |
| [endpoint_selector](#endpoint_selector) | `tls.ca.ca_path`, `tls.client_cert.cert_path`, `tls.client_cert.key_path` | Same sources, with TLS configured directly on the filter. |

## policy

Declare the policy document through a Core `Policy`. Its `spec.files` entries
resolve in the Policy's namespace, even when a Proxy in another namespace uses
it. This example also shows a Secret-backed file consumed inside the document.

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

Use the Policy in a Proxy's `spec.filterChains[].filters` list:

```yaml
name: gateway-auth
ref:
  group: praxis.io
  kind: Policy
  namespace: security
  name: gateway-auth
```

The controller renders the native filter as:

```yaml
filter: policy
config_path: /var/run/praxis/filter-chains/inference/policies/security/gateway-auth.yaml
```

Inside the rendered document, the provider path becomes
`/var/run/praxis/filter-chains/inference/files/security/consumer-keys/keys.yaml`.
The stored Policy document retains its URI. Cross-namespace delivery copies all
data keys from `security/consumer-keys` into a Secret in the Proxy's namespace.
The Pod projects only `keys.yaml`, while the path preserves `security`.

Native reference: [policy](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/security/policy.md).

## intelligent_route

Supply the routing overlay as a ConfigMap key. The controller mounts the JSON
unchanged and replaces `overlay_file` with its path.

```yaml
inlineFilter:
  type: intelligent_route
  files:
    - name: routing-overlay
      configMapRef:
        name: routing-overlay
        key: overlay.json
  config:
    model_header: X-Model
    overlay_file: "praxis://files/routing-overlay"
    clusters: [granite-local]
    reload:
      enabled: true
      debounce_ms: 500
```

The resolved `overlay_file` is
`/var/run/praxis/filter-chains/inference/files/grid-demo/routing-overlay/overlay.json`.
The surrounding pipeline must declare the selected clusters and provide the
model header. Credential sources selected by the overlay must be declared
separately, as shown below; overlay references do not mount Secrets themselves.

Native reference: [intelligent_route](https://github.com/praxis-proxy/ai/blob/main/docs/filters/intelligent_route.md).

## credential_inject

### Configured credential file

Use a selected key when the credential is known in advance. The runtime's
`credentials` entry identifies the original Secret and key; `granite-token` is
only the Core file reference name.

```yaml
inlineFilter:
  type: credential_inject
  files:
    - name: granite-token
      secretRef:
        name: granite-provider
        key: token
  config:
    credentials:
      - name: granite-provider
        namespace: grid-demo
        key: token
        strategy: bearer_token
        file: "praxis://files/granite-token"
```

The resolved file is
`/var/run/praxis/filter-chains/inference/files/grid-demo/granite-provider/token`.
A preceding routing filter must select that same credential identity.

### Credentials selected at request time

Omit `key` to mount whole Secrets, including future keys. The runtime locates
the selected credential beneath the chain root without a startup table entry.

```yaml
inlineFilter:
  type: credential_inject
  files:
    - name: granite-credentials
      secretRef:
        name: granite-provider
    - name: other-credentials
      secretRef:
        name: another-provider
  config:
    credentials: []
    projected_credential_mount_base: "praxis://files"
```

The root resolves to `/var/run/praxis/filter-chains/inference/files`. A selected
reference to namespace `grid-demo`, Secret `granite-provider`, key `two` resolves
to `grid-demo/granite-provider/two` beneath it. Declaring `another-provider`
also makes its keys available beneath `grid-demo/another-provider`.

For a single source's directory, `praxis://files/granite-credentials` would
resolve to `.../files/grid-demo/granite-provider`. This runtime field needs the
chain root because it appends the namespace and Secret name itself.

Native references: [credential_inject](https://github.com/praxis-proxy/ai/blob/main/docs/filters/credential_inject.md),
[projected credential pipeline](https://github.com/praxis-proxy/ai/blob/main/examples/configs/intelligent-route-projected-credentials.yaml).

## gcp_adc

Use the explicit `key_file` source to supply a service-account JSON document
through a Secret.

```yaml
inlineFilter:
  type: gcp_adc
  files:
    - name: gcp-credentials
      secretRef:
        name: gcp-service-account
        key: credentials.json
  config:
    source: key_file
    credentials_file: "praxis://files/gcp-credentials"
    scope: https://www.googleapis.com/auth/cloud-platform
    clusters: [vertex]
```

The resolved file is
`/var/run/praxis/filter-chains/inference/files/grid-demo/gcp-service-account/credentials.json`.
The filter must follow cluster selection for `clusters` to restrict injection.

The issue also lists `GOOGLE_APPLICATION_CREDENTIALS` with `source: adc`.
That path comes from an environment variable, not filter configuration. The
proposal does not rewrite environment values or source contents, so it provides
no URI mapping for that form. Use `source: key_file` for this file model;
`credentials_file` is rejected by the runtime with `source: adc`.

Native reference: [gcp_adc](https://github.com/praxis-proxy/ai/blob/main/docs/filters/gcp_adc.md).

## external_metering

Supply the metering service's internal bearer token through a Secret key.

```yaml
inlineFilter:
  type: external_metering
  files:
    - name: metering-auth
      secretRef:
        name: metering-provider
        key: token
  config:
    metering_url: https://metering.example.com
    internal_auth_token:
      file: "praxis://files/metering-auth"
```

The native `internal_auth_token.file` becomes
`/var/run/praxis/filter-chains/inference/files/grid-demo/metering-provider/token`.

Native reference: [external_metering](https://github.com/praxis-proxy/ai/blob/main/docs/filters/external_metering.md).

## openai_web_search_dispatch

Supply the search provider's API key through a Secret key.

```yaml
inlineFilter:
  type: openai_web_search_dispatch
  files:
    - name: search-api-key
      secretRef:
        name: search-provider
        key: api-key
  config:
    provider: brave
    api_key:
      file: "praxis://files/search-api-key"
```

The native `api_key.file` becomes
`/var/run/praxis/filter-chains/inference/files/grid-demo/search-provider/api-key`.

Native reference: [openai_web_search_dispatch](https://github.com/praxis-proxy/ai/blob/main/docs/filters/openai_web_search_dispatch.md).

## anthropic_web_search

The Anthropic filter uses the same file-backed provider credential structure.

```yaml
inlineFilter:
  type: anthropic_web_search
  files:
    - name: search-api-key
      secretRef:
        name: search-provider
        key: api-key
  config:
    provider: brave
    api_key:
      file: "praxis://files/search-api-key"
```

Its native `api_key.file` resolves to the same source path as the OpenAI example.
If both filters are in one chain, they share the projection. Their reference
names are local to their respective configurations.

Native reference: [anthropic_web_search](https://github.com/praxis-proxy/ai/blob/main/docs/filters/anthropic_web_search.md).

## ai_guardrails

Supply a NeMo bearer token through a Secret and its server CA bundle through a
ConfigMap. This example uses a token already supplied in a Secret.

Projected service-account tokens are also available through the M2
[Proxy-owned token extension](core-file-dependencies.md#proxy-owned-service-account-token-projections).
Proxy identity selection, token declarations and workload mount publication
are implemented, together with account resolution, inline/Policy token aliases,
withdrawal handling and status. Real-Pod projection and lifecycle checks are
verified in the [M2 plan](../planning/core-file-references-m2-plan.md).
Withdrawal uses normal rolling updates even when consumers still reference a
removed declaration; removing a mount does not revoke credentials. The
operator procedure for a stalled withdrawal is in the
[withdrawal runbook](../runbooks/withdraw-service-account-token.md).

```yaml
inlineFilter:
  type: ai_guardrails
  files:
    - name: nemo-token
      secretRef:
        name: nemo-credentials
        key: token
    - name: nemo-ca
      configMapRef:
        name: nemo-trust
        key: ca.crt
  config:
    provider:
      type: nemo
      endpoint: https://nemo.example.com/v1/checks
      token_file: "praxis://files/nemo-token"
      tls:
        ca_file: "praxis://files/nemo-ca"
    phase:
      request: true
      response: false
```

The token path ends in `grid-demo/nemo-credentials/token`; the CA path ends in
`grid-demo/nemo-trust/ca.crt`, both beneath the chain's `files` root.

Native reference: [ai_guardrails](https://github.com/praxis-proxy/ai/blob/main/docs/filters/ai_guardrails.md).

## load_balancer

Use a ConfigMap for the upstream CA bundle and two keys from one Secret for
the client certificate and private key. The controller projects both Secret
keys together; the references resolve to separate files.

```yaml
inlineFilter:
  type: load_balancer
  files:
    - name: upstream-ca
      configMapRef:
        name: upstream-trust
        key: ca.crt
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
        endpoints: ["backend.example.com:443"]
        tls:
          sni: backend.example.com
          ca:
            ca_path: "praxis://files/upstream-ca"
          client_cert:
            cert_path: "praxis://files/client-cert"
            key_path: "praxis://files/client-key"
```

The native paths beneath the chain's `files` root are
`grid-demo/upstream-trust/ca.crt`, `grid-demo/upstream-client/tls.crt` and
`grid-demo/upstream-client/tls.key`.

Native reference: [load_balancer](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/load_balancer.md).

## tcp_load_balancer

The TCP filter uses the same cluster TLS structure. This fragment demonstrates
file mapping; it does not add TCP listener support to the Core API.

```yaml
inlineFilter:
  type: tcp_load_balancer
  files:
    - name: upstream-ca
      configMapRef:
        name: upstream-trust
        key: ca.crt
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
      - name: tcp-backend
        endpoints: ["tcp.example.com:443"]
        tls:
          sni: tcp.example.com
          ca:
            ca_path: "praxis://files/upstream-ca"
          client_cert:
            cert_path: "praxis://files/client-cert"
            key_path: "praxis://files/client-key"
```

The three resolved file paths are the same as in the HTTP load-balancer
example; only the filter type and upstream configuration differ.

Native reference: [tcp_load_balancer](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/tcp/traffic_management/tcp_load_balancer.md).

## endpoint_selector

This filter configures TLS directly under `config.tls`, rather than inside a
cluster. The source declarations and resolved files are otherwise identical.

```yaml
inlineFilter:
  type: endpoint_selector
  files:
    - name: upstream-ca
      configMapRef:
        name: upstream-trust
        key: ca.crt
    - name: client-cert
      secretRef:
        name: upstream-client
        key: tls.crt
    - name: client-key
      secretRef:
        name: upstream-client
        key: tls.key
  config:
    source_header: x-gateway-destination-endpoint
    required: true
    tls:
      sni: backend.example.com
      ca:
        ca_path: "praxis://files/upstream-ca"
      client_cert:
        cert_path: "praxis://files/client-cert"
        key_path: "praxis://files/client-key"
```

The endpoint must be supplied by a trusted mutation source, as required by the
native filter. Changing how TLS files are supplied does not change that rule.

Native reference: [endpoint_selector](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/traffic_management/endpoint_selector.md).

## Updates and status

These mappings describe file placement, not a uniform reload guarantee. Apply
the proposal's [update flows](core-file-dependencies.md#how-updates-are-applied)
and [status limits](core-file-dependencies.md#status-and-runtime-application).
The proposal's acceptance scenarios verify consumption and updates using the
e2e runtime image. These examples do not define a filter support list.
