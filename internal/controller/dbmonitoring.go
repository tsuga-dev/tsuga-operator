package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
	"github.com/tsuga-dev/tsuga-operator/internal/collection"
)

// setupJobRecreateDelay gives a deleted setup Job or collector time to leave
// the API server before one with the same name is created again.
const setupJobRecreateDelay = 2 * time.Second

// dbObject is a database monitoring CR: a CollectionStatus behind a client.Object.
type dbObject interface {
	client.Object
	GetCollectionStatus() *v1alpha1.CollectionStatus
}

// dbTarget is the engine-neutral view of a resolved spec.
type dbTarget struct {
	Host              string
	Port              int32
	User              string
	PasswordSecretRef *corev1.LocalObjectReference
	PasswordSecret    string
	Manual, Sidecar   bool
	AdminSecretName   string
	TLSSecretNames    []string
}

// dbEngine describes one database engine to dbReconciler: its CR type, labels,
// the noun for its monitoring user in messages, and its render functions.
type dbEngine[T dbObject] struct {
	Kind, CollectorSuffix, OwnerLabel, AdminLabel, CredentialsLabel, UserNoun string

	NewObject            func() T
	NewList              func() client.ObjectList
	Items                func(client.ObjectList) []T
	Target               func(T) dbTarget
	RenderMonitorSecret  func(name, namespace string) *corev1.Secret
	RenderCollector      func(obj T, image, agentEndpoint string) (*unstructured.Unstructured, error)
	RenderSetupConfigMap func(name, namespace string) *corev1.ConfigMap
	RenderSetupJob       func(obj T) (*batchv1.Job, error)
}

// dbReconciler reconciles a database monitoring CR into an
// OpenTelemetryCollector plus, in managed provisioning mode, the setup Job
// that creates the monitoring user. Of CRs that would set different passwords
// for one user on one server, only the oldest is reconciled. It only reads
// Secret metadata, to verify ownership and opt-in labels; pods get every
// credential through secretKeyRef.
type dbReconciler[T dbObject] struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Engine    dbEngine[T]
}

