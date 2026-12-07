// Package gitpaths is the process-wide registry of on-disk git repositories.
//
// There is one repository per Key. Every caller that works with the same repository through the same
// SCM provider shares it: the git package gives each caller its own refs inside it.
package gitpaths

import (
	"sync"
	"sync/atomic"
)

// Key identifies an on-disk repository: a repository URL as seen through one SCM provider. It is a
// struct rather than a concatenated string so that distinct field combinations can never collide.
//
// The provider is part of the key so that two tenants who register the same URL through different
// providers, and so different credentials, never read objects the other one fetched.
type Key struct {
	// RepoURL is the HTTPS URL of the repository.
	RepoURL string
	// ProviderKind is the kind of the SCM provider the repository is reached through, for example
	// ScmProvider or ClusterScmProvider.
	ProviderKind string
	// ProviderNamespace is the SCM provider's namespace, or "" for a cluster-scoped provider.
	ProviderNamespace string
	// ProviderName is the SCM provider's name.
	ProviderName string
}

// entry holds one repository's path. mu serializes its creation; path is read without the lock.
type entry struct {
	path atomic.Pointer[string]
	mu   sync.Mutex
}

var storage sync.Map

// Get returns the path of the repository for key, or "" if none has been created.
func Get(key Key) string {
	e, ok := storage.Load(key)
	if !ok {
		return ""
	}
	//nolint:forcetypeassert // storage only holds *entry values
	if p := e.(*entry).path.Load(); p != nil {
		return *p
	}
	return ""
}

// GetOrCreate returns the path of the repository for key, calling create to make it if there is none.
// Concurrent calls for the same key run create once; the others wait for it and return its path. When
// create fails, nothing is recorded, its error is returned, and the next call tries again. Calls for
// different keys do not wait for each other.
func GetOrCreate(key Key, create func() (string, error)) (string, error) {
	if p := Get(key); p != "" {
		return p, nil
	}
	v, _ := storage.LoadOrStore(key, &entry{})
	//nolint:forcetypeassert // storage only holds *entry values
	e := v.(*entry)
	e.mu.Lock()
	defer e.mu.Unlock()
	if p := e.path.Load(); p != nil {
		return *p, nil
	}
	p, err := create()
	if err != nil {
		return "", err
	}
	e.path.Store(&p)
	return p, nil
}

// GetValues returns the paths of every repository created so far.
func GetValues() []string {
	var values []string
	storage.Range(func(_, v any) bool {
		//nolint:forcetypeassert // storage only holds *entry values
		if p := v.(*entry).path.Load(); p != nil {
			values = append(values, *p)
		}
		return true
	})
	return values
}

// Delete forgets the repository for key, so a later GetOrCreate creates a new one. It does not touch
// the directory on disk.
func Delete(key Key) {
	storage.Delete(key)
}
