package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection"
)

var myKey = types.NamespacedName{Name: "orders-db", Namespace: "orders"}

func newTestMySQL(mode string) *v1alpha1.TsugaMySQLMonitoring {
	return &v1alpha1.TsugaMySQLMonitoring{
		ObjectMeta: metav1.ObjectMeta{Name: myKey.Name, Namespace: myKey.Namespace, UID: "my-uid"},
		Spec: v1alpha1.TsugaMySQLMonitoringSpec{
			Host: "orders-db.orders.svc",
			Provisioning: v1alpha1.MySQLProvisioningSpec{
				Mode:           mode,
				AdminSecretRef: &corev1.LocalObjectReference{Name: "orders-db-admin"},
			},
		},
	}
}

func newTestMySQLAdminSecret(labels map[string]string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "orders-db-admin", Namespace: myKey.Namespace, Labels: labels,
	}}
}

func newMySQLClient(t *testing.T, objs ...client.Object) (client.Client, *TsugaMySQLMonitoringReconciler) {
	t.Helper()
	scheme := testScheme(t)
	if !hasObjectNamed(objs, "orders-db-admin") {
		objs = append(objs, newTestMySQLAdminSecret(map[string]string{collection.MySQLAdminSecretLabel: "true"}))
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.TsugaMySQLMonitoring{}, &v1alpha1.TsugaPostgresMonitoring{}, &batchv1.Job{}).
		WithInterceptorFuncs(applyAsCreateOrUpdate()).
		Build()
	return cl, &TsugaMySQLMonitoringReconciler{Client: cl, Scheme: scheme}
}

func hasObjectNamed(objs []client.Object, name string) bool {
	for _, o := range objs {
		if o.GetName() == name {
			return true
		}
	}
	return false
}

func reconcileMySQL(t *testing.T, r *TsugaMySQLMonitoringReconciler, key types.NamespacedName) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
}

func mysqlStatus(t *testing.T, cl client.Client, key types.NamespacedName) (*v1alpha1.TsugaMySQLMonitoring, *metav1.Condition) {
	t.Helper()
	got := &v1alpha1.TsugaMySQLMonitoring{}
	if err := cl.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, conditionReady)
	if cond == nil {
		t.Fatal("no Ready condition")
	}
	return got, cond
}

func mysqlSetupJobs(t *testing.T, cl client.Client, key types.NamespacedName) []batchv1.Job {
	t.Helper()
	jobs := &batchv1.JobList{}
	if err := cl.List(context.Background(), jobs, client.InNamespace(key.Namespace),
		client.MatchingLabels{collection.MySQLMonitoringLabel: key.Name}); err != nil {
		t.Fatal(err)
	}
	return jobs.Items
}

