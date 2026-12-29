package collection

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
)

const (
	// dbKeyFileMode lets the group read a mounted private key.
	dbKeyFileMode = int32(0o440)
	// dbPasswordKey is the key holding a password in the monitor Secret.
	dbPasswordKey = "password"
	// CollectorSidecar is the collector mode that runs in the database pod.
	CollectorSidecar = "sidecar"

	ProvisioningManaged = "managed"
	ProvisioningManual  = "manual"
)

// renderMonitorSecret returns the Opaque Secret holding the monitoring
// password under the key "password".
func renderMonitorSecret(secretName, namespace string, labels map[string]string, password string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
			Labels:    labels,
		},
		Type:       corev1.SecretTypeOpaque,
		StringData: map[string]string{dbPasswordKey: password},
	}
}

// renderSetupConfigMap returns the ConfigMap the setup Job mounts the
// provisioning SQL from.
func renderSetupConfigMap(cmName, namespace string, labels map[string]string, key, sql string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmName,
			Namespace: namespace,
			Labels:    labels,
		},
		Data: map[string]string{key: sql},
	}
}

// setupHash names the setup Job after everything that changes what it does,
// each field formatted with %v and NUL-terminated, then the setup SQL. Jobs
// are immutable, so a new name is how a changed input re-runs.
func setupHash(sql string, fields ...any) string {
	h := sha256.New()
	for _, f := range fields {
		_, _ = fmt.Fprintf(h, "%v\x00", f)
	}
	_, _ = h.Write([]byte(sql))
	return hex.EncodeToString(h.Sum(nil))[:10]
}

// setupJob is everything that differs between database setup Jobs.
type setupJob struct {
	Name, Namespace, Image, Script string
	Labels                         map[string]string
	UID                            int64
	Env                            []corev1.EnvVar
	Mounts                         []corev1.VolumeMount
	Volumes                        []corev1.Volume
	PodSecurityContext             *corev1.PodSecurityContext
}

// renderSetupJob wraps a setup script into a hardened, non-root Job that runs
// once with a bounded retry count and deadline.
func renderSetupJob(j setupJob) *batchv1.Job {
	backoffLimit := int32(3)
	deadline := int64(600)
	nonRoot, noEscalation, noToken, uid := true, false, false, j.UID
	return &batchv1.Job{
		TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      j.Name,
			Namespace: j.Namespace,
			Labels:    j.Labels,
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          &backoffLimit,
			ActiveDeadlineSeconds: &deadline,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: j.Labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: &noToken,
					SecurityContext:              j.PodSecurityContext,
					Containers: []corev1.Container{{
						Name:    "setup",
						Image:   j.Image,
						Command: []string{"/bin/sh", "-c", j.Script},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						Env:          j.Env,
						VolumeMounts: j.Mounts,
						SecurityContext: &corev1.SecurityContext{
							RunAsNonRoot:             &nonRoot,
							RunAsUser:                &uid,
							AllowPrivilegeEscalation: &noEscalation,
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
							SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
						},
					}},
					Volumes: j.Volumes,
				},
			},
		},
	}
}

// tlsSecretNames returns the Secrets a TLS volume mounts, directly or through
// a projected volume.
func tlsSecretNames(v v1alpha1.DatabaseTLSVolumeSource) []string {
	var names []string
	if s := v.Secret; s != nil {
		names = append(names, s.SecretName)
	}
	if p := v.Projected; p != nil {
		for _, src := range p.Sources {
			if src.Secret != nil {
				names = append(names, src.Secret.Name)
			}
		}
	}
	return names
}

// tlsVolumeAndMount returns the volume carrying the TLS files and its
// read-only mount. A mounted key gets mode 0440 unless the user chose one, so
// the collector group can read it.
func tlsVolumeAndMount(v v1alpha1.DatabaseTLSVolumeSource, volumeName, mountPath string, keyFile bool) (*corev1.Volume, *corev1.VolumeMount) {
	vs := corev1.VolumeSource{
		Secret:    v.Secret.DeepCopy(),
		ConfigMap: v.ConfigMap.DeepCopy(),
		Projected: v.Projected.DeepCopy(),
		CSI:       v.CSI.DeepCopy(),
	}
	if keyFile {
		mode := dbKeyFileMode
		switch {
		case vs.Secret != nil && vs.Secret.DefaultMode == nil:
			vs.Secret.DefaultMode = &mode
		case vs.ConfigMap != nil && vs.ConfigMap.DefaultMode == nil:
			vs.ConfigMap.DefaultMode = &mode
		case vs.Projected != nil && vs.Projected.DefaultMode == nil:
			vs.Projected.DefaultMode = &mode
		}
	}
	return &corev1.Volume{Name: volumeName, VolumeSource: vs},
		&corev1.VolumeMount{Name: volumeName, MountPath: mountPath, ReadOnly: true}
}

// dbCollectorParams is everything that differs between database collectors.
// Config is the parsed collector config; Env is the already-built env list.
type dbCollectorParams struct {
	Name, Namespace, Suffix, Mode, Image string
	Config                               map[string]interface{}
	Env                                  []interface{}
	Resources                            *corev1.ResourceRequirements
	NodeSelector                         map[string]string
	Tolerations                          []corev1.Toleration
	ExtraExtensions                      *apiextensionsv1.JSON
	ServiceExtensions                    []string
	Volume                               *corev1.Volume
	Mount                                *corev1.VolumeMount
	FSGroup                              *int64
}

