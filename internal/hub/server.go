// Package hub serves a read-only, Hugging Face Hub-compatible subset of the
// Hub API from revisions mirrored into B2:
//
//	GET       /api/models/{namespace}/{name}/revision/{commit}
//	GET       /api/models/{namespace}/{name}/tree/{commit}[/{path}]
//	GET, HEAD /{namespace}/{name}/resolve/{commit}/{path}
//
// Only full commit hashes that have a manifest in B2 are served. File bytes
// stream from B2, and Range requests become ranged B2 reads. No Xet headers
// are emitted, so clients use plain HTTP downloads.
package hub

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

const maxManifestBytes = 16 << 20

// Server is an http.Handler.
type Server struct {
	st     store.Store
	layout manifest.Layout
	logMu  sync.Mutex
	log    io.Writer

	mu    sync.Mutex
	cache map[string]*manifest.Manifest // manifests are immutable per commit
}

// New returns a Server reading from st under layout, logging one line per request to log.
func New(st store.Store, layout manifest.Layout, log io.Writer) *Server {
	return &Server{st: st, layout: layout, log: log, cache: map[string]*manifest.Manifest{}}
}

type apiError struct {
	status int
	code   string // X-Error-Code, as huggingface_hub maps it to an exception
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func badRequest(err error) *apiError {
	return &apiError{http.StatusBadRequest, "", err.Error()}
}

// reqLog collects what one request did, for its log line.
type reqLog struct {
	status int
	bytes  int64
	tags   []string // B2 activity: b2_manifest=..., b2_read=..., b2_range=..., b2_error=...
}

func (rl *reqLog) tag(t string) { rl.tags = append(rl.tags, t) }

func (rl *reqLog) b2() string {
	if len(rl.tags) == 0 {
		return "b2=none"
	}
	return strings.Join(rl.tags, " ")
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rl := &reqLog{status: http.StatusOK}
	err := s.route(w, r, rl)
	var ae *apiError
	if err != nil {
		if !errors.As(err, &ae) {
			ae = &apiError{http.StatusBadGateway, "", "storage error while reading the mirror; see the service log"}
			if r.Context().Err() != nil {
				// The client went away; the cancelled B2 read is a consequence.
				rl.tag("client_aborted")
				ae.status = 499
			} else {
				// Store errors are already credential-free; the detail stays in the log.
				rl.tag("b2_error=" + strings.ReplaceAll(err.Error(), " ", "_"))
			}
		}
		rl.status = ae.status
		rl.bytes = writeError(w, r, ae)
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	fmt.Fprintf(s.log, "%s method=%s path=%s range=%q status=%d bytes=%d %s dur=%s\n",
		start.UTC().Format(time.RFC3339), r.Method, r.URL.EscapedPath(), r.Header.Get("Range"),
		rl.status, rl.bytes, rl.b2(), time.Since(start).Round(time.Millisecond))
}

// writeError sends the JSON error and returns the body size written.
func writeError(w http.ResponseWriter, r *http.Request, e *apiError) int64 {
	if e.status == 499 {
		return 0
	}
	if e.code != "" {
		w.Header().Set("X-Error-Code", e.code)
	}
	w.Header().Set("X-Error-Message", e.msg)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	if r.Method == http.MethodHead {
		return 0
	}
	data, _ := json.Marshal(map[string]string{"error": e.msg})
	n, _ := w.Write(append(data, '\n'))
	return int64(n)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request, rl *reqLog) error {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		return &apiError{http.StatusMethodNotAllowed, "", "this mirror is read-only: only GET and HEAD are supported"}
	}
	raw := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	segs := make([]string, len(raw))
	for i, p := range raw {
		u, err := url.PathUnescape(p)
		if err != nil {
			return badRequest(fmt.Errorf("malformed URL path"))
		}
		segs[i] = u
	}
	switch {
	case len(segs) == 1 && segs[0] == "healthz":
		w.Header().Set("Content-Type", "text/plain")
		n, _ := io.WriteString(w, "ok\n")
		rl.bytes = int64(n)
		return nil
	case len(segs) >= 4 && segs[0] == "api" && segs[1] == "models":
		repoID, err := repoFrom(segs[2], segs[3])
		if err != nil {
			return err
		}
		switch {
		case len(segs) == 4:
			return revisionRequired(repoID)
		case len(segs) == 6 && segs[4] == "revision":
			return s.revisionInfo(w, r, rl, repoID, segs[5])
		case len(segs) >= 6 && segs[4] == "tree":
			sub, err := joinPath(segs[6:], true)
			if err != nil {
				return err
			}
			return s.tree(w, r, rl, repoID, segs[5], sub)
		}
	case len(segs) >= 5 && segs[2] == "resolve":
		repoID, err := repoFrom(segs[0], segs[1])
		if err != nil {
			return err
		}
		path, err := joinPath(segs[4:], false)
		if err != nil {
			return err
		}
		return s.resolve(w, r, repoID, segs[3], path, rl)
	}
	return &apiError{http.StatusNotFound, "", "unsupported endpoint: this mirror serves model revision info, tree listings and file resolves only"}
}

func repoFrom(ns, name string) (string, error) {
	id := ns + "/" + name
	if strings.Contains(ns, "/") || strings.Contains(name, "/") {
		return "", badRequest(fmt.Errorf("invalid repo id"))
	}
	if err := manifest.ValidateRepoID(id); err != nil {
		return "", badRequest(err)
	}
	return id, nil
}

// joinPath rebuilds a repo path from already-unescaped segments, rejecting
// encoded slashes and traversal.
func joinPath(segs []string, allowEmpty bool) (string, error) {
	if allowEmpty && (len(segs) == 0 || (len(segs) == 1 && segs[0] == "")) {
		return "", nil
	}
	for _, s := range segs {
		if strings.Contains(s, "/") {
			return "", badRequest(fmt.Errorf("invalid file path: encoded slash"))
		}
	}
	p := strings.Join(segs, "/")
	if err := manifest.ValidateFilePath(p); err != nil {
		return "", badRequest(err)
	}
	return p, nil
}

func revisionRequired(repoID string) error {
	return &apiError{http.StatusNotFound, "RevisionNotFound", fmt.Sprintf(
		"%s: this mirror serves pinned revisions only; pass revision=<40-character commit hash>", repoID)}
}

func (s *Server) load(ctx context.Context, rl *reqLog, repoID, rev string) (*manifest.Manifest, error) {
	if err := manifest.ValidateRevision(rev); err != nil {
		return nil, &apiError{http.StatusNotFound, "RevisionNotFound", fmt.Sprintf(
			"revision %q of %s is not served: this mirror serves pinned revisions only, by full 40-character commit hash",
			rev, repoID)}
	}
	key := s.layout.ManifestKey(repoID, rev)
	s.mu.Lock()
	m, ok := s.cache[key]
	s.mu.Unlock()
	if ok {
		rl.tag("b2_manifest=cache")
		return m, nil
	}
	rc, err := s.st.Get(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		rl.tag("b2_manifest=not_found")
		return nil, &apiError{http.StatusNotFound, "RevisionNotFound", fmt.Sprintf(
			"revision %s of %s is not mirrored; mirror it first with: b2-hf-model-mirror mirror --repo %s --revision %s",
			rev, repoID, repoID, rev)}
	}
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, maxManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read manifest: %v", store.ErrB2, err)
	}
	if len(data) > maxManifestBytes {
		return nil, fmt.Errorf("%w: manifest %s is larger than %d bytes", store.ErrB2, key, maxManifestBytes)
	}
	m, err = manifest.Decode(data, repoID, rev)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrB2, err)
	}
	s.mu.Lock()
	s.cache[key] = m
	s.mu.Unlock()
	rl.tag("b2_manifest=read")
	return m, nil
}

