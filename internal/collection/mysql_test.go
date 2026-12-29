package collection

import (
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection/assets"
)

func mySpec() v1alpha1.TsugaMySQLMonitoringSpec {
	return ResolveMySQL(v1alpha1.TsugaMySQLMonitoringSpec{
		Host: "orders-db.orders.svc",
		Provisioning: v1alpha1.MySQLProvisioningSpec{
			AdminSecretRef: &corev1.LocalObjectReference{Name: "orders-mysql-admin"},
		},
	})
}

func renderMy(t *testing.T, spec v1alpha1.TsugaMySQLMonitoringSpec) *unstructured.Unstructured {
	t.Helper()
	obj, err := RenderMySQLCollector("orders-db", "orders", spec, "", testAgentEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// mySQLQueryReceivers returns the sql_query receivers of a rendered collector,
// keyed by component name.
func mySQLQueryReceivers(t *testing.T, obj *unstructured.Unstructured) map[string]map[string]interface{} {
	t.Helper()
	receivers, _, _ := unstructured.NestedMap(obj.Object, "spec", "config", "receivers")
	out := map[string]map[string]interface{}{}
	for name, raw := range receivers {
		if strings.HasPrefix(name, "sql_query/") {
			out[name] = raw.(map[string]interface{})
		}
	}
	if len(out) != 5 {
		t.Fatalf("want 5 sql_query receivers, got %d", len(out))
	}
	return out
}

func resourceAttributes(t *testing.T, obj *unstructured.Unstructured) map[string]interface{} {
	t.Helper()
	attrs, _, _ := unstructured.NestedSlice(obj.Object, "spec", "config", "processors", "resource/mysql", "attributes")
	got := map[string]interface{}{}
	for _, a := range attrs {
		m := a.(map[string]interface{})
		if m["action"] != "upsert" {
			t.Fatalf("resource/mysql %v action = %v, want upsert", m["key"], m["action"])
		}
		got[m["key"].(string)] = m["value"]
	}
	return got
}

func collectorEnv(obj *unstructured.Unstructured) map[string]map[string]interface{} {
	env, _, _ := unstructured.NestedSlice(obj.Object, "spec", "env")
	out := map[string]map[string]interface{}{}
	for _, e := range env {
		m := e.(map[string]interface{})
		out[m["name"].(string)] = m
	}
	return out
}

func TestResolveMySQLFillsDefaults(t *testing.T) {
	got := ResolveMySQL(v1alpha1.TsugaMySQLMonitoringSpec{Host: "h"})
	if got.Port != 3306 || got.SSLMode != "required" || got.Role != "otel_monitor" || got.Mode != "deployment" || got.Provisioning.Mode != ProvisioningManaged {
		t.Fatalf("defaults not applied: %+v", got)
	}
}

func TestRenderMySQLCollectorTarget(t *testing.T) {
	obj := renderMy(t, mySpec())
	out, err := yamlRoundtrip(obj)
	if err != nil {
		t.Fatal(err)
	}
	if contains(out, "__MY_") || contains(out, "__AGENT_") {
		t.Fatalf("unsubstituted placeholder left in:\n%s", out)
	}
	if obj.GetName() != "orders-db-mysql" || obj.GetNamespace() != "orders" {
		t.Fatalf("name = %s/%s", obj.GetNamespace(), obj.GetName())
	}
	if endpoint, _, _ := unstructuredString(obj, "spec", "config", "receivers", "mysql", "endpoint"); endpoint != "orders-db.orders.svc:3306" {
		t.Fatalf("mysql endpoint = %q", endpoint)
	}
	if user, _, _ := unstructuredString(obj, "spec", "config", "receivers", "mysql", "username"); user != "otel_monitor" {
		t.Fatalf("mysql username = %q", user)
	}
	for name, r := range mySQLQueryReceivers(t, obj) {
		if r["driver"] != "mysql" || r["host"] != "orders-db.orders.svc" || r["username"] != "otel_monitor" {
			t.Fatalf("%s target = driver %v host %v username %v", name, r["driver"], r["host"], r["username"])
		}
		if port := fmt.Sprint(r["port"]); port != "3306" {
			t.Fatalf("%s port = %#v, want 3306", name, port)
		}
		if _, found := r["datasource"]; found {
			t.Fatalf("%s must not use a datasource", name)
		}
	}
	attrs := resourceAttributes(t, obj)
	if attrs["server.address"] != "orders-db.orders.svc" || fmt.Sprint(attrs["server.port"]) != "3306" || attrs["k8s.node.name"] != "${env:K8S_NODE_NAME}" {
		t.Fatalf("resource/mysql attributes = %#v", attrs)
	}
	if endpoint, _, _ := unstructuredString(obj, "spec", "config", "exporters", "otlp", "endpoint"); endpoint != testAgentEndpoint {
		t.Fatalf("otlp endpoint = %q", endpoint)
	}
	resources, _, _ := unstructured.NestedMap(obj.Object, "spec", "resources")
	want := map[string]interface{}{
		"requests": map[string]interface{}{"cpu": "50m", "memory": "64Mi"},
		"limits":   map[string]interface{}{"cpu": "200m", "memory": "256Mi"},
	}
	if !reflect.DeepEqual(resources, want) {
		t.Fatalf("resources = %#v", resources)
	}
}

func TestRenderMySQLCollectorNumericHostStaysAString(t *testing.T) {
	spec := mySpec()
	spec.Host = "1234"
	obj := renderMy(t, spec)
	if address, ok := resourceAttributes(t, obj)["server.address"].(string); !ok || address != "1234" {
		t.Fatalf("server.address = %#v, want the string \"1234\"", address)
	}
	for name, r := range mySQLQueryReceivers(t, obj) {
		if r["host"] != "1234" {
			t.Fatalf("%s host = %#v, want the string \"1234\"", name, r["host"])
		}
	}
}

func TestRenderMySQLCollectorTLS(t *testing.T) {
	caVolume := v1alpha1.DatabaseTLSVolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: "orders-mysql-ca"},
	}
	for _, tc := range []struct {
		name       string
		sslMode    string
		tls        *v1alpha1.MySQLTLSSpec
		receiver   map[string]interface{}
		sqlTLS     string
		sslCert    string
		wantVolume bool
	}{
		{
			name:     "required",
			sslMode:  "required",
			receiver: map[string]interface{}{"insecure": false, "insecure_skip_verify": true},
			sqlTLS:   "skip-verify",
		},
		{
			name:    "verify-identity with caFile",
			sslMode: "verify-identity",
			tls:     &v1alpha1.MySQLTLSSpec{Volume: caVolume, CAFile: "ca.crt"},
			receiver: map[string]interface{}{
				"insecure": false, "insecure_skip_verify": false, "ca_file": "/etc/tsuga/mysql-tls/ca.crt",
			},
			sqlTLS:     "true",
			sslCert:    "/etc/tsuga/mysql-tls/ca.crt",
			wantVolume: true,
		},
		{
			name:     "verify-identity with system roots",
			sslMode:  "verify-identity",
			receiver: map[string]interface{}{"insecure": false, "insecure_skip_verify": false},
			sqlTLS:   "true",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := mySpec()
			spec.SSLMode = tc.sslMode
			spec.TLS = tc.tls
			obj := renderMy(t, spec)
			receiver, _, _ := unstructured.NestedMap(obj.Object, "spec", "config", "receivers", "mysql", "tls")
			if !reflect.DeepEqual(receiver, tc.receiver) {
				t.Fatalf("mysql tls = %#v, want %#v", receiver, tc.receiver)
			}
			for name, r := range mySQLQueryReceivers(t, obj) {
				if got, _, _ := unstructured.NestedString(r, "additional_params", "tls"); got != tc.sqlTLS {
					t.Fatalf("%s additional_params.tls = %q, want %q", name, got, tc.sqlTLS)
				}
			}
			env := collectorEnv(obj)
			if got, found := env["SSL_CERT_FILE"]; found != (tc.sslCert != "") || (found && got["value"] != tc.sslCert) {
				t.Fatalf("SSL_CERT_FILE = %#v, want %q", got, tc.sslCert)
			}
			mounts, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumeMounts")
			volumes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumes")
			if !tc.wantVolume {
				if len(mounts) != 0 || len(volumes) != 0 {
					t.Fatalf("no tls: want no volume, got %#v %#v", volumes, mounts)
				}
				return
			}
			want := map[string]interface{}{"name": "mysql-tls", "mountPath": "/etc/tsuga/mysql-tls", "readOnly": true}
			if len(mounts) != 1 || !reflect.DeepEqual(mounts[0], want) {
				t.Fatalf("volumeMounts = %#v", mounts)
			}
			if secret, _, _ := unstructured.NestedString(volumes[0].(map[string]interface{}), "secret", "secretName"); secret != "orders-mysql-ca" {
				t.Fatalf("volumes = %#v", volumes)
			}
			if mode, found, _ := unstructured.NestedFieldNoCopy(volumes[0].(map[string]interface{}), "secret", "defaultMode"); found {
				t.Fatalf("a CA bundle needs no defaultMode, got %v", mode)
			}
		})
	}
}

