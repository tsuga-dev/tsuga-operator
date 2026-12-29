# Database monitoring: MySQL

Use `TsugaMySQLMonitoring` to collect MySQL health and query metrics from an in-cluster or managed server. Each resource creates a dedicated OpenTelemetry collector that connects to the database and forwards metrics to the Tsuga agent. Collection includes connections, InnoDB transactions and row locks, replication, table sizes and row estimates, and top-query statistics. For PostgreSQL, see [DBM: PostgreSQL](dbm.md).

## Prerequisites

1. [Install the operator](../getting-started/index.md) with the OpenTelemetry dependencies and CRDs that include `TsugaMySQLMonitoring`.
2. [Configure cluster collection](getting-started.md) with a `TsugaCollectorConfig` named `cluster` and agent metrics enabled.
3. Allow connections from the resource's namespace to the database port (default `3306`) and to `tsuga-agent-collector.${collectorNamespace}.svc.cluster.local:4317`.
4. Run MySQL 8.0.30 or later, or 8.4. RDS, Aurora MySQL 3.05 and later, Cloud SQL for MySQL and Azure Database for MySQL Flexible Server are supported. On 8.0.22 to 8.0.29, which includes Aurora MySQL 3.01 to 3.04, the InnoDB redo-log metrics fail without the `BACKUP_ADMIN` privilege, which the monitoring user does not get. MariaDB and MySQL 5.7 are not supported.
5. Keep `performance_schema` on, with the `statements_digest` consumer enabled (both are the MySQL defaults). `performance_schema` can only be changed in the server configuration followed by a restart; on RDS and Aurora, set it in the parameter group and reboot the instance. With managed provisioning, setup fails with a message naming the setting when either is off. Manual mode checks neither.

Resource names must be at most 40 characters. The host must be a DNS name or IPv4 address.

