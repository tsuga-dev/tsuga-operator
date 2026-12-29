package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MySQLProvisioningSpec controls who creates the monitoring user and its
// grants.
//
// A CR that omits this block, or gives mode: managed without a non-empty
// adminSecretRef, is rejected: it must either name an admin Secret or opt out
// with mode: manual. That rule is enforced via CEL rule on
// TsugaMySQLMonitoringSpec, since structural defaulting does not descend
// into an absent object.
type MySQLProvisioningSpec struct {
	// managed runs a setup Job with the admin credentials; manual leaves the
	// setup SQL to a DBA, who reads the generated monitor password Secret.
	// +kubebuilder:default=managed
	// +kubebuilder:validation:Enum=managed;manual
	// +optional
	Mode string `json:"mode,omitempty"`
	// Secret in this namespace with `username` and `password` keys for a user
	// able to create users and grant PROCESS, REPLICATION CLIENT and SELECT on
	// performance_schema (the admin user, or the RDS/Cloud SQL/Azure master
	// user). Only the setup Job pod reads it. The Secret must carry the label
	// observability.tsuga.com/mysql-admin=true, so creating this resource
	// cannot hand another Secret in the namespace to spec.host.
	// +optional
	AdminSecretRef *corev1.LocalObjectReference `json:"adminSecretRef,omitempty"`
}

// MySQLTLSSpec mounts a volume into the collector and the setup Job and
// names the CA bundle file inside it. The file path is relative to the volume
// root.
type MySQLTLSSpec struct {
	Volume DatabaseTLSVolumeSource `json:"volume"`
	// CA bundle used to verify the server certificate. Requires sslMode verify-identity.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.-]*(/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$`
	// +optional
	CAFile string `json:"caFile,omitempty"`
}