func TestRenderMySQLCollectorPasswordNeverInDSN(t *testing.T) {
	spec := mySpec()
	obj := renderMy(t, spec)
	out, err := yamlRoundtrip(obj)
	if err != nil {
		t.Fatal(err)
	}
	refs := 0
	for _, line := range strings.Split(out, "\n") {
		if !contains(line, "${env:OTEL_MONITOR_PASSWORD") {
			continue
		}
		refs++
		if strings.TrimSpace(line) != "password: ${env:OTEL_MONITOR_PASSWORD}" {
			t.Fatalf("password reference outside a password key: %q", line)
		}
	}
	if refs != 6 {
		t.Fatalf("want the password in the mysql receiver and 5 sql_query receivers, got %d", refs)
	}
	secret := func(obj *unstructured.Unstructured) string {
		name, _, _ := unstructured.NestedString(collectorEnv(obj)["OTEL_MONITOR_PASSWORD"], "valueFrom", "secretKeyRef", "name")
		key, _, _ := unstructured.NestedString(collectorEnv(obj)["OTEL_MONITOR_PASSWORD"], "valueFrom", "secretKeyRef", "key")
		return name + "/" + key
	}
	if got := secret(obj); got != "orders-db-mysql-monitor/password" {
		t.Fatalf("password env reads %q", got)
	}
	spec.PasswordSecretRef = &corev1.LocalObjectReference{Name: "orders-mysql-creds"}
	if got := secret(renderMy(t, spec)); got != "orders-mysql-creds/password" {
		t.Fatalf("password env reads %q, want the passwordSecretRef Secret", got)
	}
	if got := MySQLPasswordSecretName(spec, "orders-db"); got != "orders-mysql-creds" {
		t.Fatalf("MySQLPasswordSecretName = %q", got)
	}
}