func (r *dbReconciler[T]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := r.Engine.NewObject()
	if err := r.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cluster := &v1alpha1.TsugaCollectorConfig{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterConfigName}, cluster); err != nil {
		return r.fail(ctx, obj, reasonClusterConfigMissing, err)
	}
	clusterCfg := collection.ResolveCollector(cluster.Spec)
	if !collection.AgentEnabled(clusterCfg) {
		return r.retireCollector(ctx, obj, reasonAgentDisabled,
			"the cluster config disables the node agent, which database monitoring exports to")
	}
	port := collection.AgentOTLPPort(clusterCfg, "grpc")
	target := r.Engine.Target(obj)

	all := r.Engine.NewList()
	if err := r.List(ctx, all); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	if winner, found := r.conflictWinner(obj, r.Engine.Items(all)); found {
		return r.yieldToWinner(ctx, obj, target, winner)
	}

	passwordSecret := target.PasswordSecret
	if err := r.checkCollectorSecrets(ctx, obj.GetNamespace(), target); err != nil {
		return r.fail(ctx, obj, reasonProvisioningFailed, err)
	}
	secretCreated := false
	if target.PasswordSecretRef == nil {
		// ponytail: Create on every reconcile; on AlreadyExists, createIfAbsent
		// checks ownership with a metadata-only Get. RBAC cannot scope get to
		// metadata, so the manager holds cluster-wide Secret get for this.
		var err error
		secretCreated, err = r.createIfAbsent(ctx, obj, r.Engine.RenderMonitorSecret(obj.GetName(), obj.GetNamespace()))
		if err != nil {
			return r.fail(ctx, obj, reasonApplyFailed, err)
		}
	}

	var job *batchv1.Job
	if !target.Manual {
		var err error
		job, err = r.Engine.RenderSetupJob(obj)
		if err != nil {
			return r.fail(ctx, obj, reasonRenderFailed, err)
		}
		if err := r.checkSecretLabel(ctx, obj.GetNamespace(), target.AdminSecretName,
			r.Engine.AdminLabel, "admin", "adminSecretRef"); err != nil {
			return r.fail(ctx, obj, reasonProvisioningFailed, err)
		}
		// A new monitor Secret means a new password. A Job that already ran set
		// the old one, so it is deleted and recreated to run ALTER USER again.
		//
		// ponytail: a crash or a failed Delete between the Secret Create and
		// this Delete still drops the re-run; recovery is deleting the
		// Secret again. A durable rotation marker closes it if that ever
		// bites.
		if secretCreated {
			deleted, err := r.deleteJob(ctx, obj, job)
			if err != nil {
				return r.fail(ctx, obj, reasonApplyFailed, err)
			}
			if deleted {
				return ctrl.Result{RequeueAfter: setupJobRecreateDelay}, nil
			}
		}
	}

	collector, err := r.Engine.RenderCollector(obj,
		clusterCfg.Image, agentOTLPGRPCEndpoint(clusterCfg.CollectorNamespace, port))
	if err != nil {
		return r.fail(ctx, obj, reasonRenderFailed, err)
	}
	if deleted, err := deleteOnModeChange(ctx, r.Client, obj, collector); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	} else if deleted {
		return ctrl.Result{RequeueAfter: setupJobRecreateDelay}, nil
	}
	if err := r.apply(ctx, obj, collector); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	managed := make([]string, 0, 4)
	if target.PasswordSecretRef == nil {
		managed = append(managed, passwordSecret)
	}
	managed = append(managed, collector.GetName())
	var sidecarHint string
	if target.Sidecar {
		sidecarHint = fmt.Sprintf("; add the pod annotation sidecar.opentelemetry.io/inject: %s to the database pod template", collector.GetName())
	}

	if target.Manual {
		if err := r.deleteStaleJobs(ctx, obj, ""); err != nil {
			return r.fail(ctx, obj, reasonApplyFailed, err)
		}
		if err := r.deleteOwnedSetupConfigMap(ctx, obj); err != nil {
			return r.fail(ctx, obj, reasonApplyFailed, err)
		}
		return r.syncStatus(ctx, obj, managed, true, reasonReconciled, fmt.Sprintf(
			"provisioning is manual: create %s %s with the password in secret %s%s", r.Engine.UserNoun, target.User, passwordSecret, sidecarHint))
	}

	cm := r.Engine.RenderSetupConfigMap(obj.GetName(), obj.GetNamespace())
	if err := r.apply(ctx, obj, cm); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	managed = append(managed, cm.Name, job.Name)

	created, err := r.createIfAbsent(ctx, obj, job)
	if err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	if !created {
		if err := r.Get(ctx, client.ObjectKeyFromObject(job), job); err != nil {
			return r.fail(ctx, obj, reasonApplyFailed, err)
		}
	}
	if err := r.deleteStaleJobs(ctx, obj, job.Name); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}

	ready, reason, message := setupJobOutcome(job, r.Engine.UserNoun, target.User, passwordSecret)
	return r.syncStatus(ctx, obj, managed, ready, reason, message+sidecarHint)
}

// agentOTLPGRPCEndpoint is the OTLP/gRPC address of the tsuga-agent Service,
// which the database collectors forward to.
func agentOTLPGRPCEndpoint(collectorNamespace string, port int32) string {
	return fmt.Sprintf("%s.%s.svc.cluster.local:%d", agentCollectorServiceName, collectorNamespace, port)
}

// retireCollector deletes the owned collector, since it has no agent to
// forward to, and reports Ready=False. The Secret and setup Job are left
// alone: they are inert without the collector.
func (r *dbReconciler[T]) retireCollector(ctx context.Context, obj T, reason, message string) (ctrl.Result, error) {
	if err := r.deleteOwnedCollector(ctx, obj); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	return r.syncStatus(ctx, obj, nil, false, reason, message)
}

// yieldToWinner stops obj from touching a user another CR owns: no collector
// and no setup Job, so obj never overwrites the winner's password. The Secret
// is kept, so obj resumes cleanly once the conflict is gone.
func (r *dbReconciler[T]) yieldToWinner(ctx context.Context, obj T, target dbTarget, winner T) (ctrl.Result, error) {
	if err := r.deleteOwnedCollector(ctx, obj); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	if err := r.deleteStaleJobs(ctx, obj, ""); err != nil {
		return r.fail(ctx, obj, reasonApplyFailed, err)
	}
	return r.syncStatus(ctx, obj, nil, false, reasonRoleConflict, fmt.Sprintf(
		"%s %s on %s:%d is already used by %s %s/%s; set a distinct spec.role or share spec.passwordSecretRef",
		r.Engine.UserNoun, target.User, target.Host, target.Port, r.Engine.Kind, winner.GetNamespace(), winner.GetName()))
}

