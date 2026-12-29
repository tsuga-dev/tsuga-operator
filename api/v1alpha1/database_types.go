package v1alpha1

import corev1 "k8s.io/api/core/v1"

// DatabaseTLSVolumeSource is the volume that carries the TLS files. Exactly one
// source is set. Every Secret it mounts, directly or projected, must carry the
// engine's credentials label (`observability.tsuga.com/postgres-credentials`
// or `observability.tsuga.com/mysql-credentials`), so creating the resource
// cannot hand another Secret in the namespace to the collector.
// +kubebuilder:validation:XValidation:rule="[has(self.secret), has(self.configMap), has(self.projected), has(self.csi)].filter(x, x).size() == 1",message="exactly one of secret, configMap, projected or csi must be set"
type DatabaseTLSVolumeSource struct {
	// +optional
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty"`
	// +optional
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`
	// +optional
	Projected *corev1.ProjectedVolumeSource `json:"projected,omitempty"`
	// +optional
	CSI *corev1.CSIVolumeSource `json:"csi,omitempty"`
}
