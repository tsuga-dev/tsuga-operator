# Example manifests

Download an example, replace placeholders, and follow its guide before applying it. Dashboard, Monitor, folder, and SLO examples use `<YOUR_TEAM_ID>`; collection examples reference a Secret that you must create separately.

| Manifest | Use it with |
| --- | --- |
| [dashboard.yaml](dashboard.yaml) | [Your first dashboard](../dashboards/index.md) |
| [monitor.yaml](monitor.yaml) | [Create a monitor](../monitors/index.md) |
| [monitor-folders.yaml](monitor-folders.yaml) | [File monitors in folders](../monitors/index.md#file-the-monitor-in-a-folder) |
| [dashboard-folders.yaml](dashboard-folders.yaml) | [File dashboards in folders](../dashboards/index.md#file-the-dashboard-in-a-folder) |
| [slo-event.yaml](slo-event.yaml) | [Event-based SLO](../slos/index.md#create-an-event-based-slo) |
| [slo-time.yaml](slo-time.yaml) | [Time-based SLO](../slos/index.md#create-a-time-based-slo) |
| [collector.yaml](collector.yaml) | [Collect cluster telemetry](../kubernetes-monitoring/getting-started.md) |
| [postgres.yaml](postgres.yaml) | [PostgreSQL with managed provisioning](../kubernetes-monitoring/dbm.md#managed-provisioning) |
| [postgres-verify-full.yaml](postgres-verify-full.yaml) | [PostgreSQL with certificate verification](../kubernetes-monitoring/dbm.md#tls) |
| [postgres-manual.yaml](postgres-manual.yaml) | [PostgreSQL with manual provisioning](../kubernetes-monitoring/dbm.md#manual-provisioning) |
| [mysql.yaml](mysql.yaml) | [MySQL with managed provisioning](../kubernetes-monitoring/dbm-mysql.md#managed-provisioning) |
| [mysql-verify-identity.yaml](mysql-verify-identity.yaml) | [MySQL with certificate verification](../kubernetes-monitoring/dbm-mysql.md#tls) |
| [mysql-manual.yaml](mysql-manual.yaml) | [MySQL with manual provisioning](../kubernetes-monitoring/dbm-mysql.md#manual-provisioning) |
| [custom-collector.yaml](custom-collector.yaml) | [Run a custom collector](../kubernetes-monitoring/custom-collectors.md) |
| [monitoring.yaml](monitoring.yaml) | [Instrument selected workloads](../kubernetes-monitoring/auto-instrumentation.md) |
| [collector-prometheus.yaml](collector-prometheus.yaml) | [Scrape Prometheus metrics](../kubernetes-monitoring/prometheus.md) |
| [collector-monitors.yaml](collector-monitors.yaml) | [Alert on collector health](../kubernetes-monitoring/alerting.md) |

`collector-monitors.yaml` holds six Monitors. Apply it once per organization, in a single cluster.

`postgres.yaml`, `postgres-verify-full.yaml` and `postgres-manual.yaml` are alternative definitions for the same database; choose one. The same goes for `mysql.yaml`, `mysql-verify-identity.yaml` and `mysql-manual.yaml`.

`collector.yaml` and `collector-prometheus.yaml` are alternative definitions of the same resource, `cluster`. Do not apply the directory wholesale. Choose one and merge changes into your authoritative manifest.

CI validates these files against the checked-in CRD schemas and checks the scraper replica and PostgreSQL and MySQL provisioning/name constraints. It does not contact Tsuga or verify your team IDs, metric availability, credentials, or API acceptance of opaque visualization/configuration payloads.