func mysqlCollectorExists(t *testing.T, cl client.Client, name types.NamespacedName) bool {
	t.Helper()
	collector := &unstructured.Unstructured{}
	collector.SetGroupVersionKind(collectorGVK)
	err := cl.Get(context.Background(), name, collector)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestMySQLReconcileManagedCreatesChildrenAndWaitsForJob(t *testing.T) {
	cl, r := newMySQLClient(t, newTestCluster(), newTestMySQL("managed"))
	reconcileMySQL(t, r, myKey)

	ctx := context.Background()
	if err := cl.Get(ctx, types.NamespacedName{Name: "orders-db-mysql-monitor", Namespace: "orders"}, &corev1.Secret{}); err != nil {
		t.Fatalf("monitor secret: %v", err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Name: "orders-db-mysql-setup", Namespace: "orders"}, &corev1.ConfigMap{}); err != nil {
		t.Fatalf("setup configmap: %v", err)
	}
	if !mysqlCollectorExists(t, cl, types.NamespacedName{Name: "orders-db-mysql", Namespace: "orders"}) {
		t.Fatal("collector orders-db-mysql missing")
	}
	jobs := mysqlSetupJobs(t, cl, myKey)
	if len(jobs) != 1 {
		t.Fatalf("want 1 setup job, got %d", len(jobs))
	}

	got, cond := mysqlStatus(t, cl, myKey)
	if cond.Status != metav1.ConditionFalse || cond.Reason != reasonProvisioningPending || got.Status.Phase != phasePending {
		t.Fatalf("want pending, got %s/%s phase %s", cond.Status, cond.Reason, got.Status.Phase)
	}

	finishJob(t, cl, jobs[0], batchv1.JobComplete)
	reconcileMySQL(t, r, myKey)
	got, cond = mysqlStatus(t, cl, myKey)
	if cond.Status != metav1.ConditionTrue || got.Status.Phase != phaseReady {
		t.Fatalf("want ready, got %s/%s phase %s", cond.Status, cond.Reason, got.Status.Phase)
	}
}

func TestMySQLReconcileRequiresAdminSecretOptIn(t *testing.T) {
	cl, r := newMySQLClient(t, newTestCluster(), newTestMySQL("managed"), newTestMySQLAdminSecret(nil))
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: myKey}); err == nil {
		t.Fatal("want an error for an admin Secret that did not opt in")
	}
	if n := len(mysqlSetupJobs(t, cl, myKey)); n != 0 {
		t.Fatalf("want no setup job, got %d", n)
	}
	got, cond := mysqlStatus(t, cl, myKey)
	if cond.Reason != reasonProvisioningFailed || got.Status.Phase != phaseError {
		t.Fatalf("want ProvisioningFailed/Error, got %s/%s", cond.Reason, got.Status.Phase)
	}
	if !strings.Contains(cond.Message, "observability.tsuga.com/mysql-admin=true") {
		t.Fatalf("message %q does not name the opt-in label", cond.Message)
	}
}

func TestMySQLReconcileRequiresCredentialsSecretOptIn(t *testing.T) {
	cases := map[string]func(*v1alpha1.TsugaMySQLMonitoring){
		"passwordSecretRef": func(cr *v1alpha1.TsugaMySQLMonitoring) {
			cr.Spec.PasswordSecretRef = &corev1.LocalObjectReference{Name: "orders-db-creds"}
		},
		"tls": func(cr *v1alpha1.TsugaMySQLMonitoring) {
			cr.Spec.SSLMode = "verify-identity"
			cr.Spec.TLS = &v1alpha1.MySQLTLSSpec{
				Volume: v1alpha1.DatabaseTLSVolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "orders-db-creds"}},
				CAFile: "ca.crt",
			}
		},
	}
	for name, configure := range cases {
		t.Run(name, func(t *testing.T) {
			cr := newTestMySQL("managed")
			configure(cr)
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "orders-db-creds", Namespace: myKey.Namespace}}
			cl, r := newMySQLClient(t, newTestCluster(), cr, secret)
			if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: myKey}); err == nil {
				t.Fatal("want an error for a Secret that did not opt in")
			}
			got, cond := mysqlStatus(t, cl, myKey)
			if cond.Reason != reasonProvisioningFailed || got.Status.Phase != phaseError {
				t.Fatalf("want ProvisioningFailed/Error, got %s/%s", cond.Reason, got.Status.Phase)
			}
			if !strings.Contains(cond.Message, "observability.tsuga.com/mysql-credentials=true") {
				t.Fatalf("message %q does not name the opt-in label", cond.Message)
			}
		})
	}
}