func (r *dbReconciler[T]) deleteOwnedCollector(ctx context.Context, obj T) error {
	collector := &unstructured.Unstructured{}
	collector.SetGroupVersionKind(collectorGVK)
	key := types.NamespacedName{Name: obj.GetName() + r.Engine.CollectorSuffix, Namespace: obj.GetNamespace()}
	if err := r.Get(ctx, key, collector); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(collector, obj) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, collector))
}

// serverKey identifies the user t manages. A single-label host is a Service
// in namespace, so it is qualified with it, and the .svc and
// .svc.cluster.local suffixes are dropped. Other DNS names for one server are
// not matched. Rivals are listed per CR type, so the key omits the engine.
func serverKey(namespace string, t dbTarget) string {
	host := strings.ToLower(t.Host)
	if !strings.Contains(host, ".") {
		host += "." + namespace
	}
	host = strings.TrimSuffix(strings.TrimSuffix(host, ".svc.cluster.local"), ".svc")
	return fmt.Sprintf("%s:%d/%s", host, t.Port, t.User)
}

func (r *dbReconciler[T]) serverKey(obj T) string {
	return serverKey(obj.GetNamespace(), r.Engine.Target(obj))
}

// conflictWinner returns the CR that owns self's user on self's server, and
// false when self does. CRs in one namespace naming the same passwordSecretRef
// set the same password, so they do not conflict. The oldest CR wins, ties
// broken by namespace/name.
func (r *dbReconciler[T]) conflictWinner(self T, all []T) (T, bool) {
	key := r.serverKey(self)
	var winner T
	found := false
	for _, other := range all {
		if other.GetDeletionTimestamp() != nil ||
			(other.GetNamespace() == self.GetNamespace() && other.GetName() == self.GetName()) ||
			r.sharePasswordSecret(self, other) ||
			r.serverKey(other) != key {
			continue
		}
		if !found || olderDBObject(other, winner) {
			winner, found = other, true
		}
	}
	if !found || olderDBObject(self, winner) {
		var none T
		return none, false
	}
	return winner, true
}

func (r *dbReconciler[T]) sharePasswordSecret(a, b T) bool {
	refA, refB := r.Engine.Target(a).PasswordSecretRef, r.Engine.Target(b).PasswordSecretRef
	return a.GetNamespace() == b.GetNamespace() && refA != nil && refB != nil && refA.Name == refB.Name
}

func olderDBObject(a, b client.Object) bool {
	ta, tb := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !ta.Equal(&tb) {
		return ta.Before(&tb)
	}
	return a.GetNamespace()+"/"+a.GetName() < b.GetNamespace()+"/"+b.GetName()
}

// setupJobOutcome maps the setup Job's terminal condition onto the Ready
// condition. A Job with no terminal condition yet is pending. userNoun names
// the monitoring user in the failure hint ("role" for Postgres).
func setupJobOutcome(job *batchv1.Job, userNoun, user, passwordSecret string) (bool, string, string) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return true, reasonReconciled, fmt.Sprintf("setup job %s completed", job.Name)
		case batchv1.JobFailed:
			return false, reasonProvisioningFailed, fmt.Sprintf(
				"setup job %s failed: see kubectl logs -n %s job/%s (if %s %s already exists and was not created by the operator, the password in secret %s must match it)",
				job.Name, job.Namespace, job.Name, userNoun, user, passwordSecret)
		}
	}
	return false, reasonProvisioningPending, fmt.Sprintf("setup job %s has not completed yet", job.Name)
}

// reader is APIReader when set, else the cached client.
func (r *dbReconciler[T]) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// apply reads through APIReader because ConfigMaps are not watched.
func (r *dbReconciler[T]) apply(ctx context.Context, owner T, obj client.Object) error {
	return applyControlled(ctx, r.Client, r.reader(), r.Scheme, owner, obj)
}