func TestRenderMySQLCollectorMetricsScope(t *testing.T) {
	obj := renderMy(t, mySpec())
	mysql, _, _ := unstructured.NestedMap(obj.Object, "spec", "config", "receivers", "mysql")
	for _, key := range []string{"top_query_collection", "query_sample_collection", "statement_events", "events"} {
		if _, found := mysql[key]; found {
			t.Fatalf("mysql receiver must not configure %s", key)
		}
	}
	for _, metric := range []string{"mysql.statement_event.count", "mysql.statement_event.wait.time"} {
		if enabled, _, _ := unstructured.NestedBool(mysql, "metrics", metric, "enabled"); enabled {
			t.Fatalf("%s must stay off", metric)
		}
	}
	pipelines, _, _ := unstructured.NestedMap(obj.Object, "spec", "config", "service", "pipelines")
	if len(pipelines) != 1 || pipelines["metrics"] == nil {
		t.Fatalf("pipelines = %v, want only metrics", reflect.ValueOf(pipelines).MapKeys())
	}
	for _, metric := range []string{
		"mysql.connection.count",
		"mysql.connection.errors",
		"mysql.max_used_connections",
		"mysql.commands",
		"mysql.query.count",
		"mysql.query.slow.count",
		"mysql.client.network.io",
		"mysql.joins",
		"mysql.table_open_cache",
		"mysql.innodb.history_list.length",
		"mysql.innodb.row_lock.wait.count",
		"mysql.innodb.row_lock.wait.duration.avg",
		"mysql.innodb.row_lock.wait.duration.max",
		"mysql.innodb.transaction.active.count",
		"mysql.innodb.transaction.active.duration.max",
		"mysql.innodb.redo_log.checkpoint.age",
		"mysql.innodb.redo_log.lsn.checkpoint",
		"mysql.innodb.redo_log.lsn.current",
		"mysql.innodb.data_file.io",
		"mysql.replica.time_behind_source",
		"mysql.replica.sql_delay",
		"mysql.replica.thread.running",
	} {
		if enabled, _, _ := unstructured.NestedBool(mysql, "metrics", metric, "enabled"); !enabled {
			t.Fatalf("%s must be enabled", metric)
		}
	}
	receivers, _, _ := unstructured.NestedStringSlice(pipelines["metrics"].(map[string]interface{}), "receivers")
	want := []string{
		"mysql",
		"sql_query/mysql_top_queries",
		"sql_query/mysql_table_stats",
		"sql_query/mysql_connections",
		"sql_query/mysql_locks",
		"sql_query/mysql_idle_trx",
	}
	if !reflect.DeepEqual(receivers, want) {
		t.Fatalf("metrics receivers = %v, want %v", receivers, want)
	}
	processors, _, _ := unstructured.NestedStringSlice(pipelines["metrics"].(map[string]interface{}), "processors")
	if !reflect.DeepEqual(processors, []string{"memory_limiter", "resource/mysql"}) {
		t.Fatalf("metrics processors = %v", processors)
	}
}

