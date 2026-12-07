package scmserver

import (
	"bytes"
	"cmp"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// RequestKind classifies a provider request in Stats.
type RequestKind string

const (
	// RequestKindAPI is a REST API request.
	RequestKindAPI RequestKind = "api"
	// RequestKindGitInfoRefs is a git smart HTTP ref advertisement (GET .../info/refs).
	RequestKindGitInfoRefs RequestKind = "git:info-refs"
	// RequestKindGitLsRefs is a protocol v2 ls-refs command (git ls-remote, or the ref listing of a fetch or push).
	RequestKindGitLsRefs RequestKind = "git:ls-refs"
	// RequestKindGitFetch is a fetch command: the negotiation and pack transfer of git fetch, or a promisor fetch of
	// missing objects.
	RequestKindGitFetch RequestKind = "git:fetch"
	// RequestKindGitReceivePack is a push.
	RequestKindGitReceivePack RequestKind = "git:receive-pack"
	// RequestKindGitOther is any other git smart HTTP request, such as GET .../HEAD.
	RequestKindGitOther RequestKind = "git:other"
)

// requestPeekBytes is how much of a request body is kept to classify it. A protocol v2 request starts with a
// pkt-line naming the command, for example "0014command=ls-refs\n".
const requestPeekBytes = 64

// RequestStat aggregates every request of one provider and kind since the server started or was last reset. Unlike
// the request log it is not capped, so it suits load tests that send more requests than the log keeps.
type RequestStat struct {
	Provider      Provider    `json:"provider"`
	Kind          RequestKind `json:"kind"`
	Duration      Duration    `json:"duration"`
	Requests      int64       `json:"requests"`
	RequestBytes  int64       `json:"requestBytes"`
	ResponseBytes int64       `json:"responseBytes"`
}

type statKey struct {
	provider Provider
	kind     RequestKind
}

type requestStats struct {
	stats map[statKey]*RequestStat
	mu    sync.Mutex
}

func (s *requestStats) add(p Provider, kind RequestKind, requestBytes, responseBytes int64, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stats == nil {
		s.stats = map[statKey]*RequestStat{}
	}
	key := statKey{provider: p, kind: kind}
	st, ok := s.stats[key]
	if !ok {
		st = &RequestStat{Provider: p, Kind: kind}
		s.stats[key] = st
	}
	st.Requests++
	st.RequestBytes += requestBytes
	st.ResponseBytes += responseBytes
	st.Duration.Duration += d
}

// list returns a copy of the stats sorted by provider, then kind.
func (s *requestStats) list() []RequestStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RequestStat, 0, len(s.stats))
	for _, st := range s.stats {
		out = append(out, *st)
	}
	slices.SortFunc(out, func(a, b RequestStat) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(a.Kind, b.Kind))
	})
	return out
}

func (s *requestStats) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stats = nil
}

// countingBody wraps a request body to count the bytes the handler reads and keep the first requestPeekBytes of
// them for classification.
type countingBody struct {
	io.ReadCloser
	peek []byte
	n    int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	if room := requestPeekBytes - len(b.peek); room > 0 && n > 0 {
		b.peek = append(b.peek, p[:min(n, room)]...)
	}
	return n, err //nolint:wrapcheck // pass-through reader
}

// classifyRequest returns the kind of a provider request. peek is the start of the request body as read by the
// handler, and gzipped reports a gzip Content-Encoding. git compresses only large request bodies, which are fetch
// negotiations; ls-refs requests are always small.
func classifyRequest(isGit bool, gitReq gitRequest, peek []byte, gzipped bool) RequestKind {
	if !isGit {
		return RequestKindAPI
	}
	switch gitReq.rest {
	case "/info/refs":
		return RequestKindGitInfoRefs
	case "/git-receive-pack":
		return RequestKindGitReceivePack
	case "/git-upload-pack":
		if !gzipped && bytes.Contains(peek, []byte("command=ls-refs")) {
			return RequestKindGitLsRefs
		}
		// Protocol v2 "command=fetch", a gzipped negotiation, or a protocol v0 upload-pack request.
		return RequestKindGitFetch
	default:
		return RequestKindGitOther
	}
}

func isGzipEncoded(contentEncoding string) bool {
	return strings.EqualFold(strings.TrimSpace(contentEncoding), "gzip")
}