// createIfAbsent creates obj owned by owner and reports whether it was created.
// An object that already exists is left untouched.
func (r *dbReconciler[T]) createIfAbsent(ctx context.Context, owner T, obj client.Object) (bool, error) {
	if err := controllerutil.SetControllerReference(owner, obj, r.Scheme); err != nil {
		return false, err
	}
	err := r.Create(ctx, obj)
	if apierrors.IsAlreadyExists(err) {
		existing := obj.DeepCopyObject().(client.Object)
		if _, secret := obj.(*corev1.Secret); secret && r.APIReader != nil {
			metadata := &metav1.PartialObjectMetadata{}
			metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
			existing = metadata
		}
		if getErr := r.reader().Get(ctx, client.ObjectKeyFromObject(obj), existing); getErr != nil {
			return false, fmt.Errorf("checking existing %T %s/%s: %w", obj, obj.GetNamespace(), obj.GetName(), getErr)
		}
		if !metav1.IsControlledBy(existing, owner) {
			return false, fmt.Errorf("%T %s/%s already exists without a controller reference to %s %s", obj, obj.GetNamespace(), obj.GetName(), r.Engine.Kind, owner.GetName())
		}
		return false, nil
	}
	return err == nil, err
}

// checkCollectorSecrets requires the credentials opt-in label on every Secret
// the spec hands the collector: passwordSecretRef and the TLS volume's Secrets.
func (r *dbReconciler[T]) checkCollectorSecrets(ctx context.Context, namespace string, target dbTarget) error {
	if target.PasswordSecretRef != nil {
		if err := r.checkSecretLabel(ctx, namespace, target.PasswordSecretRef.Name,
			r.Engine.CredentialsLabel, "password", "passwordSecretRef"); err != nil {
			return err
		}
	}
	for _, name := range target.TLSSecretNames {
		if err := r.checkSecretLabel(ctx, namespace, name,
			r.Engine.CredentialsLabel, "tls", "tls.volume"); err != nil {
			return err
		}
	}
	return nil
}

// checkSecretLabel requires a Secret named in field to opt in with label=true;
// noun names the Secret in errors.
// Only metadata is read. Secrets are not watched, so adding the label is
// picked up on the error backoff requeue.
func (r *dbReconciler[T]) checkSecretLabel(ctx context.Context, namespace, name, label, noun, field string) error {
	metadata := &metav1.PartialObjectMetadata{}
	metadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Secret"))
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, metadata); err != nil {
		return fmt.Errorf("%s secret %s/%s: %w", noun, namespace, name, err)
	}
	if metadata.Labels[label] != "true" {
		return fmt.Errorf("%s secret %s/%s must be labeled %s=true to be used as %s",
			noun, namespace, name, label, field)
	}
	return nil
}

// deleteJob deletes a Job and its pods, reporting whether it existed.
func (r *dbReconciler[T]) deleteJob(ctx context.Context, owner T, job *batchv1.Job) (bool, error) {
	existing := &batchv1.Job{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(job), existing); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if !metav1.IsControlledBy(existing, owner) {
		return false, fmt.Errorf("job %s/%s already exists without a controller reference to %s %s", job.Namespace, job.Name, r.Engine.Kind, owner.GetName())
	}
	err := r.Delete(ctx, existing, client.PropagationPolicy(metav1.DeletePropagationBackground))
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// deleteStaleJobs removes setup Jobs this CR controls whose name differs
// from current, i.e. Jobs rendered from other inputs.
func (r *dbReconciler[T]) deleteStaleJobs(ctx context.Context, owner T, current string) error {
	jobs := &batchv1.JobList{}
	if err := r.List(ctx, jobs, client.InNamespace(owner.GetNamespace()),
		client.MatchingLabels{r.Engine.OwnerLabel: owner.GetName()}); err != nil {
		return err
	}
	for i := range jobs.Items {
		j := &jobs.Items[i]
		if j.Name == current || !metav1.IsControlledBy(j, owner) {
			continue
		}
		if _, err := r.deleteJob(ctx, owner, j); err != nil {
			return err
		}
	}
	return nil
}

func (r *dbReconciler[T]) deleteOwnedSetupConfigMap(ctx context.Context, owner T) error {
	cm := r.Engine.RenderSetupConfigMap(owner.GetName(), owner.GetNamespace())
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(cm, owner) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, cm))
}

