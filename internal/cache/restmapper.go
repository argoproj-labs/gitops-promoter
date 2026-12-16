package cache

import (
	"fmt"
	"net/http"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

// NewRESTMapper returns controller-runtime's dynamic RESTMapper with successful RESTMapping lookups memoized.
// Pass it as the manager's MapperProvider.
//
// controller-runtime resolves a RESTMapping on every Get and List of a type whose cache is restricted to
// namespaces, only to learn whether the type is namespaced. That is every ControllerConfiguration read (two or
// three per reconcile), and every read of every namespaced type when spec.scope is Namespace. It also resolves one
// for every owner reference its Owns handlers match. The dynamic mapper answers by asking the mapper of each API
// group it knows, and each group that does not match allocates a NoMatch error.
func NewRESTMapper(cfg *rest.Config, httpClient *http.Client) (meta.RESTMapper, error) {
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		return nil, fmt.Errorf("create dynamic RESTMapper: %w", err)
	}
	return MemoizeRESTMappings(mapper), nil
}

// MemoizeRESTMappings wraps mapper so that each successful RESTMapping lookup is made once. Errors are not
// remembered, so a kind whose CRD is installed later is still found. Like the dynamic mapper itself, it keeps
// serving a mapping it has resolved; the scope and resource name of a CRD are immutable.
func MemoizeRESTMappings(mapper meta.RESTMapper) meta.RESTMapper {
	return &memoizingRESTMapper{RESTMapper: mapper, mappings: map[mappingKey]*meta.RESTMapping{}}
}

type mappingKey struct {
	gk       schema.GroupKind
	versions string
}

type memoizingRESTMapper struct {
	meta.RESTMapper
	mappings map[mappingKey]*meta.RESTMapping
	mu       sync.RWMutex
}

// RESTMapping returns the memoized mapping for gk and versions, resolving it on first use. The result is shared
// and must not be modified, as with the mappings of the wrapped mapper.
func (m *memoizingRESTMapper) RESTMapping(gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error) {
	key := mappingKey{gk: gk, versions: strings.Join(versions, ",")}
	m.mu.RLock()
	mapping, ok := m.mappings[key]
	m.mu.RUnlock()
	if ok {
		return mapping, nil
	}

	mapping, err := m.RESTMapper.RESTMapping(gk, versions...)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers inspect the mapper's own error types
	}
	m.mu.Lock()
	m.mappings[key] = mapping
	m.mu.Unlock()
	return mapping, nil
}