type lfsInfo struct {
	SHA256      string `json:"sha256,omitempty"`
	OID         string `json:"oid,omitempty"`
	Size        int64  `json:"size"`
	PointerSize int64  `json:"pointerSize"`
}

type sibling struct {
	RFilename string   `json:"rfilename"`
	Size      *int64   `json:"size,omitempty"`
	BlobID    string   `json:"blobId,omitempty"`
	LFS       *lfsInfo `json:"lfs,omitempty"`
}

// pointerSize is the size of the git LFS pointer file for a blob of this size.
func pointerSize(f manifest.File) int64 {
	return int64(len(fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", f.SHA256, f.Size)))
}

func (s *Server) revisionInfo(w http.ResponseWriter, r *http.Request, rl *reqLog, repoID, rev string) error {
	m, err := s.load(r.Context(), rl, repoID, rev)
	if err != nil {
		return err
	}
	blobs := r.URL.Query().Get("blobs") == "true" || r.URL.Query().Get("blobs") == "True"
	sibs := make([]sibling, 0, len(m.Files))
	for _, f := range m.Files {
		sb := sibling{RFilename: f.Path}
		if blobs {
			size := f.Size
			sb.Size, sb.BlobID = &size, f.GitOID
			if f.LFS {
				sb.LFS = &lfsInfo{SHA256: f.SHA256, Size: f.Size, PointerSize: pointerSize(f)}
			}
		}
		sibs = append(sibs, sb)
	}
	ns := strings.SplitN(repoID, "/", 2)[0]
	return writeJSON(w, r, rl, map[string]any{
		"_id": repoID, "id": repoID, "modelId": repoID, "author": ns, "sha": m.Revision,
		"private": false, "disabled": false, "gated": false, "tags": []string{}, "siblings": sibs,
	})
}

type treeEntry struct {
	Type string   `json:"type"`
	OID  string   `json:"oid"`
	Size int64    `json:"size"`
	Path string   `json:"path"`
	LFS  *lfsInfo `json:"lfs,omitempty"`
}

func (s *Server) tree(w http.ResponseWriter, r *http.Request, rl *reqLog, repoID, rev, sub string) error {
	m, err := s.load(r.Context(), rl, repoID, rev)
	if err != nil {
		return err
	}
	recursive := r.URL.Query().Get("recursive") == "true" || r.URL.Query().Get("recursive") == "True"
	base := ""
	if sub != "" {
		base = sub + "/"
	}
	entries := []treeEntry{}
	dirs := map[string]bool{}
	for _, f := range m.Files {
		if !strings.HasPrefix(f.Path, base) {
			continue
		}
		rest := strings.TrimPrefix(f.Path, base)
		parts := strings.Split(rest, "/")
		// Directories between base and the file.
		limit := len(parts) - 1
		if !recursive && limit > 1 {
			limit = 1
		}
		for i := 1; i <= limit; i++ {
			d := base + strings.Join(parts[:i], "/")
			if !dirs[d] {
				dirs[d] = true
				entries = append(entries, treeEntry{Type: "directory", OID: dirOID(rev, d), Path: d})
			}
		}
		if !recursive && len(parts) > 1 {
			continue
		}
		e := treeEntry{Type: "file", OID: f.GitOID, Size: f.Size, Path: f.Path}
		if f.LFS {
			e.LFS = &lfsInfo{OID: f.SHA256, Size: f.Size, PointerSize: pointerSize(f)}
		}
		entries = append(entries, e)
	}
	if sub != "" && len(entries) == 0 {
		return &apiError{http.StatusNotFound, "EntryNotFound", fmt.Sprintf("%s is not a folder in %s@%s", sub, repoID, rev)}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return writeJSON(w, r, rl, entries)
}

// dirOID is a stable placeholder id for a folder: the manifest records files
// only, not git tree objects.
func dirOID(rev, path string) string {
	h := sha1.Sum([]byte("tree\x00" + rev + "\x00" + path))
	return hex.EncodeToString(h[:])
}

func writeJSON(w http.ResponseWriter, r *http.Request, rl *reqLog, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		n, _ := w.Write(data)
		rl.bytes = int64(n)
	}
	return nil
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request, repoID, rev, path string, rl *reqLog) error {
	m, err := s.load(r.Context(), rl, repoID, rev)
	if err != nil {
		return err
	}
	f, ok := m.Lookup(path)
	if !ok {
		return &apiError{http.StatusNotFound, "EntryNotFound", fmt.Sprintf("%s does not exist in %s@%s", path, repoID, rev)}
	}
	h := w.Header()
	etag := `"` + f.ETag() + `"`
	h.Set("ETag", etag)
	h.Set("X-Linked-Etag", etag)
	h.Set("X-Repo-Commit", m.Revision)
	h.Set("X-Linked-Size", strconv.FormatInt(f.Size, 10))
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Type", "application/octet-stream")

	offset, length, partial, ok := parseRange(r.Header.Get("Range"), f.Size)
	if !ok {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", f.Size))
		return &apiError{http.StatusRequestedRangeNotSatisfiable, "", "requested range is outside the file"}
	}
	if r.Method == http.MethodHead {
		h.Set("Content-Length", strconv.FormatInt(f.Size, 10))
		w.WriteHeader(http.StatusOK)
		return nil
	}
	key := s.layout.FileKey(repoID, rev, path)
	var rc io.ReadCloser
	if partial {
		rl.tag(fmt.Sprintf("b2_range=%d+%d", offset, length))
		rc, err = s.st.GetRange(r.Context(), key, offset, length)
	} else {
		// The manifest gives the length, so the store can plan its B2
		// requests for the whole file.
		rl.tag("b2_read=full")
		rc, err = s.st.GetRange(r.Context(), key, 0, length)
	}
	if errors.Is(err, store.ErrNotFound) {
		rl.tag("b2_error=not_found")
		return &apiError{http.StatusNotFound, "EntryNotFound", fmt.Sprintf(
			"%s is listed in the manifest of %s@%s but missing from B2; re-run the mirror command", path, repoID, rev)}
	}
	if err != nil {
		return err
	}
	defer rc.Close()
	h.Set("Content-Length", strconv.FormatInt(length, 10))
	if partial {
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+length-1, f.Size))
		rl.status = http.StatusPartialContent
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	src := &readErr{r: io.LimitReader(rc, length)}
	n, err := io.Copy(w, src)
	rl.bytes = n
	switch {
	case r.Context().Err() != nil, err != nil && src.err == nil:
		// The client went away (its request context ended or a write failed).
		rl.tag("client_aborted")
	case src.err != nil:
		rl.tag("b2_read_error=" + strings.ReplaceAll(truncateTag(src.err.Error()), " ", "_"))
	case n < length:
		// B2 ended the object before the length the manifest lists.
		rl.tag(fmt.Sprintf("b2_short_read=%d/%d", n, length))
	}
	return nil
}

// readErr records an error from the B2 reader, so a failed B2 read is told
// apart from a client that went away.
type readErr struct {
	r   io.Reader
	err error
}

func (e *readErr) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF { // only a bare io.EOF is the end of the object
		e.err = err
	}
	return n, err
}