// syncStatus writes the status only when it differs on a meaningful field,
// so a steady-state reconcile does not retrigger the For() watch.
func (r *dbReconciler[T]) syncStatus(ctx context.Context, obj T, managed []string, ready bool, reason, message string) (ctrl.Result, error) {
	status := obj.GetCollectionStatus()
	phase := phaseReady
	switch {
	case reason == reasonProvisioningPending:
		phase = phasePending
	case !ready:
		phase = phaseError
	}
	desired := v1alpha1.CollectionStatus{
		Phase:              phase,
		Message:            message,
		ObservedGeneration: obj.GetGeneration(),
		ManagedResources:   managed,
		Conditions:         slices.Clone(status.Conditions),
	}
	setReady(&desired, obj.GetGeneration(), ready, reason, message)
	if collectionStatusEqual(*status, desired) {
		return ctrl.Result{}, nil
	}
	now := metav1.Now()
	desired.LastSyncedAt = &now
	*status = desired
	return ctrl.Result{}, r.Status().Update(ctx, obj)
}

func (r *dbReconciler[T]) fail(ctx context.Context, obj T, reason string, cause error) (ctrl.Result, error) {
	status := obj.GetCollectionStatus()
	status.Phase = phaseError
	status.Message = cause.Error()
	setReady(status, obj.GetGeneration(), false, reason, cause.Error())
	if err := r.Status().Update(ctx, obj); err != nil {
		logf.FromContext(ctx).Error(err, "failed to record Error status", "reason", reason)
	}
	return ctrl.Result{}, cause
}

// builder watches the owned collector and setup Jobs, and requeues the CRs
// sharing a user on one server when any of them changes, so a loser takes
// over once the winner is deleted or moves. Secrets and ConfigMaps are not
// watched: owning Secrets would cache every Secret in the cluster, and both
// are recreated on the CR's next reconcile anyway.
func (r *dbReconciler[T]) builder(mgr ctrl.Manager, name string) *builder.Builder {
	collector := &unstructured.Unstructured{}
	collector.SetGroupVersionKind(collectorGVK)
	return ctrl.NewControllerManagedBy(mgr).
		For(r.Engine.NewObject()).
		Owns(collector).
		Owns(&batchv1.Job{}).
		Watches(&v1alpha1.TsugaCollectorConfig{}, handler.EnqueueRequestsFromMapFunc(r.clusterConfigToDependents)).
		Watches(r.Engine.NewObject(), handler.EnqueueRequestsFromMapFunc(r.sameServerDependents)).
		Named(name)
}

func (r *dbReconciler[T]) clusterConfigToDependents(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetName() != clusterConfigName {
		return nil
	}
	list := r.Engine.NewList()
	if err := r.List(ctx, list); err != nil {
		logf.FromContext(ctx).Error(err, "clusterConfigToDependents: failed to list "+r.Engine.Kind+"s")
		return nil
	}
	items := r.Engine.Items(list)
	reqs := make([]reconcile.Request, 0, len(items))
	for _, item := range items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(item)})
	}
	return reqs
}

// sameServerDependents enqueues the other CRs sharing obj's server key.
// A delete event carries the last state, and the map handler maps both the
// old and new object on update, so rivals on a host obj left are requeued.
func (r *dbReconciler[T]) sameServerDependents(ctx context.Context, obj client.Object) []reconcile.Request {
	self, ok := obj.(T)
	if !ok {
		return nil
	}
	list := r.Engine.NewList()
	if err := r.List(ctx, list); err != nil {
		logf.FromContext(ctx).Error(err, "sameServerDependents: failed to list "+r.Engine.Kind+"s")
		return nil
	}
	key := r.serverKey(self)
	var reqs []reconcile.Request
	for _, other := range r.Engine.Items(list) {
		if (other.GetNamespace() == self.GetNamespace() && other.GetName() == self.GetName()) ||
			r.serverKey(other) != key {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(other)})
	}
	return reqs
}

// ptrs returns a pointer to each element of s.
func ptrs[T any](s []T) []*T {
	out := make([]*T, len(s))
	for i := range s {
		out[i] = &s[i]
	}
	return out
}
