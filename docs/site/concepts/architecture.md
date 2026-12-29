# Architecture and ownership

The Tsuga operator has two independent responsibilities. It synchronizes Dashboard, Monitor, and SLO custom resources with the Tsuga API, and it translates collection resources into objects understood by the OpenTelemetry Operator.

## Control flow

```text
Your manifests / GitOps
        │
        ▼
Kubernetes API ──► Tsuga operator
                       │
                       ├─ Dashboard / Monitor / SLO ──► Tsuga management API
                       │
                       └─ TsugaCollectorConfig / TsugaMonitoring / TsugaPostgresMonitoring / TsugaMySQLMonitoring
                                      │
                                      ▼
                          OpenTelemetry custom resources
                                      │
                                      ▼
                          OpenTelemetry Operator
                                      │
                                      ▼
                       Collector pods / injected applications
```

The Tsuga operator does not run collectors itself. The upstream OpenTelemetry Operator creates collector workloads and injects instrumentation when eligible application pods are created.

## Data flow

| Component | Deployment shape | Role |
| --- | --- | --- |
| `tsuga-agent` | DaemonSet | Host and kubelet metrics, pod logs, OTLP receiver for applications |
| `tsuga-gateway` | Deployment | Cluster metrics, Kubernetes objects and Warning events |
| `tsuga-scraper` | StatefulSet, optional | Prometheus annotation scraping |
| `tsuga-scraper-ta` | TargetAllocator, optional | Distribute scrape targets across scraper replicas |
| `tsuga-profiler` | DaemonSet, optional | eBPF CPU profiles from every process on the node |
| `<name>-pg` | Deployment, optional | PostgreSQL metrics forwarded to the agent over OTLP/gRPC port 4317 |
| `<name>-mysql` | Deployment, optional | MySQL metrics forwarded to the agent over OTLP/gRPC port 4317 |

The agent, gateway, scraper, and profiler each export to the configured Tsuga OTLP endpoint. The gateway is a cluster-data collector, not an intermediate hop for all agent traffic. Auto-instrumented applications export to the agent's cluster Service on port 4318.

## Resource scope

`Dashboard`, `Monitor`, `SLO`, `TsugaMonitoring`, `TsugaPostgresMonitoring`, and `TsugaMySQLMonitoring` are namespaced. A Monitor's Dashboard reference cannot cross namespaces. `TsugaCollectorConfig` is cluster-scoped and places generated collectors in `spec.collectorNamespace` (default `tsuga-operator-system`).

Use one cluster config named `cluster` and one `TsugaMonitoring` resource per namespace. The CRD rejects any other name, because the monitoring controller looks up `cluster` by name and fixed child names make multiple cluster configs unsafe to combine.

## Ownership and deletion

Dashboard, Monitor, and SLO resources use finalizers to delete their remote Tsuga objects before Kubernetes completes deletion. Collection and Instrumentation children use Kubernetes owner references for garbage collection.

Workloads annotated for instrumentation are not owned by TsugaMonitoring, so deleting it does not delete applications. A finalizer removes the inject annotations the operator added before the deletion completes; annotations set by hand are left in place.

Continue with [reconciliation and status](reconciliation.md) for the exact meaning of readiness and current lifecycle limitations.