func TestRenderMySQLCollectorSidecar(t *testing.T) {
	spec := mySpec()
	spec.Mode = CollectorSidecar
	obj := renderMy(t, spec)
	if obj.GetName() != "orders-db-mysql" {
		t.Fatalf("name = %q", obj.GetName())
	}
	if mode, _, _ := unstructuredString(obj, "spec", "mode"); mode != "sidecar" {
		t.Fatalf("mode = %q", mode)
	}
	if endpoint, _, _ := unstructuredString(obj, "spec", "config", "receivers", "mysql", "endpoint"); endpoint != "${env:OTEL_RESOURCE_ATTRIBUTES_POD_NAME}:3306" {
		t.Fatalf("mysql endpoint = %q", endpoint)
	}
	for name, r := range mySQLQueryReceivers(t, obj) {
		if r["host"] != "${env:OTEL_RESOURCE_ATTRIBUTES_POD_NAME}" {
			t.Fatalf("%s host = %v", name, r["host"])
		}
	}
	if address := resourceAttributes(t, obj)["server.address"]; address != spec.Host {
		t.Fatalf("server.address = %v, want spec.host", address)
	}
	if optional, _, _ := unstructured.NestedBool(collectorEnv(obj)["OTEL_MONITOR_PASSWORD"], "valueFrom", "secretKeyRef", "optional"); !optional {
		t.Fatal("password secretKeyRef must be optional in sidecar mode")
	}
}

func TestRenderMySQLCollectorTopQueriesSQL(t *testing.T) {
	obj := renderMy(t, mySpec())
	queries, _, _ := unstructured.NestedSlice(mySQLQueryReceivers(t, obj)["sql_query/mysql_top_queries"], "queries")
	if len(queries) != 1 {
		t.Fatalf("want 1 top-queries query, got %d", len(queries))
	}
	sql := queries[0].(map[string]interface{})["sql"].(string)
	for _, want := range []string{"events_statements_summary_by_digest", "DIGEST IS NOT NULL", "ORDER BY COUNT_STAR DESC", "LIMIT 20"} {
		if !contains(sql, want) {
			t.Fatalf("top-queries SQL lacks %q:\n%s", want, sql)
		}
	}
	for _, text := range []string{"QUERY_SAMPLE_TEXT", "DIGEST_TEXT", "SQL_TEXT"} {
		if contains(sql, text) {
			t.Fatalf("top-queries SQL must not read %s:\n%s", text, sql)
		}
	}
}