The defaults are `port: 3306`, `sslMode: required`, `role: otel_monitor` and `mode: deployment`. Include `provisioning` explicitly: the block is required, and `mode: managed` needs an `adminSecretRef`, so use `mode: manual` when a DBA does the setup. There is no `database` field: the collector reads server-wide views. See [TLS](#tls) for `sslMode` and [Users](#users) for `role`.

## Users

The collector connects as the MySQL user in `spec.role`, default `otel_monitor`, with host part `%`. The name must match `^[a-z_][a-z0-9_]{0,31}$` and is immutable. To change it, delete the resource and create a new one.

The operator only manages users it created. Setup creates the user with the attribute `{"managed-by":"tsuga-operator"}`, which it reads back from `information_schema.USER_ATTRIBUTES`, and only a user with that attribute gets its password changed. A user without it belongs to your DBA: setup never alters its password, so the password in the Secret the collector reads must already match it. If it does not, the setup Job fails.

Use **one resource per user on a server**. Two resources with the same host, port and role would overwrite each other's password. The operator does not allow it: the oldest resource keeps the user, and the others get phase `Error` with Ready reason `RoleConflict`, no collector and no setup Job. Fix it with a distinct `spec.role` on each resource, or have the resources share one `passwordSecretRef` in the same namespace. Hosts are compared ignoring case. A host without a dot, such as `mysql`, is the Service in the resource's namespace, and `${svc}.${ns}`, `${svc}.${ns}.svc` and `${svc}.${ns}.svc.cluster.local` count as one host. Other DNS names, or an IP and a DNS name for one server, are not detected.

MySQL picks the account for a login by the most specific host match. Setup therefore fails when the same user name also exists for a host other than `%`, for example `otel_monitor@10.0.0.5`, since MySQL would authenticate the collector as that account: `user otel_monitor also exists for host '${host}': MySQL would authenticate the collector as that account; drop it or choose another spec.role`. An account holding `SYSTEM_USER` is hidden from an admin without that privilege, so setup also checks which account its own monitor login from the setup Job pod resolves to, and fails with `user otel_monitor logs in as account ${account}: ...`. The collector connects from another pod, so a hidden account that matches only the collector's address is not caught. Manual mode does not run these checks; make sure no such account exists.

Each setup run first checks that it can log in as the user with the Secret's password and that a random wrong password is refused. That check logs one failed login on the server per setup run. An existing user without the attribute gets its grants only when the check passes.

Setup grants exactly:

- `PROCESS, REPLICATION CLIENT ON *.*`
- `SELECT ON performance_schema.*`

It never grants `SELECT ON *.*`, so the user cannot read application tables.

`SELECT ON performance_schema.*` is broader than what the collector reads. It exposes the text of running and recent statements, query sample text, and locked key values in `data_locks`, the same exposure as PostgreSQL's `pg_monitor`. The collector itself reads only statement digests, counters, thread states and lock counts, and never statement text. Treat the monitoring user and its Secret as able to see query literals.

The user is created with `ACCOUNT LOCK`, so it cannot log in before it has a password. Setup unlocks it in the same `ALTER USER ... IDENTIFIED BY ... ACCOUNT UNLOCK` that sets the password.

The setup admin needs `CREATE USER` (which also lets it see other accounts, except those holding `SYSTEM_USER`, for the other-host check above) and the rights to grant `PROCESS`, `REPLICATION CLIENT` and `SELECT ON performance_schema.*`. Confirm that your provider's admin user holds these privileges, with `GRANT OPTION` on `performance_schema.*`, before relying on managed provisioning; otherwise use manual mode.

Setup works under any server `sql_mode`, including `NO_BACKSLASH_ESCAPES`. It sends the password only in `ALTER USER ... IDENTIFIED BY`, which MySQL rewrites in its statement history and logs. A password containing a carriage return or line feed is rejected with `the password in secret ${name} contains a newline; remove it (kubectl create secret --from-file adds one)`, naming the admin or monitor Secret. Create Secrets with `--from-literal`, or strip the trailing newline from the file.

## TLS

`sslMode` applies to the collector and the setup Job. Plaintext connections are not supported.

| `sslMode` | Behavior |
| --- | --- |
| `required` (default) | Encrypts the connection and does not verify the server certificate. |
| `verify-identity` | Verifies the certificate chain and the host name against `tls.caFile`. Without `caFile`, the collector uses its system roots; this needs `provisioning.mode: manual`, because the setup Job's `mysql` client takes an explicit CA file (`--ssl-ca`) for `VERIFY_IDENTITY`. |

`spec.tls` mounts one volume read-only at `/etc/tsuga/mysql-tls` in the collector and the setup Job. The volume is a `secret`, `configMap`, `projected` or `csi` source, with exactly one set. `caFile` is a path inside the volume. `tls` needs `caFile`, and `caFile` needs `verify-identity`. Client certificates are not supported.

The `sql_query` receivers take a driver option that cannot name a CA file, so with `caFile` the operator sets `SSL_CERT_FILE` to the mounted bundle on the collector. Go reads that variable as the system root set, so the bundle replaces the container's system roots for every TLS connection the collector makes.

Every Secret the volume mounts, as a `secret` source or inside a `projected` one, must carry the label `observability.tsuga.com/mysql-credentials=true`, for the same reason as the admin Secret label. Without it the resource reports `ProvisioningFailed`. ConfigMaps and `csi` sources need no label.

```sh
kubectl -n orders label secret orders-mysql-ca observability.tsuga.com/mysql-credentials=true
```

A CA in a Secret, for example the `ca.crt` key that cert-manager writes. Save [mysql-verify-identity.yaml](../examples/mysql-verify-identity.yaml) and change the host and names:

```yaml
--8<-- "examples/mysql-verify-identity.yaml"
```

A CA in a ConfigMap, for example the RDS global bundle:

```yaml
spec:
  host: orders.abc123.eu-west-1.rds.amazonaws.com
  sslMode: verify-identity
  tls:
    volume:
      configMap:
        name: rds-global-bundle
    caFile: global-bundle.pem
```

System roots, for a server whose certificate a public CA signed. Leave `tls` out. This works only with manual provisioning, because the setup Job's `mysql` client needs an explicit CA file to verify identity; with managed provisioning, mount a public CA bundle from a `configMap` as `caFile`, as in the RDS example above:

```yaml
spec:
  host: orders.example.com
  sslMode: verify-identity
  provisioning:
    mode: manual
```

## Managed provisioning

The operator generates the monitoring password and runs a setup Job, using the `mysql:8.4` image, to create the monitoring user and grant it the privileges above. The setup also checks that `performance_schema` is on and that the `statements_digest` consumer is enabled.

Create an admin Secret in the same namespace as the resource. This example assumes the application namespace `orders` already exists; replace all placeholders before running it, or provision the Secret through your secret manager.

```sh
kubectl -n orders create secret generic orders-mysql-admin \
  --from-literal=username="$DATABASE_ADMIN_USER" \
  --from-literal=password="$DATABASE_ADMIN_PASSWORD"
kubectl -n orders label secret orders-mysql-admin observability.tsuga.com/mysql-admin=true
```

The operator only runs the setup Job for an admin Secret labeled `observability.tsuga.com/mysql-admin=true`. Without the label, the resource reports `ProvisioningFailed`. The label stops someone who can create a `TsugaMySQLMonitoring` but cannot read Secrets from sending another Secret in the namespace to a host they control. Label only Secrets meant for database provisioning.

Save [mysql.yaml](../examples/mysql.yaml), change the host and namespace to match your database, then apply it:

```yaml
--8<-- "examples/mysql.yaml"
```

```sh
kubectl apply -f mysql.yaml
kubectl -n orders wait --for=condition=Ready tsmy/orders-db --timeout=660s
kubectl -n orders get opentelemetrycollector orders-db-mysql
kubectl -n orders rollout status deployment/orders-db-mysql-collector --timeout=180s
```

The operator creates these resources in `orders`:

| Resource | Purpose |
| --- | --- |
| Secret `orders-db-mysql-monitor` | Generated password in the `password` key. Not created with `passwordSecretRef`. |
| OpenTelemetryCollector `orders-db-mysql` | Dedicated database collector |
| ConfigMap `orders-db-mysql-setup` | Database setup SQL |
| Job `orders-db-mysql-setup-${hash}` | Run setup and verify the monitoring login |

The collector uses the monitoring password, not the admin credentials. It forwards metrics through the cluster agent, so it does not need its own Tsuga ingestion key.

## Manual provisioning

Choose manual mode when a DBA must apply database changes. No admin Secret or setup Job is needed. The operator still creates the collector and monitoring-password Secret. Switching an existing resource from managed to manual removes its owned setup Job and ConfigMap.

```yaml
--8<-- "examples/mysql-manual.yaml"
```

Save [mysql-manual.yaml](../examples/mysql-manual.yaml), customize it, and apply:

```sh
kubectl apply -f mysql-manual.yaml
```

Have your DBA run the [setup SQL](https://github.com/tsuga-dev/tsuga-operator/blob/main/internal/collection/assets/mysql-setup.sql) from the operator version you deploy against the server, as an admin holding `CREATE USER` and `PROCESS`, `REPLICATION CLIENT` and `SELECT ON performance_schema.*` with `GRANT OPTION`. The script is idempotent. It reads two session variables, so set them on the same connection, then source the file and set the password:

```sql
SET @monitor_user = 'otel_monitor', @proven = 1;
SOURCE mysql-setup.sql;
ALTER USER 'otel_monitor'@'%' IDENTIFIED BY '${password}' ACCOUNT UNLOCK;
```

`@monitor_user` is `spec.role`. `@proven` defaults to 1; set it to 0 only to keep the grants off a user the script did not create. The script creates the user locked, so `ACCOUNT UNLOCK` is required: without it the collector cannot log in. Set the password only with `ALTER USER ... IDENTIFIED BY`, because MySQL rewrites that statement in its history and logs and does not rewrite a password passed any other way. Quote the password for the server's `sql_mode`. Retrieve it only in a secure session:

```sh
kubectl -n orders get secret orders-db-mysql-monitor -o jsonpath='{.data.password}' | base64 -d
```

With `passwordSecretRef`, there is no generated Secret: the DBA creates the user with the password from your Secret. See [Bring your own user and password](#bring-your-own-user-and-password).

Manual mode reports `Ready` after Kubernetes resources are reconciled; it does not verify that the DBA has completed setup. The collector reports authentication errors until setup finishes.

## Sidecar mode

Set `mode: sidecar` to run the collector inside the database pod instead of as its own Deployment, so it connects to its own pod rather than over the network. The operator renders `OpenTelemetryCollector` `orders-db-mysql` in sidecar mode, and the OpenTelemetry Operator injects it into pods annotated with:

```yaml
sidecar.opentelemetry.io/inject: orders-db-mysql
```

Add the annotation to the database pod template; the `Ready` condition message repeats it. Pods pick up the sidecar when they are next created, so restart the database after adding it.

Create the resource in the database's namespace: the sidecar reads the monitoring password Secret from the pod's namespace. The collector connects to the pod on `port`, so the database must listen on the pod's address. `host` still sets `server.address` and is where the managed setup Job connects. The setup Job reruns only when its inputs change, not when the database pod restarts, so a database without persistent storage loses its users on restart; rerun provisioning as in [Rotate the monitoring password](#rotate-the-monitoring-password).

The sidecar runs inside the database pod, so a mistake in its settings could keep the database from starting. Sidecar mode therefore takes only `sslMode: required`, with no `tls`: the sidecar connects by pod name, which the server certificate does not cover. `nodeSelector` and `tolerations` are rejected, since the database pod's own settings apply. `extraExtensions` and `serviceExtensions` are rejected too, since an extension the collector cannot start would crash it. A sidecar that still fails, from a bad `image` or an OOM kill under its `resources` limit, marks the database pod NotReady and removes it from its Service endpoints. With a bad `image` and a native sidecar (Kubernetes 1.29+), a restarted database pod does not start at all. The sidecar reads the password Secret as optional, so deleting the resource leaves the database pod able to restart, with a sidecar that fails to log in until you remove the annotation and restart the pod. Changing `mode` on an existing resource deletes the collector and creates it again.

## Verify collection and troubleshoot

```sh
kubectl -n orders describe tsmy orders-db
kubectl -n orders get jobs -l observability.tsuga.com/mysql-monitoring=orders-db
kubectl -n orders logs deployment/orders-db-mysql-collector --tail=100
```

In managed mode, `Ready` means the setup Job completed, not that all metrics reached Tsuga. Check the collector logs and confirm MySQL metrics in Tsuga for the configured server.

| Ready reason | Meaning / next step |
| --- | --- |
| `ClusterConfigMissing` | Create `TsugaCollectorConfig/cluster` |
| `AgentDisabled` | The cluster config turns the node agent off, which database monitoring exports to. The collector is stopped; turn the agent back on |
| `ProvisioningPending` | Setup is still running; inspect the Job and its logs |
| `RoleConflict` | Another resource uses the same user on this server. Phase is `Error`. Set a distinct `spec.role` or share one `passwordSecretRef`. See [Users](#users) |
| `ProvisioningFailed` | Check the admin Secret exists and has the `observability.tsuga.com/mysql-admin=true` label, then admin credentials, database permissions, network access, and the setup messages below. If the user already exists without the `managed-by` attribute, the Secret's password must match it |

Pending provisioning shows phase `Pending` and failed provisioning shows phase `Error`. Read the Job logs using its full name from the command above:

```sh
kubectl -n orders logs job/orders-db-mysql-setup-${hash}
```

The setup Job prints these messages when it stops:

| Message | Cause and fix |
| --- | --- |
| `the password in secret ${name} contains a newline; remove it (kubectl create secret --from-file adds one)` | The admin or monitor Secret holds a CR or LF. Recreate it without the trailing newline |
| `user ${user} also exists for host '${host}': MySQL would authenticate the collector as that account; drop it or choose another spec.role` | The same user name exists for another host. Drop that account or change `spec.role` |
| `user ${user} logs in as account ${account}: MySQL would authenticate the collector as that account; drop it or choose another spec.role` | A more specific account matched the login: one with the same user name hidden from the admin, or an anonymous account (empty user name) for a matching host. Drop that account; changing `spec.role` helps only in the first case |
| `user ${user} exists, is not managed by tsuga-operator, and the password in the Secret does not match` | The user belongs to your DBA and the Secret's password is not its password. Put the right password in the Secret |
| `user ${user} cannot log in with the password setup just set; see the client error above` | The `ALTER USER` ran, but the login still fails. Read the client error above it, usually a TLS or `caFile` problem |
| `performance_schema is OFF on this server: set performance_schema=1 in the server configuration (on RDS/Aurora, the parameter group) and restart the server` | Turn it on and restart the server |
| `statements_digest consumer is disabled: enable it in performance_schema.setup_consumers` | `UPDATE performance_schema.setup_consumers SET ENABLED = 'YES' WHERE NAME = 'statements_digest'`, or set it at startup so it survives a restart |

Setup waits up to two minutes for the server to answer before it runs, since a client-side TLS error looks the same as an unreachable server to that wait. If the wait ends, the script runs anyway and prints the real client error.

After correcting a failed setup, delete its Job to trigger a retry:

```sh
kubectl -n orders delete job -l observability.tsuga.com/mysql-monitoring=orders-db
```

Changing connection settings, `role`, `tls` or the admin or password Secret **name** creates a new setup Job. Editing the existing admin Secret's contents does not automatically rerun a completed or failed Job.

## Bring your own user and password

Use `spec.passwordSecretRef` when your DBA owns the user or the server needs a password the operator did not generate. The Secret must be in the resource's namespace, hold the password in the `password` key, and carry the label `observability.tsuga.com/mysql-credentials=true`. Without the label the resource reports `ProvisioningFailed`, for the same reason as the admin Secret label.

```sh
kubectl -n orders create secret generic orders-mysql-monitor-credentials \
  --from-literal=password="$MONITORING_USER_PASSWORD"
kubectl -n orders label secret orders-mysql-monitor-credentials observability.tsuga.com/mysql-credentials=true
```

```yaml
spec:
  host: orders-mysql.orders.svc
  role: tsuga_monitor
  passwordSecretRef:
    name: orders-mysql-monitor-credentials
  provisioning:
    mode: manual
```

The operator does not generate a `${name}-mysql-monitor` Secret and the collector reads yours. With managed provisioning, setup creates the user if it is missing and sets your password on it. It does not alter a user that exists without the operator attribute, and the Job fails if your password does not match that user. Switching an existing resource to `passwordSecretRef` leaves the old generated `${name}-mysql-monitor` Secret in place until the resource is deleted.

## Rotate the monitoring password

This procedure applies only to users the operator created. For managed provisioning, delete the generated Secret and explicitly trigger reconciliation. Secret changes alone do not trigger reconciliation.

```sh
kubectl -n orders delete secret orders-db-mysql-monitor
kubectl -n orders annotate tsmy orders-db rotate="$(date +%s)" --overwrite
```

Wait for the new setup Job to complete, then restart the collector to load the replacement password:

```sh
kubectl -n orders get jobs -l observability.tsuga.com/mysql-monitoring=orders-db
# Use the new Job name shown above.
kubectl -n orders wait --for=condition=Complete job/orders-db-mysql-setup-${hash} --timeout=660s
kubectl -n orders rollout restart deployment/orders-db-mysql-collector
```

With `passwordSecretRef`, the DBA runs `ALTER USER` in MySQL and then updates the Secret; the operator does not change the password. Restart the collector afterwards. In sidecar mode, restart the database pod instead of the collector Deployment. In manual mode, have the DBA set the new password in MySQL before restarting the collector. If managed rotation is interrupted by an operator restart and authentication continues to fail, repeat Secret deletion and annotation to rerun provisioning.

## Add collector extensions

`extraExtensions` adds extensions to the MySQL collector's config, keyed by component name, and `serviceExtensions` enables them. For example, to report the collector to an OpAMP server:

```yaml
spec:
  extraExtensions:
    opamp:
      server:
        ws:
          endpoint: ws://${OPAMP_SERVER}:4320/v1/opamp
  serviceExtensions: [opamp]
```

A name the collector already defines is a render error.

## Permissions and cleanup

The operator can create Secrets and Jobs across namespaces. Although it does not read database Secret values itself, permission to create Jobs allows mounting Secrets or using ServiceAccounts in their namespace, including when resources use manual provisioning. Account for this capability when granting access to the operator and its CRDs.

The Helm chart must ship the `TsugaMySQLMonitoring` CRD and the manager ClusterRole rules for `tsugamysqlmonitorings`, `tsugamysqlmonitorings/status` and `tsugamysqlmonitorings/finalizers` together with the operator image. The operator skips the MySQL controller when the CRD is absent, so an older chart leaves `TsugaMySQLMonitoring` unreconciled without an error. The operator checks for the CRD only at startup: after applying the CRD to a running operator, restart the operator.

Deleting a `TsugaMySQLMonitoring` removes its owned collector, generated Secret (a `passwordSecretRef` Secret is yours and stays), ConfigMap, and Jobs. A pre-existing monitoring Secret, setup ConfigMap, or collector that the CR does not control is neither overwritten nor adopted. The MySQL user and its grants remain; arrange any database cleanup with your DBA. Remove database-monitoring resources before deleting the shared cluster collection config.

See the [MySQL API reference](../reference/tsugamysqlmonitoring.md) for every field and [runtime defaults](../reference/configuration.md#mysql-runtime-defaults) for collector sizing.

## Metrics

The `mysql` receiver enables these metrics explicitly, on top of the receiver's own defaults:

| Area | Metrics |
| --- | --- |
| Commands and queries | `mysql.commands`, `mysql.query.count`, `mysql.query.slow.count`, `mysql.joins` |
| Connections | `mysql.connection.count`, `mysql.connection.errors`, `mysql.max_used_connections`, `mysql.client.network.io`, `mysql.table_open_cache` |
| InnoDB | `mysql.innodb.data_file.io`, `mysql.innodb.history_list.length`, `mysql.innodb.redo_log.checkpoint.age`, `mysql.innodb.redo_log.lsn.checkpoint`, `mysql.innodb.redo_log.lsn.current`, `mysql.innodb.row_lock.wait.count`, `mysql.innodb.row_lock.wait.duration.avg`, `mysql.innodb.row_lock.wait.duration.max`, `mysql.innodb.transaction.active.count`, `mysql.innodb.transaction.active.duration.max` |
| Replication | `mysql.replica.sql_delay`, `mysql.replica.thread.running`, `mysql.replica.time_behind_source` |

Five `sql_query` receivers add these:

| Receiver | Interval | Metrics | Source |
| --- | --- | --- | --- |
| `mysql_connections` | 30s | `mysql.client.connection.count`, `mysql.client.connection.age` by `db.namespace` and `db.client.connection.state` | `performance_schema.threads` |
| `mysql_idle_trx` | 30s | `mysql.connection.idle_in_transaction`, `mysql.connection.idle_in_transaction.age` by `db.namespace` | `INNODB_TRX` joined to `performance_schema.threads` |
| `mysql_locks` | 30s | `mysql.lock.count` by `db.mysql.lock.type`, `db.mysql.lock.mode` and `db.mysql.lock.status`; `mysql.lock.blocking_queries` | `performance_schema.data_locks`, `data_lock_waits` |
| `mysql_table_stats` | 300s | `mysql.table.size.file`, `mysql.table.size.allocated`, `mysql.table.rows.estimated`, `mysql.table.rows.modified.since.stats` by `db.namespace` and `db.collection.name`, for the 50 largest tables on the server | `INNODB_TABLESPACES`, `INNODB_TABLESTATS` |
| `mysql_top_queries` | 10s | `mysql.query.calls`, `mysql.query.rows.sent`, `mysql.query.rows.examined`, `mysql.query.rows.affected`, `mysql.query.exec_time` (ms), `mysql.query.lock_time` (ms), `mysql.query.errors`, `mysql.query.no_index_used`, `mysql.query.tmp_disk_tables`, `mysql.query.full_joins` by `db.namespace`, `db.version` and `db.mysql.query.digest` | `performance_schema.events_statements_summary_by_digest` |

Table stats cover only the 50 tables with the largest allocated size across all schemas, ties broken by schema and table name, so a sum over `db.collection.name` is not the server total.

Top queries are the 20 digests with the highest `COUNT_STAR`, ordered by calls. Query text is never collected, only the digest.

The collector's own statements can appear among the top-20 digests: the `sql_query` receivers connect with `database: information_schema`, so theirs appear under the schema `information_schema`, and the `mysql` receiver connects with no database, so its statements appear with an empty `db.namespace`. Filter both out when you look for application queries.

The `mysql_locks` queries scan `data_locks` every 30 seconds. The cost of that scan on a very busy server, with many thousands of locks, has not been measured. After enabling monitoring on such a server, watch the collector's CPU and the server's load, and raise `spec.resources` if the collector is throttled.

## Known gaps

- **Binlog disk usage and table free space** are not collected.
- **Replication-slot lag** has no MySQL equivalent, so there is no counterpart to the PostgreSQL slot metrics.
- **Table stats cover file-per-table InnoDB tablespaces only.** Tables in the system or a general tablespace are not reported.
- **Partitioned tables** are reported as one table, with size summed over the partitions. On MySQL 8.4 there are no row metrics for them, because `INNODB_TABLESTATS` omits partitions.
- **Row estimates** (`mysql.table.rows.estimated`, `mysql.table.rows.modified.since.stats`) appear only for tables opened since the last server restart, because `INNODB_TABLESTATS` lists only those.
- **Schema and table names with special characters** that MySQL encodes in file names, such as `my@002ddb` for `my-db`, appear encoded in the table-stats metrics. A `#` in a name is encoded as `@0023`.
- **Table size on Aurora MySQL 3 is unverified.** `INNODB_TABLESPACES` sizes may not reflect Aurora's shared cluster volume, and this has not been checked on a real Aurora instance.
