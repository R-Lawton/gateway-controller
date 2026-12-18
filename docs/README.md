# Praxis Gateway Controller Documentation

The controller for the core Praxis control plane API (`praxis.io/v1alpha1`):
it translates Proxy and Policy resources into the ConfigMap, Deployment and
Service the Praxis gateway runtime needs.

## User documentation

| Document | Contents |
|---|---|
| [Getting started](getting-started.md) | From a kind cluster to serving traffic; the status progression a converging Proxy goes through. |
| [API reference](api-reference.md) | Proxy and Policy fields, defaults, constraints; the admission-vs-controller validation split; immutability rules; generated resources. |
| [Status reference](status-reference.md) | Every condition type and reason the controllers write, the status fields, and what status deliberately does not claim. |
| [Operations](operations.md) | The reload/rollout/scale matrix, rollback semantics, unresolved-reference polling, RBAC footprint, security posture, known limitations. |
| [File dependencies guide](guides/file-dependencies.md) | ConfigMap walkthrough with HTTP results, ServiceAccount token references, and a TLS client-certificate reference. |
| [Stalled token withdrawal runbook](runbooks/withdraw-service-account-token.md) | Identify and stop old token-bearing Pods, prevent recreation and recover while keeping the projection withdrawn. |
| [Listener TLS guide](guides/listener-tls.md) | Referencing a certificate Secret on a listener, and what happens on rotation: the update path, the propagation delay, and why no pods roll. |
| [Ollama model routing guide](guides/ollama-model-routing.md) | Two CPU-only Ollama backends behind a Proxy, with Secret-backed API keys, finance-only model access and streaming requests. |
| [Observability guide](guides/observability.md) | Metrics, logging and tracing through the Proxy spec: the two admin listeners, module log levels, per-filter timing, and OTLP export — with what rolls and what hot-reloads. |
| [Deploying an AI Gateway](guides/deploying-an-ai-gateway.md) | The `aigateway.praxis.io` layer: declaring a Tenant and an AIGateway, what the controller provisions, reading `Ready`, and the failure reasons. |

## Other documentation

- [Design docs](design/) — the full AI Gateway layer (`aigateway.praxis.io`)
  design and forward-looking core API proposals. Design docs describe intent
  and proposals; the documents above describe shipped behavior.
- [Test structure](../test/README.md) — what the integration and e2e suites
  prove, and where a new test belongs.
- [CONTRIBUTING](../CONTRIBUTING.md) — pull request gates and conventions.

Most of these documents cover the core `praxis.io/v1alpha1` API. The AI
Gateway layer (`aigateway.praxis.io`: Tenant, AIGateway) is developed in the
same repository; start with
[Deploying an AI Gateway](guides/deploying-an-ai-gateway.md), and see
[design/](design/) for the parts of that layer still to come.