func TestRenderMySQLMonitorSecret(t *testing.T) {
	s := RenderMySQLMonitorSecret("orders-db", "orders")
	if s.Name != "orders-db-mysql-monitor" || s.Namespace != "orders" || s.Labels[MySQLMonitoringLabel] != "orders-db" || s.StringData["password"] == "" {
		t.Fatalf("secret = %+v", s)
	}
}

// The validate_password MEDIUM policy wants 8+ characters with an upper and
// a lower case letter, a digit and a special character.
func TestMySQLMonitorPasswordMeetsMediumPolicy(t *testing.T) {
	classes := map[string]*regexp.Regexp{
		"upper":   regexp.MustCompile(`[A-Z]`),
		"lower":   regexp.MustCompile(`[a-z]`),
		"digit":   regexp.MustCompile(`[0-9]`),
		"special": regexp.MustCompile(`[^A-Za-z0-9]`),
	}
	for range 1000 {
		pw := RenderMySQLMonitorSecret("orders-db", "orders").StringData["password"]
		if len(pw) < 8 || strings.ContainsAny(pw, "'\\\"#\n") {
			t.Fatalf("password %q is too short or holds a character to avoid", pw)
		}
		for class, re := range classes {
			if !re.MatchString(pw) {
				t.Fatalf("password %q has no %s character", pw, class)
			}
		}
	}
}

func TestMySQLTLSSecretNames(t *testing.T) {
	spec := mySpec()
	if got := MySQLTLSSecretNames(spec); got != nil {
		t.Fatalf("no tls: got %v", got)
	}
	spec.TLS = &v1alpha1.MySQLTLSSpec{Volume: v1alpha1.DatabaseTLSVolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: "orders-mysql-ca"},
	}, CAFile: "ca.crt"}
	if got := MySQLTLSSecretNames(spec); !reflect.DeepEqual(got, []string{"orders-mysql-ca"}) {
		t.Fatalf("got %v", got)
	}
}

func TestRenderMySQLCollectorTableStatsSQL(t *testing.T) {
	obj := renderMy(t, mySpec())
	queries, _, _ := unstructured.NestedSlice(mySQLQueryReceivers(t, obj)["sql_query/mysql_table_stats"], "queries")
	if len(queries) != 2 {
		t.Fatalf("want 2 table-stats queries, got %d", len(queries))
	}
	for i, q := range queries {
		sql := q.(map[string]interface{})["sql"].(string)
		// Partitions are tablespaces named schema/table#p#p0; ALTER
		// intermediates are schema/#sql-...
		for _, want := range []string{"'/', -1), '#', 1)", "SUM(", "GROUP BY `db.namespace`, `db.collection.name`", "NOT LIKE '%/#sql%'", "DESC, `db.namespace`, `db.collection.name`\n", "LIMIT 50"} {
			if !contains(sql, want) {
				t.Fatalf("table-stats query %d lacks %q:\n%s", i, want, sql)
			}
		}
	}
}

func renderMyJob(t *testing.T, spec v1alpha1.TsugaMySQLMonitoringSpec) *batchv1.Job {
	t.Helper()
	job, err := RenderMySQLSetupJob("orders-db", "orders", spec)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func myVerifyIdentitySpec() v1alpha1.TsugaMySQLMonitoringSpec {
	spec := mySpec()
	spec.SSLMode = "verify-identity"
	spec.TLS = &v1alpha1.MySQLTLSSpec{Volume: v1alpha1.DatabaseTLSVolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: "orders-mysql-ca"},
	}, CAFile: "ca.crt"}
	return spec
}

func TestRenderMySQLSetupConfigMap(t *testing.T) {
	cm := RenderMySQLSetupConfigMap("orders-db", "orders")
	if cm.Name != "orders-db-mysql-setup" || cm.Namespace != "orders" || cm.Labels[MySQLMonitoringLabel] != "orders-db" ||
		cm.Data["mysql-setup.sql"] != assets.MySQLSetupSQL || assets.MySQLSetupSQL == "" {
		t.Fatalf("configmap = %+v", cm.ObjectMeta)
	}
	if cm.APIVersion != "v1" || cm.Kind != "ConfigMap" {
		t.Fatal("TypeMeta must be set for server-side apply")
	}
}

