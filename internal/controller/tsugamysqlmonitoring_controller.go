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

// TsugaMySQLMonitoringReconciler reconciles TsugaMySQLMonitoring into a
// deployment-mode OpenTelemetryCollector plus, in managed provisioning mode,
// the setup Job that creates the monitoring user and its grants. Of CRs that
// would set different passwords for one user on one server, only the oldest is
// reconciled. It only reads Secret metadata, to verify ownership and opt-in
// labels; pods get every credential through secretKeyRef.
type TsugaMySQLMonitoringReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
}

// mysqlEngine plugs TsugaMySQLMonitoring into dbReconciler.
var mysqlEngine = dbEngine[*v1alpha1.TsugaMySQLMonitoring]{
	Kind:             "TsugaMySQLMonitoring",
	CollectorSuffix:  "-mysql",
	OwnerLabel:       collection.MySQLMonitoringLabel,
	AdminLabel:       collection.MySQLAdminSecretLabel,
	CredentialsLabel: collection.MySQLCredentialsSecretLabel,
	UserNoun:         "user",
	NewObject:        func() *v1alpha1.TsugaMySQLMonitoring { return &v1alpha1.TsugaMySQLMonitoring{} },
	NewList:          func() client.ObjectList { return &v1alpha1.TsugaMySQLMonitoringList{} },
	Items: func(list client.ObjectList) []*v1alpha1.TsugaMySQLMonitoring {
		return ptrs(list.(*v1alpha1.TsugaMySQLMonitoringList).Items)
	},
	Target: func(my *v1alpha1.TsugaMySQLMonitoring) dbTarget {
		spec := collection.ResolveMySQL(my.Spec)
		t := dbTarget{
			Host:              spec.Host,
			Port:              spec.Port,
			User:              spec.Role,
			PasswordSecretRef: spec.PasswordSecretRef,
			PasswordSecret:    collection.MySQLPasswordSecretName(spec, my.Name),
			Manual:            spec.Provisioning.Mode == collection.ProvisioningManual,
			Sidecar:           spec.Mode == collection.CollectorSidecar,
			TLSSecretNames:    collection.MySQLTLSSecretNames(spec),
		}
		if spec.Provisioning.AdminSecretRef != nil {
			t.AdminSecretName = spec.Provisioning.AdminSecretRef.Name
		}
		return t
	},
	RenderMonitorSecret: collection.RenderMySQLMonitorSecret,
	RenderCollector: func(my *v1alpha1.TsugaMySQLMonitoring, image, agentEndpoint string) (*unstructured.Unstructured, error) {
		return collection.RenderMySQLCollector(my.Name, my.Namespace, collection.ResolveMySQL(my.Spec), image, agentEndpoint)
	},
	RenderSetupConfigMap: collection.RenderMySQLSetupConfigMap,
	RenderSetupJob: func(my *v1alpha1.TsugaMySQLMonitoring) (*batchv1.Job, error) {
		return collection.RenderMySQLSetupJob(my.Name, my.Namespace, collection.ResolveMySQL(my.Spec))
	},
}

//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugamysqlmonitorings,verbs=get;list;watch
//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugamysqlmonitorings/status,verbs=update
//+kubebuilder:rbac:groups=observability.tsuga.com,resources=tsugamysqlmonitorings/finalizers,verbs=update

func (r *TsugaMySQLMonitoringReconciler) db() *dbReconciler[*v1alpha1.TsugaMySQLMonitoring] {
	return &dbReconciler[*v1alpha1.TsugaMySQLMonitoring]{
		Client: r.Client, APIReader: r.APIReader, Scheme: r.Scheme, Engine: mysqlEngine,
	}
}

func (r *TsugaMySQLMonitoringReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return r.db().Reconcile(ctx, req)
}

// SetupWithManager registers the shared database monitoring controller for
// TsugaMySQLMonitoring.
func (r *TsugaMySQLMonitoringReconciler) SetupWithManager(mgr ctrl.Manager) error {
	db := r.db()
	return db.builder(mgr, "tsugamysqlmonitoring").Complete(db)
}
