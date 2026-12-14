package credit

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
)

func TestKubeSourceNotFoundAndCache(t *testing.T) {
	sch := runtime.NewScheme()
	_ = corev1.AddToScheme(sch)
	c := dynfake.NewSimpleDynamicClient(sch)
	s, err := NewKubeSource(c, "krateo-system", "credit-state", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	if _, found, err := s.Data(context.Background()); err != nil || found {
		t.Fatalf("an absent ConfigMap is not an error and not found: %v %v", found, err)
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "credit-state", Namespace: "krateo-system"}, Data: map[string]string{"a": "{}"}}
	if _, err := c.Resource(configMaps).Namespace("krateo-system").Create(context.Background(), toUnstructured(t, cm), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := s.Data(context.Background()); found {
		t.Fatal("within the ttl the answer is the cached one")
	}
	now = now.Add(2 * time.Minute)
	d, found, err := s.Data(context.Background())
	if err != nil || !found || d["a"] != "{}" {
		t.Fatalf("%v %v %v", d, found, err)
	}
}

func TestKubeSourceNeedsNames(t *testing.T) {
	if _, err := NewKubeSource(nil, "", "x", 0); err == nil {
		t.Fatal("a missing namespace must be refused")
	}
	if _, err := NewKubeSource(nil, "x", "", 0); err == nil {
		t.Fatal("a missing name must be refused")
	}
}

func toUnstructured(t *testing.T, cm *corev1.ConfigMap) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetAPIVersion("v1")
	u.SetKind("ConfigMap")
	return u
}