// renderDBCollector wraps a database collector config into an
// OpenTelemetryCollector named Name+Suffix: user extensions, image, pod
// fields, resources, fsGroup, placement, the optional TLS volume, and sidecar
// hardening when Mode is "sidecar".
func renderDBCollector(p dbCollectorParams) (*unstructured.Unstructured, error) {
	extensions, err := decodeExtras("extraExtensions", p.ExtraExtensions)
	if err != nil {
		return nil, err
	}
	if err := addExtras(p.Config, "extensions", "extension", extensions); err != nil {
		return nil, err
	}
	if len(p.ServiceExtensions) > 0 {
		service := nestedMap(p.Config, "service")
		service["extensions"] = appendMissing(sliceOf(service["extensions"]), p.ServiceExtensions)
	}
	collectorSpec := defaultCollectorPodFields()
	maps.Copy(collectorSpec, map[string]interface{}{
		"mode":     p.Mode,
		"replicas": int64(1),
		"image":    cmp.Or(p.Image, defaultAgentImage),
		"config":   p.Config,
		"env":      p.Env,
	})
	if p.Resources != nil {
		resources, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p.Resources)
		if err != nil {
			return nil, fmt.Errorf("convert resources: %w", err)
		}
		collectorSpec["resources"] = resources
	}
	if p.FSGroup != nil {
		collectorSpec["podSecurityContext"].(map[string]interface{})["fsGroup"] = *p.FSGroup
	}
	placement, err := podPlacement(v1alpha1.CollectorPodSpec{NodeSelector: p.NodeSelector, Tolerations: p.Tolerations}, v1alpha1.TsugaCollectorConfigSpec{})
	if err != nil {
		return nil, err
	}
	collector := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": collectorAPIVersion,
		"kind":       collectorKind,
		"metadata": map[string]interface{}{
			"name":      p.Name + p.Suffix,
			"namespace": p.Namespace,
		},
		"spec": collectorSpec,
	}}
	if p.Volume != nil {
		volumeObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p.Volume)
		if err != nil {
			return nil, fmt.Errorf("convert tls volume: %w", err)
		}
		mountObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p.Mount)
		if err != nil {
			return nil, fmt.Errorf("convert tls volume mount: %w", err)
		}
		_ = unstructured.SetNestedSlice(collector.Object, []interface{}{volumeObj}, "spec", "volumes")
		_ = unstructured.SetNestedSlice(collector.Object, []interface{}{mountObj}, "spec", "volumeMounts")
	}
	if p.Mode == CollectorSidecar {
		hardenSidecar(collector.Object)
	}
	for key, value := range placement {
		_ = unstructured.SetNestedField(collector.Object, value, "spec", key)
	}
	return collector, nil
}

// hardenSidecar adapts a rendered collector to sidecar injection, which
// copies only container-level fields into the database pod. The pod security
// context moves onto the container, and the password Secret is optional, so a
// deleted resource cannot keep the database pod from restarting.
func hardenSidecar(collector map[string]interface{}) {
	unstructured.RemoveNestedField(collector, "spec", "replicas")
	moveSecurityContextToContainer(collector["spec"].(map[string]interface{}))
	env, _, _ := unstructured.NestedSlice(collector, "spec", "env")
	for _, e := range env {
		if ref, ok, _ := unstructured.NestedMap(e.(map[string]interface{}), "valueFrom", "secretKeyRef"); ok {
			ref["optional"] = true
			_ = unstructured.SetNestedMap(e.(map[string]interface{}), ref, "valueFrom", "secretKeyRef")
		}
	}
	_ = unstructured.SetNestedSlice(collector, env, "spec", "env")
}

// moveSecurityContextToContainer replaces the default pod security context,
// which sidecar injection drops, with the same settings on the container.
func moveSecurityContextToContainer(spec map[string]interface{}) {
	delete(spec, "podSecurityContext")
	_ = unstructured.SetNestedField(spec, true, "securityContext", "runAsNonRoot")
	_ = unstructured.SetNestedField(spec, "RuntimeDefault", "securityContext", "seccompProfile", "type")
}

// nodeNameEnv sets K8S_NODE_NAME to the pod's node, which the collector's
// resource processor stamps on every metric.
func nodeNameEnv() map[string]interface{} {
	return map[string]interface{}{
		"name": "K8S_NODE_NAME",
		"valueFrom": map[string]interface{}{
			"fieldRef": map[string]interface{}{"fieldPath": "spec.nodeName"},
		},
	}
}

// passwordEnv sets env to the password in secret.
func passwordEnv(env, secret string) map[string]interface{} {
	return map[string]interface{}{
		"name": env,
		"valueFrom": map[string]interface{}{
			"secretKeyRef": map[string]interface{}{"name": secret, "key": dbPasswordKey},
		},
	}
}

func secretEnv(name, secret, key string) corev1.EnvVar {
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret},
			Key:                  key,
		},
	}}
}