func TestRenderMySQLSetupJobShape(t *testing.T) {
	job := renderMyJob(t, mySpec())
	if !regexp.MustCompile(`^orders-db-mysql-setup-[0-9a-f]{10}$`).MatchString(job.Name) {
		t.Fatalf("job name = %q", job.Name)
	}
	if job.Labels[MySQLMonitoringLabel] != "orders-db" || job.Spec.Template.Labels[MySQLMonitoringLabel] != "orders-db" {
		t.Fatal("job and pod template must carry the owner label")
	}
	if *job.Spec.BackoffLimit != 3 || *job.Spec.ActiveDeadlineSeconds != 600 {
		t.Fatalf("job limits wrong: %+v", job.Spec)
	}
	pod := job.Spec.Template.Spec
	if pod.RestartPolicy != corev1.RestartPolicyNever || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatalf("pod spec wrong: %+v", pod)
	}
	c := pod.Containers[0]
	if c.Image != "mysql:8.4" {
		t.Fatalf("image = %q", c.Image)
	}
	sc := c.SecurityContext
	if sc == nil || !*sc.RunAsNonRoot || *sc.AllowPrivilegeEscalation ||
		len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" ||
		sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("security context does not meet the restricted Pod Security level: %+v", sc)
	}
	volumes := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		volumes[v.Name] = v
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if m, ok := mounts["/scripts"]; !ok || volumes[m.Name].ConfigMap == nil || volumes[m.Name].ConfigMap.Name != "orders-db-mysql-setup" {
		t.Fatalf("setup ConfigMap not mounted at /scripts: %+v", c.VolumeMounts)
	}
	if m, ok := mounts["/work"]; !ok || volumes[m.Name].EmptyDir == nil {
		t.Fatalf("emptyDir not mounted at /work: %+v", c.VolumeMounts)
	}
	if _, ok := mounts[MySQLTLSMountPath]; ok {
		t.Fatal("no tls: nothing should be mounted at the TLS path")
	}
}

func TestRenderMySQLSetupJobCredentialsComeFromSecrets(t *testing.T) {
	job := renderMyJob(t, mySpec())
	c := job.Spec.Template.Spec.Containers[0]
	env := envByName(c)
	for name, want := range map[string][2]string{
		"ADMIN_USER":            {"orders-mysql-admin", "username"},
		"ADMIN_PASSWORD":        {"orders-mysql-admin", "password"},
		"OTEL_MONITOR_PASSWORD": {"orders-db-mysql-monitor", "password"},
	} {
		ref := env[name].ValueFrom
		if ref == nil || ref.SecretKeyRef == nil || ref.SecretKeyRef.Name != want[0] || ref.SecretKeyRef.Key != want[1] {
			t.Fatalf("%s must come from secret %s/%s, got %+v", name, want[0], want[1], env[name])
		}
	}
	for _, e := range c.Env {
		if strings.Contains(e.Name, "PASSWORD") && e.Value != "" {
			t.Fatalf("%s must not carry a literal value", e.Name)
		}
	}
	if env["DB_HOST"].Value != "orders-db.orders.svc" || env["DB_PORT"].Value != "3306" ||
		env["MONITOR_USER"].Value != "otel_monitor" || env["SSL_MODE"].Value != "REQUIRED" {
		t.Fatalf("connection env wrong: %+v", env)
	}
	if _, ok := env["SSL_CA"]; ok {
		t.Fatal("sslMode required must not set SSL_CA")
	}
	if env["ADMIN_SECRET"].Value != "orders-mysql-admin" || env["MONITOR_SECRET"].Value != "orders-db-mysql-monitor" {
		t.Fatalf("secret name env wrong: %+v", env)
	}

	spec := mySpec()
	spec.PasswordSecretRef = &corev1.LocalObjectReference{Name: "dba-pw"}
	if got := envByName(renderMyJob(t, spec).Spec.Template.Spec.Containers[0])["OTEL_MONITOR_PASSWORD"]; got.ValueFrom.SecretKeyRef.Name != "dba-pw" {
		t.Fatalf("passwordSecretRef not used: %+v", got)
	}
	if !contains(mysqlSetupScript, `REPLACE(@@sql_mode, 'NO_BACKSLASH_ESCAPES', '')`) || !contains(mysqlSetupScript, `"s/'/''/g"`) {
		t.Fatal("the ALTER USER session must not depend on backslash escapes to quote the password")
	}
	for _, flag := range []string{"--password", "-p\"", "MYSQL_PWD"} {
		if contains(mysqlSetupScript, flag) {
			t.Fatalf("setup script passes a password with %s", flag)
		}
	}
}