func TestMySQLReconcileManualSkipsProvisioning(t *testing.T) {
	cl, r := newMySQLClient(t, newTestCluster(), newTestMySQL("manual"))
	reconcileMySQL(t, r, myKey)

	if n := len(mysqlSetupJobs(t, cl, myKey)); n != 0 {
		t.Fatalf("manual mode created %d jobs", n)
	}
	err := cl.Get(context.Background(), types.NamespacedName{Name: "orders-db-mysql-setup", Namespace: "orders"}, &corev1.ConfigMap{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("manual mode should not render the setup configmap, got %v", err)
	}
	_, cond := mysqlStatus(t, cl, myKey)
	want := "provisioning is manual: create user otel_monitor with the password in secret orders-db-mysql-monitor"
	if cond.Status != metav1.ConditionTrue || cond.Message != want {
		t.Fatalf("got %s %q, want %q", cond.Status, cond.Message, want)
	}
}

func newTestMySQLNamed(ns, name string, created time.Time) *v1alpha1.TsugaMySQLMonitoring {
	my := newTestMySQL("managed")
	my.Namespace, my.Name, my.UID = ns, name, types.UID(ns+"/"+name)
	my.CreationTimestamp = metav1.NewTime(created)
	return my
}

func TestMySQLReconcileRoleConflict(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	older := newTestMySQLNamed("orders", "older", t0)
	older.Spec.Host = "orders-db.orders.svc"
	newer := newTestMySQLNamed("warehouse", "newer", t0.Add(time.Hour))
	newer.Spec.Host = "orders-db.orders.svc"
	adminOptIn := map[string]string{collection.MySQLAdminSecretLabel: "true"}
	adminOrders := newTestMySQLAdminSecret(adminOptIn)
	adminWarehouse := newTestMySQLAdminSecret(adminOptIn)
	adminWarehouse.Namespace = "warehouse"

	cl, r := newMySQLClient(t, newTestCluster(), older, newer, adminOrders, adminWarehouse)
	newerKey := client.ObjectKeyFromObject(newer)
	reconcileMySQL(t, r, client.ObjectKeyFromObject(older))
	reconcileMySQL(t, r, newerKey)

	got, cond := mysqlStatus(t, cl, newerKey)
	want := "user otel_monitor on orders-db.orders.svc:3306 is already used by TsugaMySQLMonitoring orders/older; set a distinct spec.role or share spec.passwordSecretRef"
	if cond.Reason != reasonRoleConflict || got.Status.Phase != phaseError || cond.Message != want {
		t.Fatalf("got %s phase %s %q", cond.Reason, got.Status.Phase, cond.Message)
	}
	if mysqlCollectorExists(t, cl, types.NamespacedName{Name: "newer-mysql", Namespace: "warehouse"}) {
		t.Fatal("the losing CR must have no collector")
	}
}

func TestMySQLAndPostgresSameHostDoNotConflict(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pg := newTestPGNamed("orders", "orders-pg", t0, func(s *v1alpha1.TsugaPostgresMonitoringSpec) {
		s.Host, s.Port, s.Role = "shared-db.shared.svc", 3306, "otel_monitor"
		s.Provisioning.Mode = "manual"
	})
	my := newTestMySQLNamed("warehouse", "warehouse-mysql", t0.Add(time.Hour))
	my.Spec.Host, my.Spec.Port, my.Spec.Role = "shared-db.shared.svc", 3306, "otel_monitor"
	my.Spec.Provisioning.Mode = "manual"

	cl, _ := newMySQLClient(t, newTestCluster(), pg, my)
	scheme := testScheme(t)
	pgR := &TsugaPostgresMonitoringReconciler{Client: cl, Scheme: scheme}
	myR := &TsugaMySQLMonitoringReconciler{Client: cl, Scheme: scheme}

	reconcilePGKey(t, pgR, client.ObjectKeyFromObject(pg))
	reconcileMySQL(t, myR, client.ObjectKeyFromObject(my))

	if _, cond := pgCondition(t, cl, client.ObjectKeyFromObject(pg)); cond.Reason == reasonRoleConflict || cond.Status != metav1.ConditionTrue {
		t.Fatalf("postgres: %s %q", cond.Reason, cond.Message)
	}
	if _, cond := mysqlStatus(t, cl, client.ObjectKeyFromObject(my)); cond.Reason == reasonRoleConflict || cond.Status != metav1.ConditionTrue {
		t.Fatalf("mysql: %s %q", cond.Reason, cond.Message)
	}
}

func TestMySQLReconcileSidecarHint(t *testing.T) {
	my := newTestMySQL("manual")
	my.Spec.Mode = collection.CollectorSidecar
	cl, r := newMySQLClient(t, newTestCluster(), my)
	reconcileMySQL(t, r, myKey)

	_, cond := mysqlStatus(t, cl, myKey)
	want := "; add the pod annotation sidecar.opentelemetry.io/inject: orders-db-mysql to the database pod template"
	if !strings.HasSuffix(cond.Message, want) {
		t.Fatalf("message %q does not end with %q", cond.Message, want)
	}
}
