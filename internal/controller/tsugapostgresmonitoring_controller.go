package controller

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection"
)

// TsugaPostgresMonitoringReconciler reconciles TsugaPostgresMonitoring into a
// deployment-mode OpenTelemetryCollector plus, in managed provisioning mode,
// the setup Job that creates the monitoring role and the otel functions. Of
// CRs that would set different passwords for one role on one server, only the
// oldest is reconciled. It only reads Secret metadata, to verify ownership and
// opt-in labels; pods get every credential through secretKeyRef.
type TsugaPostgresMonitoringReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

// postgresEngine plugs TsugaPostgresMonitoring into dbReconciler.
var postgresEngine = dbEngine[*v1alpha1.TsugaPostgresMonitoring]{
	Kind:             "TsugaPostgresMonitoring",
	CollectorSuffix:  "-pg",
	OwnerLabel:       collection.PostgresMonitoringLabel,
	AdminLabel:       collection.PostgresAdminSecretLabel,
	CredentialsLabel: collection.PostgresCredentialsSecretLabel,
	UserNoun:         "role",
	NewObject:        func() *v1alpha1.TsugaPostgresMonitoring { return &v1alpha1.TsugaPostgresMonitoring{} },
	NewList:          func() client.ObjectList { return &v1alpha1.TsugaPostgresMonitoringList{} },
	Items: func(list client.ObjectList) []*v1alpha1.TsugaPostgresMonitoring {
		return ptrs(list.(*v1alpha1.TsugaPostgresMonitoringList).Items)
	},
	Target: func(pg *v1alpha1.TsugaPostgresMonitoring) dbTarget {
		spec := collection.ResolvePostgres(pg.Spec)
		t := dbTarget{
			Host:              spec.Host,
			Port:              spec.Port,
			User:              spec.Role,
			PasswordSecretRef: spec.PasswordSecretRef,
			PasswordSecret:    collection.PostgresPasswordSecretName(spec, pg.Name),
			Manual:            spec.Provisioning.Mode == collection.ProvisioningManual,
			Sidecar:           spec.Mode == collection.CollectorSidecar,
			TLSSecretNames:    collection.PostgresTLSSecretNames(spec),
		}
		if spec.Provisioning.AdminSecretRef != nil {
			t.AdminSecretName = spec.Provisioning.AdminSecretRef.Name
		}
		return t
	},
	RenderMonitorSecret: collection.RenderPostgresMonitorSecret,
	RenderCollector: func(pg *v1alpha1.TsugaPostgresMonitoring, image, agentEndpoint string) (*unstructured.Unstructured, error) {
		return collection.RenderPostgresCollector(pg.Name, pg.Namespace, collection.ResolvePostgres(pg.Spec), image, agentEndpoint)
	},
	RenderSetupConfigMap: collection.RenderPostgresSetupConfigMap,
	RenderSetupJob: func(pg *v1alpha1.TsugaPostgresMonitoring) (*batchv1.Job, error) {
		return collection.RenderPostgresSetupJob(pg.Name, pg.Namespace, collection.ResolvePostgres(pg.Spec))
	},
}

//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugapostgresmonitorings,verbs=get;list;watch
//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugapostgresmonitorings/status,verbs=update
//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugapostgresmonitorings/finalizers,verbs=update
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups="",resources=secrets,verbs=create;get
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=create;delete;get;patch

func (r *TsugaPostgresMonitoringReconciler) db() *dbReconciler[*v1alpha1.TsugaPostgresMonitoring] {
	return &dbReconciler[*v1alpha1.TsugaPostgresMonitoring]{
		Client: r.Client, APIReader: r.APIReader, Scheme: r.Scheme, Engine: postgresEngine,
	}
}

func (r *TsugaPostgresMonitoringReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.db().Reconcile(ctx, req)
}

// SetupWithManager registers the shared database monitoring controller for
// TsugaPostgresMonitoring.
func (r *TsugaPostgresMonitoringReconciler) SetupWithManager(mgr ctrl.Manager) error {
	db := r.db()
	return db.builder(mgr, "tsugapostgresmonitoring").Complete(db)
}