// TsugaMySQLMonitoringSpec points a dedicated collector at one MySQL
// server, in-cluster or managed.
// +kubebuilder:validation:XValidation:rule="has(self.provisioning) && (self.provisioning.mode != 'managed' || (has(self.provisioning.adminSecretRef) && size(self.provisioning.adminSecretRef.name) > 0))",message="provisioning.adminSecretRef is required when provisioning.mode is managed"
// +kubebuilder:validation:XValidation:rule="!has(self.tls) || !has(self.tls.caFile) || self.sslMode == 'verify-identity'",message="tls.caFile requires sslMode verify-identity"
// +kubebuilder:validation:XValidation:rule="!has(self.tls) || has(self.tls.caFile)",message="tls requires caFile"
// +kubebuilder:validation:XValidation:rule="self.sslMode != 'verify-identity' || !has(self.provisioning) || self.provisioning.mode != 'managed' || (has(self.tls) && has(self.tls.caFile))",message="tls.caFile is required for verify-identity when provisioning.mode is managed: the setup Job's mysql client needs an explicit --ssl-ca for VERIFY_IDENTITY"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'sidecar' || (!has(self.tls) && self.sslMode != 'verify-identity')",message="sidecar mode supports sslMode required without tls: the sidecar connects by pod name, which the server certificate does not cover"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'sidecar' || (!has(self.nodeSelector) && !has(self.tolerations))",message="nodeSelector and tolerations do not apply in sidecar mode: the collector runs in the database pod"
// +kubebuilder:validation:XValidation:rule="!has(self.mode) || self.mode != 'sidecar' || (!has(self.extraExtensions) && !has(self.serviceExtensions))",message="extraExtensions and serviceExtensions are not supported in sidecar mode: an extension the collector cannot start would keep the database pod NotReady"
type TsugaMySQLMonitoringSpec struct {
	// DNS name or IPv4 address of the server: a Service in-cluster, or the
	// managed endpoint. It is spliced into the MySQL endpoint, so the pattern
	// keeps out spaces and newlines, and requires dot-separated RFC 1123
	// labels (a dotted-decimal IPv4 address is a valid label sequence).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`
	Host string `json:"host"`
	// +kubebuilder:default=3306
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
	// TLS mode used by the collector and the setup Job. required encrypts
	// without verifying the server certificate; verify-identity verifies the
	// certificate chain and host name against tls.caFile. Without tls.caFile,
	// verify-identity uses the collector's system roots and is allowed only
	// with provisioning.mode manual, since the setup Job's mysql client needs
	// an explicit --ssl-ca for VERIFY_IDENTITY. Plaintext connections are not
	// supported.
	// +kubebuilder:default=required
	// +kubebuilder:validation:Enum=required;verify-identity
	// +optional
	SSLMode string `json:"sslMode,omitempty"`
	// Mounts the CA bundle used to verify the server certificate.
	// +optional
	TLS *MySQLTLSSpec `json:"tls,omitempty"`
	// Name of the monitoring user. The operator manages only users it created
	// itself, recognised by a marker attribute on the user, and refuses to
	// take over a pre-existing user without it.
	// +kubebuilder:default=otel_monitor
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]{0,31}$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="role is immutable"
	// +optional
	Role string `json:"role,omitempty"`
	// Secret in this namespace with a `password` key for the monitoring user,
	// for servers that require a password the operator did not generate. The
	// Secret must carry the label observability.tsuga.com/mysql-credentials=true,
	// so creating this resource cannot hand another Secret in the namespace to
	// the collector.
	// +optional
	PasswordSecretRef *corev1.LocalObjectReference `json:"passwordSecretRef,omitempty"`
	// deployment runs the collector as its own pod, connecting to host:port.
	// sidecar renders an OpenTelemetry Operator sidecar collector that
	// connects to its own pod on port; add the annotation
	// `sidecar.opentelemetry.io/inject: ${name}-mysql` to the database pod
	// template. The resource must then live in the database's namespace,
	// since the sidecar reads the monitor Secret from there. host still
	// sets server.address and is where the setup Job connects. Sidecar mode
	// takes no tls, verify-identity, nodeSelector, tolerations,
	// extraExtensions or serviceExtensions. Changing mode recreates the
	// collector.
	// +kubebuilder:default=deployment
	// +kubebuilder:validation:Enum=deployment;sidecar
	// +optional
	Mode string `json:"mode,omitempty"`
	// +optional
	Provisioning MySQLProvisioningSpec `json:"provisioning,omitempty"`
	// Collector image. Defaults to the cluster TsugaCollectorConfig
	// spec.image, then the operator's agent image.
	// +optional
	Image string `json:"image,omitempty"`
	// Collector CPU/memory. Defaults to requests 50m/64Mi and limits
	// 200m/256Mi; cluster spec.resources does not apply.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// Collector node selector. Cluster spec.nodeSelector does not apply.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// Collector tolerations. Cluster spec.tolerations does not apply.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// Extensions added to this collector's config, keyed by component name.
	// A name the collector already defines is a render error.
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +optional
	ExtraExtensions *apiextensionsv1.JSON `json:"extraExtensions,omitempty"`
	// Extension names appended to service.extensions.
	// +optional
	ServiceExtensions []string `json:"serviceExtensions,omitempty"`
}

// The 40 character cap keeps the setup Job name, <name>-mysql-setup-<10 hex>,
// within the 63 characters of the job-name label Kubernetes puts on its pods.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=tsugamysqlmonitorings,scope=Namespaced,singular=tsugamysqlmonitoring,shortName=tsmy
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 40",message="metadata.name must be at most 40 characters"
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=".spec.host"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type TsugaMySQLMonitoring struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +required
	Spec   TsugaMySQLMonitoringSpec `json:"spec"`
	Status CollectionStatus         `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type TsugaMySQLMonitoringList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TsugaMySQLMonitoring `json:"items"`
}

func (m *TsugaMySQLMonitoring) GetCollectionStatus() *CollectionStatus { return &m.Status }

func init() {
	SchemeBuilder.Register(&TsugaMySQLMonitoring{}, &TsugaMySQLMonitoringList{})
}
