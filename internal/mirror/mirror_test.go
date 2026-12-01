package mirror

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

const (
	repo   = "org/model"
	commit = "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837"
)

type upFile struct {
	path string
	data []byte
	lfs  bool
}

func gitOID(b []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// hubOID is the oid the Hub lists: the content's git blob id, or for an LFS
// file the blob id of its pointer file.
func hubOID(uf upFile) string {
	if !uf.lfs {
		return gitOID(uf.data)
	}
	return gitOID([]byte(fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", sha(uf.data), len(uf.data))))
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// fakeHub mimics the upstream Hub endpoints the mirror command calls,
// including Link-header pagination and a redirect for LFS downloads.
type fakeHub struct {
	files    []upFile
	corrupt  string // path served with wrong bytes
	mu       sync.Mutex
	requests []string
}

func (f *fakeHub) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.Path+"?"+r.URL.RawQuery)
		f.mu.Unlock()
		if got := r.Header.Get("User-Agent"); !strings.Contains(got, "b2ai-hf-model-mirror") {
			t.Errorf("upstream request without the sample user agent: %q", got)
		}
		p := r.URL.Path
		switch {
		case p == "/api/models/"+repo+"/revision/main" || p == "/api/models/"+repo+"/revision/"+commit:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": repo, "sha": commit})
		case p == "/api/models/"+repo+"/tree/"+commit:
			if r.URL.Query().Get("recursive") != "true" {
				t.Errorf("tree listing not recursive: %s", r.URL.RawQuery)
			}
			page := f.files
			if r.URL.Query().Get("cursor") == "" && len(f.files) > 1 {
				page = f.files[:1]
				w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?recursive=true&cursor=p2>; rel="next"`, r.Host, p))
			} else if r.URL.Query().Get("cursor") == "p2" {
				page = f.files[1:]
			}
			var out []map[string]any
			out = append(out, map[string]any{"type": "directory", "oid": strings.Repeat("9", 40), "size": 0, "path": "sub"})
			for _, uf := range page {
				e := map[string]any{"type": "file", "oid": hubOID(uf), "size": len(uf.data), "path": uf.path}
				if uf.lfs {
					e["lfs"] = map[string]any{"oid": sha(uf.data), "size": len(uf.data), "pointerSize": 134}
				}
				out = append(out, e)
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(p, "/"+repo+"/resolve/"+commit+"/"):
			path := strings.TrimPrefix(p, "/"+repo+"/resolve/"+commit+"/")
			for _, uf := range f.files {
				if uf.path == path {
					if uf.lfs && r.URL.Query().Get("cdn") == "" {
						http.Redirect(w, r, r.URL.Path+"?cdn=1", http.StatusFound)
						return
					}
					data := uf.data
					if path == f.corrupt {
						data = bytes.Repeat([]byte("x"), len(data))
					}
					_, _ = w.Write(data)
					return
				}
			}
			http.NotFound(w, r)
		default:
			w.Header().Set("X-Error-Code", "RepoNotFound")
			http.Error(w, `{"error":"Repository not found"}`, http.StatusNotFound)
		}
	})
}

func sampleFiles() []upFile {
	return []upFile{
		{path: "config.json", data: []byte(`{"hidden_size":128}`)},
		{path: "sub/model.bin", data: bytes.Repeat([]byte("weights!"), 4096), lfs: true},
		{path: "vocab.txt", data: []byte("[PAD]\n[UNK]\nhello\n")},
	}
}

type orderStore struct {
	*store.Memory
	mu   sync.Mutex
	puts []string
}

func (o *orderStore) Put(ctx context.Context, key string, r io.Reader, size int64, p func(int64)) (string, error) {
	o.mu.Lock()
	o.puts = append(o.puts, key)
	o.mu.Unlock()
	return o.Memory.Put(ctx, key, r, size, p)
}

func run(t *testing.T, hub *fakeHub, st store.Store, rev string) (*manifest.Manifest, string, error) {
	t.Helper()
	srv := httptest.NewServer(hub.handler(t))
	t.Cleanup(srv.Close)
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	var out bytes.Buffer
	m, err := Run(context.Background(), Options{
		Upstream: srv.URL, RepoID: repo, Revision: rev, Layout: layout, Store: st, Out: &out, Progress: &out,
	})
	return m, out.String(), err
}

func TestMirrorStoresFilesAndManifestUnderLayout(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	st := &orderStore{Memory: store.NewMemory()}
	m, out, err := run(t, hub, st, "main")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, out)
	}
	if m.Revision != commit || m.Requested != "main" || len(m.Files) != 3 {
		t.Fatalf("manifest = %+v", m)
	}
	prefix := "test-runs/test/nonce/mirror/" + repo + "/" + commit + "/"
	for _, uf := range sampleFiles() {
		rc, err := st.Get(context.Background(), prefix+"files/"+uf.path)
		if err != nil {
			t.Fatalf("%s not stored: %v", uf.path, err)
		}
		got, _ := io.ReadAll(rc)
		if !bytes.Equal(got, uf.data) {
			t.Fatalf("%s bytes differ", uf.path)
		}
		f, ok := m.Lookup(uf.path)
		if !ok || f.SHA256 != sha(uf.data) || f.GitOID != hubOID(uf) || f.LFS != uf.lfs || f.Size != int64(len(uf.data)) {
			t.Fatalf("manifest entry for %s = %+v", uf.path, f)
		}
	}
	if last := st.puts[len(st.puts)-1]; last != prefix+"manifest.json" {
		t.Fatalf("manifest must be written last, last put was %s", last)
	}
	rc, _ := st.Get(context.Background(), prefix+"manifest.json")
	data, _ := io.ReadAll(rc)
	if _, err := manifest.Decode(data, repo, commit); err != nil {
		t.Fatalf("stored manifest does not decode: %v", err)
	}
	for _, want := range []string{"[1/3]", "[3/3]", "100%", commit} {
		if !strings.Contains(out, want) {
			t.Errorf("progress output lacks %q:\n%s", want, out)
		}
	}
}

func TestMirrorRejectsCorruptUpstreamBytes(t *testing.T) {
	hub := &fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}
	st := store.NewMemory()
	_, _, err := run(t, hub, st, commit)
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("err = %v, want ErrIntegrity", err)
	}
	for _, k := range st.Keys() {
		if strings.HasSuffix(k, "manifest.json") || strings.HasSuffix(k, "sub/model.bin") {
			t.Fatalf("corrupt mirror left %s in storage", k)
		}
	}
}

func TestUpstreamNotFoundIsAnUpstreamError(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	srv := httptest.NewServer(hub.handler(t))
	defer srv.Close()
	layout, _ := manifest.NewLayout("")
	_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: "org/missing", Revision: "main",
		Layout: layout, Store: store.NewMemory(), Out: io.Discard})
	if !errors.Is(err, ErrUpstream) || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want ErrUpstream mentioning 404", err)
	}
}

func TestInvalidRepoIDRejectedBeforeAnyRequest(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	srv := httptest.NewServer(hub.handler(t))
	defer srv.Close()
	layout, _ := manifest.NewLayout("")
	for _, id := range []string{"../escape/x", "org/../x", "nonamespace"} {
		_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: id, Revision: "main",
			Layout: layout, Store: store.NewMemory(), Out: io.Discard})
		if !errors.Is(err, manifest.ErrInvalid) {
			t.Errorf("%q: err = %v, want manifest.ErrInvalid", id, err)
		}
	}
	if len(hub.requests) != 0 {
		t.Fatalf("invalid ids still reached upstream: %v", hub.requests)
	}
}

func TestInterruptedMirrorIsNotServedAndCanBeRerun(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	srv := httptest.NewServer(hub.handler(t))
	defer srv.Close()
	layout, _ := manifest.NewLayout("p/")
	st := store.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(ctx, Options{Upstream: srv.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st, Out: io.Discard}); err == nil {
		t.Fatal("a cancelled run reported success")
	}
	if _, err := st.Get(context.Background(), layout.ManifestKey(repo, commit)); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a cancelled run wrote a manifest")
	}
	if _, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st, Out: io.Discard}); err != nil {
		t.Fatalf("rerun after interruption failed: %v", err)
	}
}

func TestCleanupDeletesOnlyTheRevisionsOwnKeysAndAllTheirVersions(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	st := store.NewMemory()
	if _, _, err := run(t, hub, st, commit); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, k := range st.Keys() { // a second version of every key
		st.Commit(k, []byte("older version"))
	}
	neighbours := []string{
		"test-runs/test/nonce/mirror/" + repo + "/" + strings.Repeat("a", 40) + "/manifest.json",
		"test-runs/test/other-nonce/mirror/" + repo + "/" + commit + "/manifest.json",
		"unrelated/object",
	}
	for _, k := range neighbours {
		_, _ = st.Put(ctx, k, strings.NewReader("x"), 1, nil)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	var out bytes.Buffer
	n, err := Cleanup(ctx, st, layout, repo, commit, &out)
	if err != nil {
		t.Fatal(err)
	}
	if n != 8 {
		t.Fatalf("deleted %d versions, want 8 (4 keys x 2 versions)\n%s", n, out.String())
	}
	if got := strings.Join(st.Keys(), ","); got != strings.Join([]string{neighbours[0], neighbours[1], neighbours[2]}, ",") {
		t.Fatalf("remaining keys = %s", got)
	}
}

// A failed re-mirror can leave a file under files/ that the manifest does
// not list; cleanup still removes it, and nothing outside the revision.
func TestCleanupRemovesFilesTheManifestDoesNotList(t *testing.T) {
	st := store.NewMemory()
	if _, _, err := run(t, &fakeHub{files: sampleFiles()}, st, commit); err != nil {
		t.Fatal(err)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	stray := layout.FileKey(repo, commit, "not-in-manifest.bin")
	st.Commit(stray, []byte("left by a failed re-mirror"))
	other := layout.FileKey(repo, strings.Repeat("c", 40), "config.json")
	st.Commit(other, []byte("another revision"))
	var out bytes.Buffer
	n, err := Cleanup(context.Background(), st, layout, repo, commit, &out)
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 || strings.Contains(out.String(), "kept ") {
		t.Fatalf("deleted %d versions, want 5 (manifest, 3 listed files, 1 unlisted):\n%s", n, out.String())
	}
	if got := strings.Join(st.Keys(), ","); got != other {
		t.Fatalf("remaining keys = %s, want only %s", got, other)
	}
}

func TestCleanupRejectsInvalidInput(t *testing.T) {
	layout, _ := manifest.NewLayout("")
	if _, err := Cleanup(context.Background(), store.NewMemory(), layout, "../x/y", commit, io.Discard); !errors.Is(err, manifest.ErrInvalid) {
		t.Fatalf("err = %v, want manifest.ErrInvalid", err)
	}
}

func TestVerifyReadsBackEveryObjectAndDetectsTampering(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	st := store.NewMemory()
	if _, _, err := run(t, hub, st, commit); err != nil {
		t.Fatal(err)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	var out bytes.Buffer
	if err := Verify(context.Background(), st, layout, repo, commit, &out, io.Discard); err != nil {
		t.Fatalf("Verify on an intact mirror: %v", err)
	}
	key := layout.FileKey(repo, commit, "vocab.txt")
	for _, want := range []string{key, sha(sampleFiles()[2].data), "3 of 3 objects match"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("verify output lacks %q:\n%s", want, out.String())
		}
	}
	_, _ = st.Put(context.Background(), key, strings.NewReader("[PAD]\n[UNK]\nhellO\n"), 18, nil)
	if err := Verify(context.Background(), st, layout, repo, commit, io.Discard, io.Discard); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("Verify after tampering: err = %v, want ErrIntegrity", err)
	}
	st.Commit(key, append(append([]byte{}, sampleFiles()[2].data...), '!'))
	if err := Verify(context.Background(), st, layout, repo, commit, io.Discard, io.Discard); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("Verify of a stored object longer than the manifest: err = %v, want ErrIntegrity", err)
	}
	if err := Verify(context.Background(), st, layout, repo, strings.Repeat("b", 40), io.Discard, io.Discard); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("Verify of an unmirrored revision: err = %v, want store.ErrNotFound", err)
	}
}

type slowStore struct{ *store.Memory }

func (s slowStore) Put(ctx context.Context, key string, r io.Reader, size int64, p func(int64)) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	for i := int64(1); i <= 4; i++ { // upload in four slow steps after the download finished
		time.Sleep(30 * time.Millisecond)
		if p != nil {
			p(size * i / 4)
		}
	}
	return s.Memory.Put(ctx, key, bytes.NewReader(data), size, nil)
}

func TestProgressShowsDownloadAndUploadAdvancing(t *testing.T) {
	old := ProgressInterval
	ProgressInterval = 10 * time.Millisecond
	defer func() { ProgressInterval = old }()
	hub := &fakeHub{files: sampleFiles()}
	_, out, err := run(t, hub, slowStore{store.NewMemory()}, commit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "downloaded 100%") || !strings.Contains(out, "uploaded to B2") {
		t.Fatalf("progress lines do not report download and upload separately:\n%s", out)
	}
	if !regexp.MustCompile(`uploaded to B2 (25|50|75)%`).MatchString(out) {
		t.Fatalf("no intermediate upload percentage:\n%s", out)
	}
}

type slowReader struct {
	r     io.Reader
	delay time.Duration
}

func (s slowReader) Read(p []byte) (int, error) {
	time.Sleep(s.delay)
	if len(p) > 4096 {
		p = p[:4096]
	}
	return s.r.Read(p)
}

type slowReadStore struct{ *store.Memory }

func (s slowReadStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	rc, err := s.Memory.GetRange(ctx, key, offset, length)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(slowReader{rc, 5 * time.Millisecond}), nil
}

func TestVerifyShowsReadBackProgress(t *testing.T) {
	old := ProgressInterval
	ProgressInterval = 10 * time.Millisecond
	defer func() { ProgressInterval = old }()
	hub := &fakeHub{files: sampleFiles()}
	mem := store.NewMemory()
	if _, _, err := run(t, hub, mem, commit); err != nil {
		t.Fatal(err)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	var out bytes.Buffer
	if err := Verify(context.Background(), slowReadStore{mem}, layout, repo, commit, &out, &out); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`\[2/3\] sub/model.bin  read back from B2 [0-9]{1,2}%`).MatchString(out.String()) {
		t.Fatalf("no intermediate read-back progress for the large object:\n%s", out.String())
	}
}

func TestUpstream401And403MeanNotFoundPrivateOrGated(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		layout, _ := manifest.NewLayout("")
		_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: "org/gated", Revision: "main",
			Layout: layout, Store: store.NewMemory(), Out: io.Discard})
		srv.Close()
		if !errors.Is(err, ErrUpstream) || !strings.Contains(err.Error(), "not found, private or gated") ||
			!strings.Contains(err.Error(), "sends no Hub token") {
			t.Errorf("HTTP %d: err = %v", code, err)
		}
	}
}

func TestUpstreamResponseHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	layout, _ := manifest.NewLayout("")
	start := time.Now()
	_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: repo, Revision: "main", Layout: layout,
		Store: store.NewMemory(), Out: io.Discard, HeaderTimeout: 100 * time.Millisecond})
	if !errors.Is(err, ErrUpstream) || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %s, want a bounded ErrUpstream", err, time.Since(start))
	}
}

func TestUpstreamStalledDownloadTimesOut(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	release := make(chan struct{})
	inner := hub.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/resolve/") && strings.HasSuffix(r.URL.Path, "model.bin") {
			w.Header().Set("Content-Length", "32768")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			<-release // never sends the rest
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer close(release)
	layout, _ := manifest.NewLayout("p/")
	st := store.NewMemory()
	start := time.Now()
	_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: repo, Revision: commit, Layout: layout,
		Store: st, Out: io.Discard, IdleTimeout: 150 * time.Millisecond})
	if !errors.Is(err, ErrUpstream) || !strings.Contains(err.Error(), "stalled") || time.Since(start) > 3*time.Second {
		t.Fatalf("err = %v after %s, want ErrUpstream mentioning stalled", err, time.Since(start))
	}
	if _, err := st.Get(context.Background(), layout.ManifestKey(repo, commit)); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a stalled run wrote a manifest")
	}
}

func TestCancelDuringUpstreamGETIsInterrupted(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	layout, _ := manifest.NewLayout("")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := Run(ctx, Options{Upstream: srv.URL, RepoID: repo, Revision: "main", Layout: layout,
		Store: store.NewMemory(), Out: io.Discard})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want an interrupted error wrapping context.Canceled", err)
	}
}

type blockingReadStore struct{ *store.Memory }

func (s blockingReadStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return io.NopCloser(ctxReader{ctx}), nil
}

type ctxReader struct{ ctx context.Context }

func (c ctxReader) Read([]byte) (int, error) { <-c.ctx.Done(); return 0, c.ctx.Err() }

func TestCancelDuringStoreReadIsInterrupted(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	mem := store.NewMemory()
	if _, _, err := run(t, hub, mem, commit); err != nil {
		t.Fatal(err)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	err := Verify(ctx, blockingReadStore{mem}, layout, repo, commit, io.Discard, io.Discard)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want an interrupted error wrapping context.Canceled", err)
	}
}

// failingPutStore fails every Put of a file key with a storage error and, as
// the store.Store contract says, reports no version id with the error. It
// counts DeleteVersion calls.
type failingPutStore struct {
	*store.Memory
	deletes int
}

func (f *failingPutStore) Put(ctx context.Context, key string, r io.Reader, size int64, p func(int64)) (string, error) {
	if strings.Contains(key, "/files/") {
		_, _ = io.Copy(io.Discard, r)
		return "", fmt.Errorf("%w: finish upload of %s: service unavailable", store.ErrB2, key)
	}
	return f.Memory.Put(ctx, key, r, size, p)
}

func (f *failingPutStore) DeleteVersion(ctx context.Context, v store.Version) error {
	f.deletes++
	return f.Memory.DeleteVersion(ctx, v)
}

// failingDeleteStore cannot delete anything.
type failingDeleteStore struct{ *store.Memory }

func (failingDeleteStore) DeleteVersion(_ context.Context, v store.Version) error {
	return fmt.Errorf("%w: delete %s: service unavailable", store.ErrB2, v.Key)
}

func brokenUpstream(t *testing.T, mode string) *httptest.Server {
	hub := &fakeHub{files: sampleFiles()}
	inner := hub.handler(t)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/resolve/") || !strings.HasSuffix(r.URL.Path, "model.bin") {
			inner.ServeHTTP(w, r)
			return
		}
		half := sampleFiles()[1].data[:16384]
		switch mode {
		case "reset":
			w.Header().Set("Content-Length", "32768")
			w.WriteHeader(200)
			_, _ = w.Write(half)
			w.(http.Flusher).Flush()
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case "short":
			w.Header().Set("Content-Length", fmt.Sprint(len(half)))
			_, _ = w.Write(half)
		}
	}))
}

func TestUpstreamFailureStoresNothingAndIsAnUpstreamError(t *testing.T) {
	for _, mode := range []string{"reset", "short"} {
		srv := brokenUpstream(t, mode)
		layout, _ := manifest.NewLayout("p/")
		mem := store.NewMemory()
		_, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: repo, Revision: commit,
			Layout: layout, Store: mem, Out: io.Discard})
		srv.Close()
		if !errors.Is(err, ErrUpstream) || errors.Is(err, store.ErrB2) {
			t.Errorf("%s: err = %v, want ErrUpstream (exit 4) and not ErrB2", mode, err)
		}
		t.Logf("%s: %v", mode, err)
		if err != nil && regexp.MustCompile(`\d+\.\d+\.\d+\.\d+|\[::1\]`).MatchString(err.Error()) {
			t.Errorf("%s: error exposes a network address: %v", mode, err)
		}
		if err != nil && !strings.Contains(err.Error(), "/"+repo+"/resolve/"+commit+"/sub/model.bin") {
			t.Errorf("%s: error does not name the URL path: %v", mode, err)
		}
		for _, k := range mem.Keys() {
			if strings.HasSuffix(k, "sub/model.bin") || strings.HasSuffix(k, "manifest.json") {
				t.Errorf("%s: %s left in storage after the upstream failure", mode, k)
			}
		}
	}
}

func TestStoreErrorOnPutLeavesEarlierVersionsAlone(t *testing.T) {
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	key := layout.FileKey(repo, commit, "config.json")
	mem := store.NewMemory()
	earlier := mem.Commit(key, []byte("left by an interrupted run"))
	st := &failingPutStore{Memory: mem}
	if _, _, err := run(t, &fakeHub{files: sampleFiles()}, st, commit); !errors.Is(err, store.ErrB2) {
		t.Fatalf("err = %v, want the store error", err)
	}
	vs, _ := mem.Versions(context.Background(), key)
	if len(vs) != 1 || vs[0].ID != earlier || st.deletes != 0 {
		t.Fatalf("versions %v, %d deletes: a failed Put must not touch versions it did not create", vs, st.deletes)
	}
}

func TestIntegrityMismatchSaysWhenItsVersionCouldNotBeDeleted(t *testing.T) {
	hub := &fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}
	_, _, err := run(t, hub, failingDeleteStore{store.NewMemory()}, commit)
	if !errors.Is(err, ErrIntegrity) {
		t.Fatalf("err = %v, want ErrIntegrity", err)
	}
	if strings.Contains(err.Error(), "was deleted") || !strings.Contains(err.Error(), "could not delete") {
		t.Fatalf("err = %v, want it to say the version could not be deleted", err)
	}
	if _, _, err := run(t, hub, store.NewMemory(), commit); err == nil || !strings.Contains(err.Error(), "was deleted") {
		t.Fatalf("err = %v, want it to say the version was deleted", err)
	}
}

// A re-mirror of a revision that is already served skips every file whose
// manifest entry matches the Hub listing and whose stored size matches, so a
// broken or corrupt upstream cannot write a new version of a served key.
func TestRemirrorOfAServedRevisionRewritesNoServedFile(t *testing.T) {
	layout, _ := manifest.NewLayout("p/")
	for _, mode := range []string{"reset", "short", "corrupt"} {
		mem := store.NewMemory()
		good := httptest.NewServer((&fakeHub{files: sampleFiles()}).handler(t))
		_, err := Run(context.Background(), Options{Upstream: good.URL, RepoID: repo, Revision: commit,
			Layout: layout, Store: mem})
		good.Close()
		if err != nil {
			t.Fatal(err)
		}
		var bad *httptest.Server
		if mode == "corrupt" {
			bad = httptest.NewServer((&fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}).handler(t))
		} else {
			bad = brokenUpstream(t, mode)
		}
		st := &orderStore{Memory: mem}
		var progress bytes.Buffer
		_, err = Run(context.Background(), Options{Upstream: bad.URL, RepoID: repo, Revision: commit,
			Layout: layout, Store: st, Progress: &progress})
		bad.Close()
		if err != nil {
			t.Errorf("%s: re-mirror of a served revision failed: %v", mode, err)
		}
		for _, k := range st.puts {
			if strings.Contains(k, "/files/") {
				t.Errorf("%s: re-mirror wrote %s again", mode, k)
			}
		}
		if !strings.Contains(progress.String(), "already in B2") {
			t.Errorf("%s: progress does not say which files were skipped:\n%s", mode, progress.String())
		}
		if err := Verify(context.Background(), mem, layout, repo, commit, io.Discard, io.Discard); err != nil {
			t.Errorf("%s: the served revision broke: %v", mode, err)
		}
		for _, f := range sampleFiles() {
			if vs, _ := mem.Versions(context.Background(), layout.FileKey(repo, commit, f.path)); len(vs) != 1 {
				t.Errorf("%s: %s has %d versions, want 1", mode, f.path, len(vs))
			}
		}
	}
}

type orderDeleteStore struct {
	*store.Memory
	deleted []string
}

func (o *orderDeleteStore) DeleteVersion(ctx context.Context, v store.Version) error {
	o.deleted = append(o.deleted, v.Key)
	return o.Memory.DeleteVersion(ctx, v)
}

func TestCleanupDeletesTheManifestFirst(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	mem := store.NewMemory()
	if _, _, err := run(t, hub, mem, commit); err != nil {
		t.Fatal(err)
	}
	layout, _ := manifest.NewLayout("test-runs/test/nonce/")
	st := &orderDeleteStore{Memory: mem}
	if _, err := Cleanup(context.Background(), st, layout, repo, commit, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(st.deleted) == 0 || st.deleted[0] != layout.ManifestKey(repo, commit) {
		t.Fatalf("delete order = %v, want the manifest first", st.deleted)
	}
}

func TestInterruptNamesTheFileBeingMirrored(t *testing.T) {
	hub := &fakeHub{files: sampleFiles()}
	inner := hub.handler(t)
	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "model.bin") && r.URL.Query().Get("cdn") != "" {
			cancel()
			<-r.Context().Done()
			return
		}
		inner.ServeHTTP(w, r)
	}))
	defer srv.Close()
	layout, _ := manifest.NewLayout("")
	var out bytes.Buffer
	_, err := Run(ctx, Options{Upstream: srv.URL, RepoID: repo, Revision: commit, Layout: layout,
		Store: store.NewMemory(), Out: io.Discard, Progress: &out})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted while mirroring sub/model.bin") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out.String(), "asking the Hub for "+repo+"@"+commit) {
		t.Fatalf("no 'asking the Hub' line before the metadata requests:\n%s", out.String())
	}
}

func TestUpstreamNetworkErrorsHideAddresses(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens there any more: connection refused
	layout, _ := manifest.NewLayout("")
	_, err := Run(context.Background(), Options{Upstream: url, RepoID: repo, Revision: "main",
		Layout: layout, Store: store.NewMemory(), Out: io.Discard})
	if !errors.Is(err, ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream", err)
	}
	if regexp.MustCompile(`\d+\.\d+\.\d+\.\d+|\[::1\]|->`).MatchString(err.Error()) {
		t.Fatalf("error exposes a network address: %v", err)
	}
	if !strings.Contains(err.Error(), "/api/models/"+repo+"/revision/main") || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error lacks the URL path or the error class: %v", err)
	}
}

// Progress (status lines and the 2-second tickers) goes to Options.Progress,
// which the CLI points at stderr; Out (stdout) carries only results.
func TestProgressGoesToTheProgressWriterAndResultsToOut(t *testing.T) {
	old := ProgressInterval
	ProgressInterval = 10 * time.Millisecond
	defer func() { ProgressInterval = old }()
	srv := httptest.NewServer((&fakeHub{files: sampleFiles()}).handler(t))
	defer srv.Close()
	layout, _ := manifest.NewLayout("p/")
	mem := store.NewMemory()
	var out, progress bytes.Buffer
	if _, err := Run(context.Background(), Options{Upstream: srv.URL, RepoID: repo, Revision: commit, Layout: layout,
		Store: slowStore{mem}, Out: &out, Progress: &progress}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"asking the Hub", "resolved ", "mirroring 3 files", "[1/3] config.json", "uploaded to B2"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("progress lacks %q:\n%s", want, progress.String())
		}
	}
	if got := strings.TrimSpace(out.String()); strings.Count(got, "\n") != 0 ||
		!strings.Contains(got, layout.ManifestKey(repo, commit)) || !strings.Contains(got, "is now served") {
		t.Errorf("mirror stdout should be the one result line, got:\n%s", out.String())
	}

	out.Reset()
	progress.Reset()
	if err := Verify(context.Background(), slowReadStore{mem}, layout, repo, commit, &out, &progress); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "read back from B2") {
		t.Errorf("verify progress lacks the read-back ticker:\n%s", progress.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "ok  key=") || !strings.Contains(lines[3], "3 of 3 objects match") {
		t.Errorf("verify stdout should be 3 ok lines and the summary, got:\n%s", out.String())
	}
	if strings.Contains(out.String(), "read back from B2") {
		t.Errorf("verify progress leaked to stdout:\n%s", out.String())
	}
}