func TestRenderMySQLSetupJobVerifyIdentity(t *testing.T) {
	job := renderMyJob(t, myVerifyIdentitySpec())
	c := job.Spec.Template.Spec.Containers[0]
	env := envByName(c)
	if env["SSL_MODE"].Value != "VERIFY_IDENTITY" || env["SSL_CA"].Value != MySQLTLSMountPath+"/ca.crt" {
		t.Fatalf("tls env wrong: %+v", env)
	}
	mounted := false
	for _, m := range c.VolumeMounts {
		mounted = mounted || (m.MountPath == MySQLTLSMountPath && m.ReadOnly)
	}
	if !mounted {
		t.Fatalf("tls volume not mounted read-only at %s: %+v", MySQLTLSMountPath, c.VolumeMounts)
	}
}

func TestRenderMySQLSetupJobNameTracksInputs(t *testing.T) {
	base := renderMyJob(t, mySpec()).Name
	if again := renderMyJob(t, mySpec()).Name; again != base {
		t.Fatalf("same inputs gave %s and %s", base, again)
	}
	for field, mutate := range map[string]func(*v1alpha1.TsugaMySQLMonitoringSpec){
		"host":           func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Host = "other" },
		"port":           func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Port = 3307 },
		"sslMode":        func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.SSLMode = "verify-identity" },
		"adminSecretRef": func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Provisioning.AdminSecretRef.Name = "other-admin" },
		"role":           func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Role = "dba_mon" },
		"passwordSecretRef": func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.PasswordSecretRef = &corev1.LocalObjectReference{Name: "dba-pw"}
		},
		"tls": func(s *v1alpha1.TsugaMySQLMonitoringSpec) { *s = myVerifyIdentitySpec() },
	} {
		spec := mySpec()
		mutate(&spec)
		if renderMyJob(t, spec).Name == base {
			t.Fatalf("changing %s did not change the job name", field)
		}
	}
	tlsBase := renderMyJob(t, myVerifyIdentitySpec()).Name
	for field, mutate := range map[string]func(*v1alpha1.TsugaMySQLMonitoringSpec){
		"tls.caFile":            func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.TLS.CAFile = "other.crt" },
		"tls.volume.secretName": func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.TLS.Volume.Secret.SecretName = "other-ca" },
	} {
		spec := myVerifyIdentitySpec()
		mutate(&spec)
		if renderMyJob(t, spec).Name == tlsBase {
			t.Fatalf("changing %s did not change the job name", field)
		}
	}
	spec := mySpec()
	spec.Resources = &corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}
	if renderMyJob(t, spec).Name != base {
		t.Fatal("changing resources changed the job name")
	}
}

func TestRenderMySQLSetupJobRequiresAdminSecret(t *testing.T) {
	spec := mySpec()
	spec.Provisioning.AdminSecretRef = nil
	if _, err := RenderMySQLSetupJob("orders-db", "orders", spec); err == nil {
		t.Fatal("want an error without adminSecretRef")
	}
}

// TestDumpMySQLSetupScript writes the setup Job script to
// $MYSQL_SETUP_SCRIPT_OUT for hack/test-mysql-setup.sh.
func TestDumpMySQLSetupScript(t *testing.T) {
	out := os.Getenv("MYSQL_SETUP_SCRIPT_OUT")
	if out == "" {
		t.Skip("MYSQL_SETUP_SCRIPT_OUT not set")
	}
	if err := os.WriteFile(out, []byte(mysqlSetupScript), 0o600); err != nil {
		t.Fatal(err)
	}
}