func truncateTag(s string) string {
	if len(s) > 120 {
		return s[:120]
	}
	return s
}

// parseRange handles one "bytes=" range. It returns the byte window, whether
// the response is partial, and false when the range cannot be satisfied.
// Multiple ranges and malformed headers are ignored (full response), as RFC
// 9110 allows.
func parseRange(h string, size int64) (offset, length int64, partial, ok bool) {
	spec, found := strings.CutPrefix(strings.TrimSpace(h), "bytes=")
	if h == "" || !found || strings.Contains(spec, ",") {
		return 0, size, false, true
	}
	a, b, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, size, false, true
	}
	if a == "" { // suffix: last b bytes
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil || n < 0 {
			return 0, size, false, true
		}
		if n == 0 || size == 0 {
			return 0, 0, false, false
		}
		if n > size {
			n = size
		}
		return size - n, n, true, true
	}
	start, err := strconv.ParseInt(a, 10, 64)
	if err != nil || start < 0 {
		return 0, size, false, true
	}
	end := size - 1
	if b != "" {
		e, err := strconv.ParseInt(b, 10, 64)
		if err != nil || e < start {
			return 0, size, false, true
		}
		if e < end {
			end = e
		}
	}
	if start >= size {
		return 0, 0, false, false
	}
	return start, end - start + 1, true, true
}
