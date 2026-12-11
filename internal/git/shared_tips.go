package git

import (
	"context"
	"fmt"
	"sync"
)

// Identities of one repository share its clone (see the package documentation), so a commit one identity
// fetched is often the tip another identity is about to fetch. Two process-wide structures let the second
// identity reuse it without asking git:
//
//   - The tip index remembers, per clone, a ref this process last saw pointing at each commit. adoptLocalTip
//     looks a tip up there instead of listing the clone's refs, so a miss costs no git command and a hit costs
//     one update-ref transaction.
//   - In-flight fetches let one identity at a time fetch a given tip of a ref into a clone. An identity that
//     needs the same tip while that fetch runs waits for it and then reuses the tip, instead of fetching it a
//     second time.
//
// Both are hints. adoptLocalTip verifies the indexed ref in the same transaction that moves the identity's
// ref, so an entry that has gone stale (the ref moved or was deleted, the clone was removed, or another
// process wrote to it) costs a fetch, never a wrong ref. The index starts empty when the process starts: the
// first identity to read a tip after a restart fetches it, or records it when its own ref already points
// there.

// cloneTips is the tip index of one clone: at most one indexed commit per ref, so the index never holds more
// entries than the clone has refs.
type cloneTips struct {
	bySha map[string]string // commit SHA -> ref last seen pointing at it
	byRef map[string]string // ref -> commit SHA it is indexed under
}

var (
	tipIndexMu sync.Mutex
	tipIndex   = map[string]*cloneTips{} // clone path -> tips
)

// rememberTip records that ref points at sha in the clone at clonePath.
func rememberTip(clonePath, ref, sha string) {
	if clonePath == "" || ref == "" || sha == "" {
		return
	}
	tipIndexMu.Lock()
	defer tipIndexMu.Unlock()
	tips := tipIndex[clonePath]
	if tips == nil {
		tips = &cloneTips{bySha: map[string]string{}, byRef: map[string]string{}}
		tipIndex[clonePath] = tips
	}
	if old, ok := tips.byRef[ref]; ok && tips.bySha[old] == ref {
		delete(tips.bySha, old)
	}
	if other, ok := tips.bySha[sha]; ok && other != ref {
		delete(tips.byRef, other)
	}
	tips.bySha[sha] = ref
	tips.byRef[ref] = sha
}

// knownTipRef returns the ref last seen pointing at sha in the clone at clonePath.
func knownTipRef(clonePath, sha string) (string, bool) {
	tipIndexMu.Lock()
	defer tipIndexMu.Unlock()
	tips := tipIndex[clonePath]
	if tips == nil {
		return "", false
	}
	ref, ok := tips.bySha[sha]
	return ref, ok
}

// forgetTip drops the entry for sha when it still names ref.
func forgetTip(clonePath, ref, sha string) {
	tipIndexMu.Lock()
	defer tipIndexMu.Unlock()
	tips := tipIndex[clonePath]
	if tips == nil || tips.bySha[sha] != ref {
		return
	}
	delete(tips.bySha, sha)
	delete(tips.byRef, ref)
}

// forgetRefTip drops the entry for ref, for a ref that was deleted. An entry another ref has since taken for
// the same commit is kept.
func forgetRefTip(clonePath, ref string) {
	tipIndexMu.Lock()
	defer tipIndexMu.Unlock()
	tips := tipIndex[clonePath]
	if tips == nil {
		return
	}
	sha, ok := tips.byRef[ref]
	if !ok {
		return
	}
	delete(tips.byRef, ref)
	if tips.bySha[sha] == ref {
		delete(tips.bySha, sha)
	}
}

// forgetCloneTips drops the tip index of the clone at clonePath, for a clone that is being removed.
func forgetCloneTips(clonePath string) {
	tipIndexMu.Lock()
	defer tipIndexMu.Unlock()
	delete(tipIndex, clonePath)
}

type tipFetchKey struct {
	clonePath, ref, sha string
}

var (
	tipFetchesMu sync.Mutex
	// tipFetches holds a channel per tip being fetched; it is closed when that fetch's caller is done.
	tipFetches = map[tipFetchKey]chan struct{}{}
)

// awaitTipFetch makes the caller the only fetcher of sha for ref (a branch or notes ref on the remote) in the
// clone at clonePath, or waits until the identity that is fetching it is done. The caller must call the
// returned function once it has fetched or reused the tip, or given up; for a caller that waited, it does
// nothing. After waiting, the caller should look for the tip with adoptLocalTip before fetching: the fetch it
// waited for has usually indexed it. It returns ctx's error if ctx ends while waiting.
func awaitTipFetch(ctx context.Context, clonePath, ref, sha string) (func(), error) {
	key := tipFetchKey{clonePath: clonePath, ref: ref, sha: sha}
	tipFetchesMu.Lock()
	inFlight, waiting := tipFetches[key]
	if !waiting {
		inFlight = make(chan struct{})
		tipFetches[key] = inFlight
	}
	tipFetchesMu.Unlock()
	if waiting {
		select {
		case <-inFlight:
			return func() {}, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("stopped waiting for another fetch of %s at %s: %w", ref, sha, ctx.Err())
		}
	}
	return func() {
		tipFetchesMu.Lock()
		delete(tipFetches, key)
		tipFetchesMu.Unlock()
		close(inFlight)
	}, nil
}
