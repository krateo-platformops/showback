package credit

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Source gives the data of the credit state ConfigMap. found is false when the ConfigMap does not exist (it is created by the enforcer's first
// write): that is not an error.
type Source interface {
	Data(ctx context.Context) (data map[string]string, found bool, err error)
}

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// KubeSource reads the one named ConfigMap with a get on the API (the Role the chart grants allows get, list and watch on that name only) and
// keeps the answer for ttl, so a page does not turn into a get per request. The enforcer's cadence is minutes: a few seconds of staleness is nothing.
type KubeSource struct {
	client          dynamic.Interface
	namespace, name string
	ttl             time.Duration
	now             func() time.Time

	mu    sync.Mutex
	at    time.Time
	data  map[string]string
	found bool
	valid bool
}

// NewKubeSource builds the source. namespace and name are required: nothing here defaults to a cluster's names.
func NewKubeSource(c dynamic.Interface, namespace, name string, ttl time.Duration) (*KubeSource, error) {
	if namespace == "" || name == "" {
		return nil, errors.New("the credit state ConfigMap needs a namespace and a name")
	}
	if ttl < 0 {
		return nil, errors.New("the credit state cache ttl must not be negative")
	}
	return &KubeSource{client: c, namespace: namespace, name: name, ttl: ttl, now: time.Now}, nil
}

// Data returns the cached data while it is fresh, else gets the ConfigMap. An error is never cached.
func (s *KubeSource) Data(ctx context.Context) (map[string]string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.valid && s.now().Sub(s.at) < s.ttl {
		return s.data, s.found, nil
	}
	obj, err := s.client.Resource(configMaps).Namespace(s.namespace).Get(ctx, s.name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		s.data, s.found = nil, false
	case err != nil:
		s.valid = false
		return nil, false, fmt.Errorf("get configmap: %w", err)
	default:
		d, _, _ := unstructured.NestedStringMap(obj.Object, "data")
		s.data, s.found = d, true
	}
	s.at, s.valid = s.now(), true
	return s.data, s.found, nil
}
