package controller

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection"
)

const postgresGoldenPath = "testdata/postgres-golden.json"

var updateGolden = flag.Bool("update", false, "rewrite the golden snapshots")

var volatileKeys = map[string]bool{
	"resourceVersion":    true,
	"creationTimestamp":  true,
	"lastSyncedAt":       true,
	"lastTransitionTime": true,
}

func stripVolatile(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if volatileKeys[k] {
				delete(t, k)
				continue
			}
			t[k] = stripVolatile(val)
		}
	case []any:
		for i := range t {
			t[i] = stripVolatile(t[i])
		}
	}
	return v
}

func toSnapshotObject(t *testing.T, obj any) map[string]any {
	t.Helper()
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	stripVolatile(u)
	for _, field := range []string{"data", "stringData"} {
		if values, ok := u[field].(map[string]any); ok {
			for k := range values {
				values[k] = "<redacted>"
			}
		}
	}
	return u
}

func snapshotNamespaceObjects(t *testing.T, cl client.Client) []map[string]any {
	t.Helper()
	var out []map[string]any
	add := func(kind string, list client.ObjectList) {
		if err := cl.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
		_ = meta.EachListItem(list, func(o runtime.Object) error {
			u := toSnapshotObject(t, o)
			u["kind"] = kind
			out = append(out, u)
			return nil
		})
	}
	add("Secret", &corev1.SecretList{})
	add("ConfigMap", &corev1.ConfigMapList{})
	add("Job", &batchv1.JobList{})
	add("TsugaPostgresMonitoring", &v1alpha1.TsugaPostgresMonitoringList{})
	collectors := &unstructured.UnstructuredList{}
	collectors.SetGroupVersionKind(collectorGVK.GroupVersion().WithKind(collectorGVK.Kind + "List"))
	add(collectorGVK.Kind, collectors)

	key := func(m map[string]any) string {
		md, _ := m["metadata"].(map[string]any)
		return fmt.Sprint(m["kind"], "/", md["namespace"], "/", md["name"])
	}
	sort.Slice(out, func(i, j int) bool { return key(out[i]) < key(out[j]) })
	return out
}

type goldenStep struct {
	Step    string           `json:"step"`
	Objects []map[string]any `json:"objects"`
}

type goldenScenario struct {
	Name  string       `json:"name"`
	Steps []goldenStep `json:"steps"`
}

func snapshotStep(t *testing.T, cl client.Client, step string) goldenStep {
	t.Helper()
	return goldenStep{Step: step, Objects: snapshotNamespaceObjects(t, cl)}
}

func scenarioManagedJob(t *testing.T, condition batchv1.JobConditionType) goldenScenario {
	cl, r := newPGClient(t, newTestCluster(), newTestPG("managed"))
	reconcilePG(t, r)
	sc := goldenScenario{Name: "managed-job-" + string(condition)}
	sc.Steps = append(sc.Steps, snapshotStep(t, cl, "fresh"))
	finishJob(t, cl, setupJobs(t, cl)[0], condition)
	reconcilePG(t, r)
	sc.Steps = append(sc.Steps, snapshotStep(t, cl, "job-"+string(condition)))
	return sc
}

func scenarioSimple(t *testing.T, name string, pg *v1alpha1.TsugaPostgresMonitoring, objs ...client.Object) goldenScenario {
	all := append([]client.Object{newTestCluster(), pg}, objs...)
	cl, r := newPGClient(t, all...)
	reconcilePG(t, r)
	return goldenScenario{Name: name, Steps: []goldenStep{snapshotStep(t, cl, "reconciled")}}
}

func scenarioRoleConflictLoser(t *testing.T) goldenScenario {
	older := newTestPGNamed(pgKey.Namespace, pgKey.Name, pgT0, nil)
	newer := newTestPGNamed("warehouse", "inventory", pgT0.Add(time.Hour), nil)
	cl, r := newPGClient(t, newTestCluster(), older, newer)
	reconcilePGKey(t, r, client.ObjectKeyFromObject(newer))
	reconcilePGKey(t, r, pgKey)
	return goldenScenario{Name: "role-conflict", Steps: []goldenStep{snapshotStep(t, cl, "reconciled")}}
}

func scenarioAgentDisabled(t *testing.T) goldenScenario {
	cl := reconcilePGAfterConfigChange(t, func(s *v1alpha1.TsugaCollectorConfigSpec) {
		s.Agent.Enabled = ptr.To(false)
	})
	return goldenScenario{Name: "agent-disabled", Steps: []goldenStep{snapshotStep(t, cl, "reconciled")}}
}

func scenarioMissingClusterConfig(t *testing.T) goldenScenario {
	cl, r := newPGClient(t, newTestPG("managed"))
	_, _ = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: pgKey})
	return goldenScenario{Name: "missing-cluster-config", Steps: []goldenStep{snapshotStep(t, cl, "reconciled")}}
}

func scenarioTLS(t *testing.T) goldenScenario {
	pg := newTestPG("managed")
	pg.Spec.SSLMode = "verify-full"
	pg.Spec.TLS = &v1alpha1.PostgresTLSSpec{
		CAFile: "ca.crt", CertFile: "tls.crt", KeyFile: "tls.key",
		Volume: v1alpha1.DatabaseTLSVolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "pg-tls"}},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pg-tls", Namespace: pgKey.Namespace,
			Labels: map[string]string{collection.PostgresCredentialsSecretLabel: "true"},
		},
		Data: map[string][]byte{"ca.crt": []byte("ca"), "tls.crt": []byte("crt"), "tls.key": []byte("key")},
	}
	return scenarioSimple(t, "tls-verify-full", pg, tlsSecret)
}

func scenarioProjectedTLS(t *testing.T) goldenScenario {
	pg := newTestPG("managed")
	pg.Spec.SSLMode = "verify-full"
	pg.Spec.TLS = &v1alpha1.PostgresTLSSpec{
		CAFile: "ca.crt", CertFile: "tls.crt", KeyFile: "tls.key",
		Volume: v1alpha1.DatabaseTLSVolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
				LocalObjectReference: corev1.LocalObjectReference{Name: "pg-tls-projected"},
			}}},
		}},
	}
	tlsSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pg-tls-projected", Namespace: pgKey.Namespace,
			Labels: map[string]string{collection.PostgresCredentialsSecretLabel: "true"},
		},
		Data: map[string][]byte{"ca.crt": []byte("ca"), "tls.crt": []byte("crt"), "tls.key": []byte("key")},
	}
	return scenarioSimple(t, "tls-verify-full-projected", pg, tlsSecret)
}

func TestPostgresGolden(t *testing.T) {
	sidecar := newTestPG("manual")
	sidecar.Spec.Mode = collection.CollectorSidecar

	scenarios := []goldenScenario{
		scenarioManagedJob(t, batchv1.JobComplete),
		scenarioManagedJob(t, batchv1.JobFailed),
		scenarioSimple(t, "manual", newTestPG("manual")),
		scenarioSimple(t, "sidecar", sidecar),
		scenarioRoleConflictLoser(t),
		scenarioAgentDisabled(t),
		scenarioMissingClusterConfig(t),
		scenarioTLS(t),
		scenarioProjectedTLS(t),
	}
	got, err := json.MarshalIndent(scenarios, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	if *updateGolden {
		if err := os.WriteFile(postgresGoldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(postgresGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(got) {
		t.Fatalf("Postgres reconcile output differs from %s; rerun with -args -update only for an intended change", postgresGoldenPath)
	}
}
