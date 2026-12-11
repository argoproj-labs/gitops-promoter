package git

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

// A repository's clone is shared by every EnvironmentOperations with the same clone key (see the package
// documentation). This file holds what sharing needs: the lock that serializes work in a clone, and the handling
// of the two failures that git's own background maintenance can cause in it.

// cloneLocks holds one mutex per shared clone, keyed by gitpaths.Key. Entries are never removed: there is one
// per repository and SCM provider, like the clone registry.
var cloneLocks sync.Map

// lock takes the lock of this repository's shared clone and returns the function that releases it:
//
//	unlock := g.lock()
//	defer unlock()
//
// Every exported method that runs git in the clone holds the lock for as long as it runs, so the commands of one
// method never interleave with another instance's. The lock is not reentrant. An exported method therefore
// takes it and calls an unexported implementation, and unexported methods never take it and only call each
// other.
func (g *EnvironmentOperations) lock() func() {
	v, _ := cloneLocks.LoadOrStore(g.cloneKey(), &sync.Mutex{})
	//nolint:forcetypeassert // cloneLocks only holds *sync.Mutex values
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// fetchArgs returns the arguments of a fetch from origin for the given refspecs. Fetches into the shared
// clone fetch no tags and do not write FETCH_HEAD: nothing reads either, and with a destination git would
// also fetch every tag that points into the branch.
//
// --porcelain --verbose makes git report every destination ref on stdout, up to date or not, with the
// commit it now points at (see fetchedSha), so the caller learns the fetched tip without another git
// command. --porcelain needs git 2.41.
func fetchArgs(refspecs ...string) []string {
	return append([]string{"fetch", "--porcelain", "--verbose", "--no-tags", "--no-write-fetch-head", "origin"}, refspecs...)
}

// fetchedSha returns the commit that the stdout of a fetch run with fetchArgs reports for localRef, or ""
// when it reports none. Each line is "<flag> <old> <new> <ref>", where the flag is a space for a
// fast-forward.
func fetchedSha(stdout, localRef string) string {
	for line := range strings.Lines(stdout) {
		fields := strings.Fields(line)
		if n := len(fields); n >= 3 && fields[n-1] == localRef {
			return fields[n-2]
		}
	}
	return ""
}

// retryAfterFailure reports whether a git command that failed with stderr in the clone at directory should run
// once more: it failed on a stale lock that has now been removed, or on an object directory that vanished.
func retryAfterFailure(ctx context.Context, directory, stderr string) bool {
	if removeStaleLock(ctx, directory, stderr) {
		return true
	}
	if objectDirVanished(stderr) {
		log.FromContext(ctx).V(4).Info("An object directory vanished while git wrote into it, retrying", "directory", directory)
		return true
	}
	return false
}

// objectDirVanishedMessage is how git reports that it could not create a loose object's temporary file because
// the object directory (objects/xx) was gone, even after recreating it. Git creates objects/xx when it is
// missing and tries once more, but a gc packing loose objects in the background removes the directories it
// empties, and can remove objects/xx again between the two steps. The clone lock does not cover that gc: a
// fetch starts it detached, and it keeps running after the fetch returns, while the next command writes an
// object. The command fails before it moves any ref, so running it again is safe. Like lockExistsPattern, this
// matches git's untranslated message.
const objectDirVanishedMessage = "unable to create temporary file: No such file or directory"

// objectDirVanished reports whether a git command failed because an object directory vanished while it wrote a
// loose object into it (see objectDirVanishedMessage).
func objectDirVanished(stderr string) bool {
	return strings.Contains(stderr, objectDirVanishedMessage)
}

// staleLockAge is how old a lock file must be before a command that failed on it removes it. Git holds a ref
// lock for milliseconds, and the clone's lock timeouts make other writers give up after ten seconds, so a lock
// this old was left by a git process that was killed while holding it.
const staleLockAge = time.Minute

// staleLockMu serializes removeStaleLock's removals, so that a lock found stale is only removed once.
var staleLockMu sync.Mutex

var lockExistsPattern = regexp.MustCompile(`Unable to create '([^']+\.lock)': File exists`)

// removeStaleLock removes the lock file named in a git error when it lies inside the clone at dir and is older
// than staleLockAge, and reports whether it did. Locks git reports from the remote, or from anywhere else, are
// never touched.
//
// A git process that is killed while it holds a ref lock (the reconcile's context ended, the pod is shutting
// down) leaves the lock file behind. In a shared clone a stale packed-refs.lock would block every ref deletion
// for the repository until the process restarts.
func removeStaleLock(ctx context.Context, dir, stderr string) bool {
	if dir == "" {
		return false
	}
	m := lockExistsPattern.FindStringSubmatch(stderr)
	if m == nil {
		return false
	}
	lock := filepath.Clean(m[1])
	if !filepath.IsAbs(lock) {
		lock = filepath.Join(dir, lock)
	}
	if !withinDir(dir, lock) {
		return false
	}
	info, err := os.Stat(lock)
	if err != nil || time.Since(info.ModTime()) < staleLockAge {
		return false
	}

	// Removals are serialized, and the lock is removed only if it is still the file that was found stale: a
	// background gc of the same clone can have taken a new lock at the same path, which is a different file.
	staleLockMu.Lock()
	defer staleLockMu.Unlock()
	current, err := os.Stat(lock)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// It is gone already, so a retry can go ahead.
		return true
	case err != nil:
		return false
	case !os.SameFile(info, current):
		// A new lock took its place. Leave that one to its owner: the retry waits for it with the clone's
		// lock timeout.
		return true
	case time.Since(current.ModTime()) < staleLockAge:
		return false
	}
	if err := os.Remove(lock); err != nil {
		log.FromContext(ctx).Error(err, "failed to remove stale git lock file", "lock", lock)
		return false
	}
	log.FromContext(ctx).Info("Removed stale git lock file", "lock", lock, "age", time.Since(info.ModTime()).String())
	return true
}

// withinDir reports whether path is inside dir, comparing resolved paths when symlinks can be resolved.
func withinDir(dir, path string) bool {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	if resolved, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		path = filepath.Join(resolved, filepath.Base(path))
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../") && !filepath.IsAbs(rel)
}
