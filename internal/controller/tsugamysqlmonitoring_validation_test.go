package controller

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/tsuga-dev/tsuga-operator/api/v1alpha1"
)

var _ = Describe("TsugaMySQLMonitoring validation", func() {
	newMySQL := func(name string, mutate func(*v1alpha1.TsugaMySQLMonitoringSpec)) *v1alpha1.TsugaMySQLMonitoring {
		spec := v1alpha1.TsugaMySQLMonitoringSpec{
			Host: "orders-mysql.orders.svc",
			Provisioning: v1alpha1.MySQLProvisioningSpec{
				AdminSecretRef: &corev1.LocalObjectReference{Name: "orders-mysql-admin"},
			},
		}
		if mutate != nil {
			mutate(&spec)
		}
		return &v1alpha1.TsugaMySQLMonitoring{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       spec,
		}
	}
	accept := func(name string, mutate func(*v1alpha1.TsugaMySQLMonitoringSpec)) {
		m := newMySQL(name, mutate)
		Expect(k8sClient.Create(context.Background(), m)).To(Succeed())
		Expect(k8sClient.Delete(context.Background(), m)).To(Succeed())
	}
	reject := func(name, msg string, mutate func(*v1alpha1.TsugaMySQLMonitoringSpec)) {
		err := k8sClient.Create(context.Background(), newMySQL(name, mutate))
		Expect(err).To(MatchError(ContainSubstring(msg)))
	}
	caVolume := v1alpha1.DatabaseTLSVolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "ca"}}
	verifyIdentity := func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
		s.SSLMode = "verify-identity"
		s.TLS = &v1alpha1.MySQLTLSSpec{Volume: caVolume, CAFile: "ca.crt"}
	}

	It("accepts a managed CR and applies the defaults", func() {
		m := newMySQL("my-defaults", nil)
		Expect(k8sClient.Create(context.Background(), m)).To(Succeed())
		Expect(m.Spec.Port).To(Equal(int32(3306)))
		Expect(m.Spec.SSLMode).To(Equal("required"))
		Expect(m.Spec.Role).To(Equal("otel_monitor"))
		Expect(m.Spec.Mode).To(Equal("deployment"))
		Expect(m.Spec.Provisioning.Mode).To(Equal("managed"))
		Expect(k8sClient.Delete(context.Background(), m)).To(Succeed())
	})

	It("accepts manual provisioning without an admin secret", func() {
		accept("my-manual", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Provisioning = v1alpha1.MySQLProvisioningSpec{Mode: "manual"}
		})
	})

	It("rejects managed provisioning without an admin secret", func() {
		reject("my-no-admin", "adminSecretRef is required", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Provisioning = v1alpha1.MySQLProvisioningSpec{Mode: "managed"}
		})
	})

	It("rejects a truly omitted provisioning key", func() {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("observability.tsuga.com/v1alpha1")
		obj.SetKind("TsugaMySQLMonitoring")
		obj.SetName("my-omitted")
		obj.SetNamespace(testNamespace)
		Expect(unstructured.SetNestedField(obj.Object, "orders-mysql.orders.svc", "spec", "host")).To(Succeed())
		err := k8sClient.Create(context.Background(), obj)
		Expect(err).To(MatchError(ContainSubstring("adminSecretRef is required")))
	})

	It("rejects sslMode disabled", func() {
		reject("my-ssl-disabled", "Unsupported value", func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.SSLMode = "disabled" })
	})

	It("rejects a name past the 40 character limit and accepts one at it", func() {
		err := k8sClient.Create(context.Background(), newMySQL(strings.Repeat("a", 41), nil))
		Expect(err).To(MatchError(ContainSubstring("40 characters")))
		accept(strings.Repeat("a", 40), nil)
	})

	It("rejects a role longer than 32 characters", func() {
		reject("my-long-role", "should match", func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Role = strings.Repeat("a", 33) })
	})

	It("rejects changing role after creation", func() {
		m := newMySQL("my-role-immutable", func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Role = "a_mon" })
		Expect(k8sClient.Create(context.Background(), m)).To(Succeed())
		m.Spec.Role = "b_mon"
		Expect(k8sClient.Update(context.Background(), m)).To(MatchError(ContainSubstring("role is immutable")))
		Expect(k8sClient.Delete(context.Background(), m)).To(Succeed())
	})

	It("rejects caFile with sslMode required", func() {
		reject("my-ca-required", "tls.caFile requires sslMode verify-identity", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.TLS = &v1alpha1.MySQLTLSSpec{Volume: caVolume, CAFile: "ca.crt"}
		})
	})

	It("rejects managed verify-identity without caFile", func() {
		reject("my-vi-managed", "tls.caFile is required for verify-identity", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.SSLMode = "verify-identity"
		})
	})

	It("accepts verify-identity with a CA from a secret", func() {
		accept("my-vi-ca", verifyIdentity)
	})

	It("accepts manual verify-identity without tls (system roots)", func() {
		accept("my-vi-system", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.SSLMode = "verify-identity"
			s.Provisioning = v1alpha1.MySQLProvisioningSpec{Mode: "manual"}
		})
	})

	It("rejects sidecar mode with verify-identity", func() {
		reject("my-sidecar-vi", "sidecar mode supports sslMode required without tls", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Mode = "sidecar"
			s.SSLMode = "verify-identity"
			s.Provisioning = v1alpha1.MySQLProvisioningSpec{Mode: "manual"}
		})
	})

	It("rejects nodeSelector in sidecar mode", func() {
		reject("my-sidecar-ns", "do not apply in sidecar mode", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Mode = "sidecar"
			s.NodeSelector = map[string]string{"a": "b"}
		})
	})

	It("rejects tls without caFile", func() {
		reject("my-tls-empty", "tls requires caFile", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.TLS = &v1alpha1.MySQLTLSSpec{Volume: caVolume}
		})
	})

	It("rejects tolerations in sidecar mode", func() {
		reject("my-sidecar-tol", "do not apply in sidecar mode", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Mode = "sidecar"
			s.Tolerations = []corev1.Toleration{{Key: "a", Operator: corev1.TolerationOpExists}}
		})
	})

	It("rejects extraExtensions and serviceExtensions in sidecar mode", func() {
		reject("my-sidecar-ext", "not supported in sidecar mode", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Mode = "sidecar"
			s.ExtraExtensions = &apiextensionsv1.JSON{Raw: []byte(`{"health_check/x":{}}`)}
		})
		reject("my-sidecar-svcext", "not supported in sidecar mode", func(s *v1alpha1.TsugaMySQLMonitoringSpec) {
			s.Mode = "sidecar"
			s.ServiceExtensions = []string{"foo"}
		})
	})

	It("rejects a host with a space", func() {
		reject("my-bad-host", "should match", func(s *v1alpha1.TsugaMySQLMonitoringSpec) { s.Host = "db host" })
	})
})
