package collection

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestRenderDBCollectorNameAndSidecar(t *testing.T) {
	c, err := renderDBCollector(dbCollectorParams{
		Name: "x", Namespace: "ns", Suffix: "-mysql", Mode: "sidecar", Config: map[string]interface{}{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.GetName(); got != "x-mysql" {
		t.Errorf("name = %q, want x-mysql", got)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(c.Object, "spec", "replicas"); found {
		t.Error("sidecar must not set spec.replicas")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(c.Object, "spec", "podSecurityContext"); found {
		t.Error("sidecar must not set spec.podSecurityContext")
	}
	if v, _, _ := unstructured.NestedFieldNoCopy(c.Object, "spec", "securityContext", "runAsNonRoot"); v != true {
		t.Errorf("securityContext.runAsNonRoot = %v, want true", v)
	}
}
