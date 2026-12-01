package hub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

const (
	repo = "org/model"
	sha  = "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837"
	sha2 = "0000000000000000000000000000000000000000"
)

var (
	configBytes = []byte(`{"hidden_size": 128}`)
	weights     = []byte("0123456789abcdefghijklmnopqrstuvwxyz")
)

func hexSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func setup(t *testing.T) (*Server, *store.Memory, *bytes.Buffer) {
	t.Helper()
	ctx := context.Background()
	mem := store.NewMemory()
	layout, err := manifest.NewLayout("test-runs/test/run/")
	if err != nil {
		t.Fatal(err)
	}
	m := &manifest.Manifest{Schema: 1, RepoID: repo, Revision: sha, Files: []manifest.File{
		{Path: "config.json", Size: int64(len(configBytes)), SHA256: hexSHA(configBytes), GitOID: strings.Repeat("1", 40)},
		{Path: "sub/model.bin", Size: int64(len(weights)), SHA256: hexSHA(weights), GitOID: strings.Repeat("2", 40), LFS: true},
	}}
	data, _ := m.Encode()
	_, _ = mem.Put(ctx, layout.ManifestKey(repo, sha), bytes.NewReader(data), int64(len(data)), nil)
	_, _ = mem.Put(ctx, layout.FileKey(repo, sha, "config.json"), bytes.NewReader(configBytes), int64(len(configBytes)), nil)
	_, _ = mem.Put(ctx, layout.FileKey(repo, sha, "sub/model.bin"), bytes.NewReader(weights), int64(len(weights)), nil)
	var log bytes.Buffer
	return New(mem, layout, &log), mem, &log
}

func do(s http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://mirror.test"+target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	return w
}

func TestRevisionInfoListsSiblings(t *testing.T) {
	s, _, _ := setup(t)
	w := do(s, "GET", "/api/models/"+repo+"/revision/"+sha, nil)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var info struct {
		ID       string `json:"id"`
		SHA      string `json:"sha"`
		Siblings []struct {
			RFilename string `json:"rfilename"`
			Size      *int64 `json:"size"`
			LFS       *struct {
				SHA256      string `json:"sha256"`
				Size        int64  `json:"size"`
				PointerSize int64  `json:"pointerSize"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.ID != repo || info.SHA != sha || len(info.Siblings) != 2 || info.Siblings[0].RFilename != "config.json" {
		t.Fatalf("unexpected info: %+v", info)
	}
	w = do(s, "GET", "/api/models/"+repo+"/revision/"+sha+"?blobs=true", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &info)
	if info.Siblings[1].Size == nil || *info.Siblings[1].Size != int64(len(weights)) ||
		info.Siblings[1].LFS == nil || info.Siblings[1].LFS.SHA256 != hexSHA(weights) {
		t.Fatalf("blobs=true did not include size and lfs: %+v", info.Siblings[1])
	}
}

func TestUnmirroredRevisionReturnsClear404(t *testing.T) {
	s, _, _ := setup(t)
	for _, target := range []string{
		"/api/models/" + repo + "/revision/" + sha2,
		"/api/models/" + repo + "/tree/" + sha2,
		"/" + repo + "/resolve/" + sha2 + "/config.json",
		"/api/models/other/model/revision/" + sha,
	} {
		w := do(s, "GET", target, nil)
		if w.Code != 404 || w.Header().Get("X-Error-Code") != "RevisionNotFound" {
			t.Errorf("%s: status %d code %q, want 404 RevisionNotFound", target, w.Code, w.Header().Get("X-Error-Code"))
		}
		if !strings.Contains(w.Body.String(), "not mirrored") {
			t.Errorf("%s: body %q does not say the revision is not mirrored", target, w.Body)
		}
	}
}

func TestBranchNamesAreNotServed(t *testing.T) {
	s, _, _ := setup(t)
	for _, target := range []string{"/api/models/" + repo + "/revision/main", "/" + repo + "/resolve/main/config.json", "/api/models/" + repo} {
		w := do(s, "GET", target, nil)
		if w.Code != 404 || w.Header().Get("X-Error-Code") != "RevisionNotFound" || !strings.Contains(w.Body.String(), "commit") {
			t.Errorf("%s: status %d code %q body %q", target, w.Code, w.Header().Get("X-Error-Code"), w.Body)
		}
	}
}

func TestTreeListsFilesLikeTheHub(t *testing.T) {
	s, _, _ := setup(t)
	w := do(s, "GET", "/api/models/"+repo+"/tree/"+sha+"?recursive=true&expand=false", nil)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var entries []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, e := range entries {
		if e["type"] == "file" {
			files = append(files, e["path"].(string))
		}
	}
	if strings.Join(files, ",") != "config.json,sub/model.bin" {
		t.Fatalf("files = %v", files)
	}
	for _, e := range entries {
		if e["path"] == "sub/model.bin" {
			lfs, ok := e["lfs"].(map[string]any)
			if !ok || lfs["oid"] != hexSHA(weights) || e["oid"] != strings.Repeat("2", 40) {
				t.Fatalf("LFS entry = %v", e)
			}
		}
	}
	// Non-recursive listing at the root shows the folder, not its files.
	w = do(s, "GET", "/api/models/"+repo+"/tree/"+sha, nil)
	_ = json.Unmarshal(w.Body.Bytes(), &entries)
	if len(entries) != 2 || entries[1]["type"] != "directory" || entries[1]["path"] != "sub" {
		t.Fatalf("root listing = %v", entries)
	}
	w = do(s, "GET", "/api/models/"+repo+"/tree/"+sha+"/sub", nil)
	_ = json.Unmarshal(w.Body.Bytes(), &entries)
	if len(entries) != 1 || entries[0]["path"] != "sub/model.bin" {
		t.Fatalf("sub listing = %v", entries)
	}
}

func TestHeadResolveSendsHubMetadataHeaders(t *testing.T) {
	s, mem, _ := setup(t)
	w := do(s, "HEAD", "/"+repo+"/resolve/"+sha+"/sub/model.bin", nil)
	if w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("HEAD status %d body %d bytes", w.Code, w.Body.Len())
	}
	h := w.Header()
	want := map[string]string{
		"ETag": `"` + hexSHA(weights) + `"`, "X-Linked-Etag": `"` + hexSHA(weights) + `"`,
		"X-Repo-Commit": sha, "X-Linked-Size": fmt.Sprint(len(weights)),
		"Content-Length": fmt.Sprint(len(weights)), "Accept-Ranges": "bytes",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-xet") {
			t.Errorf("unexpected Xet header %s", k)
		}
	}
	if len(mem.RangeReads) != 0 {
		t.Errorf("HEAD read object bytes from storage: %v", mem.RangeReads)
	}
	w = do(s, "HEAD", "/"+repo+"/resolve/"+sha+"/config.json", nil)
	if w.Header().Get("ETag") != `"`+strings.Repeat("1", 40)+`"` {
		t.Errorf("non-LFS ETag = %q, want the git blob id", w.Header().Get("ETag"))
	}
}

func TestGetResolveStreamsWholeFile(t *testing.T) {
	s, _, _ := setup(t)
	w := do(s, "GET", "/"+repo+"/resolve/"+sha+"/sub/model.bin", nil)
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), weights) {
		t.Fatalf("status %d body %q", w.Code, w.Body)
	}
}

func TestRangeRequestsAreServedFromRangedStorageReads(t *testing.T) {
	s, mem, log := setup(t)
	key := "test-runs/test/run/mirror/" + repo + "/" + sha + "/files/sub/model.bin"
	n := len(weights)
	cases := []struct {
		rng, body, cr, read string
	}{
		{"bytes=2-5", "2345", fmt.Sprintf("bytes 2-5/%d", n), key + " 2 4"},
		{"bytes=30-", string(weights[30:]), fmt.Sprintf("bytes 30-%d/%d", n-1, n), fmt.Sprintf("%s 30 %d", key, n-30)},
		{"bytes=-3", "xyz", fmt.Sprintf("bytes %d-%d/%d", n-3, n-1, n), fmt.Sprintf("%s %d 3", key, n-3)},
		{"bytes=34-1000", "yz", fmt.Sprintf("bytes 34-%d/%d", n-1, n), key + " 34 2"},
	}
	for _, c := range cases {
		mem.RangeReads = nil
		w := do(s, "GET", "/"+repo+"/resolve/"+sha+"/sub/model.bin", map[string]string{"Range": c.rng})
		if w.Code != 206 || w.Body.String() != c.body || w.Header().Get("Content-Range") != c.cr {
			t.Errorf("%s: status %d body %q content-range %q", c.rng, w.Code, w.Body, w.Header().Get("Content-Range"))
		}
		if len(mem.RangeReads) != 1 || mem.RangeReads[0] != c.read {
			t.Errorf("%s: storage reads %v, want [%s]", c.rng, mem.RangeReads, c.read)
		}
	}
	if !strings.Contains(log.String(), "status=206") || !strings.Contains(log.String(), "b2_range=2+4") {
		t.Errorf("request log does not record the ranged B2 read: %s", log)
	}
}

func TestUnsatisfiableRangeIs416(t *testing.T) {
	s, mem, _ := setup(t)
	w := do(s, "GET", "/"+repo+"/resolve/"+sha+"/sub/model.bin", map[string]string{"Range": "bytes=100-200"})
	if w.Code != 416 || w.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(weights)) {
		t.Fatalf("status %d content-range %q", w.Code, w.Header().Get("Content-Range"))
	}
	if len(mem.RangeReads) != 0 {
		t.Fatalf("416 still read from storage: %v", mem.RangeReads)
	}
}

func TestMissingFileIsEntryNotFound(t *testing.T) {
	s, _, _ := setup(t)
	w := do(s, "GET", "/"+repo+"/resolve/"+sha+"/nope.txt", nil)
	if w.Code != 404 || w.Header().Get("X-Error-Code") != "EntryNotFound" {
		t.Fatalf("status %d code %q", w.Code, w.Header().Get("X-Error-Code"))
	}
}

func TestPathTraversalRejectedWithoutTouchingStorage(t *testing.T) {
	s, mem, _ := setup(t)
	for _, target := range []string{
		"/" + repo + "/resolve/" + sha + "/..%2Fmanifest.json",
		"/" + repo + "/resolve/" + sha + "/sub/..%2F..%2F..%2Fmanifest.json",
		"/" + repo + "/resolve/" + sha + "/sub%2F..%2F..%2Fmanifest.json",
		"/org/..%2Fmodel/resolve/" + sha + "/config.json",
		"/api/models/..%2F..%2Fx/y/revision/" + sha,
		"/api/models/org/mo%5Cdel/tree/" + sha,
	} {
		before := len(mem.RangeReads)
		w := do(s, "GET", target, nil)
		if w.Code != 400 {
			t.Errorf("%s: status %d, want 400", target, w.Code)
		}
		if len(mem.RangeReads) != before {
			t.Errorf("%s: storage was read", target)
		}
	}
}

func TestReadOnly(t *testing.T) {
	s, mem, _ := setup(t)
	keys := mem.Keys()
	for _, m := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		w := do(s, m, "/"+repo+"/resolve/"+sha+"/config.json", nil)
		if w.Code != 405 {
			t.Errorf("%s: status %d, want 405", m, w.Code)
		}
	}
	if strings.Join(mem.Keys(), ",") != strings.Join(keys, ",") {
		t.Fatal("a write method changed storage")
	}
	if w := do(s, "GET", "/healthz", nil); w.Code != 200 {
		t.Errorf("healthz status %d", w.Code)
	}
	if w := do(s, "GET", "/datasets/org/x/resolve/"+sha+"/a", nil); w.Code != 404 {
		t.Errorf("dataset route status %d, want 404", w.Code)
	}
}

type failingStore struct{ store.Store }

func (failingStore) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, fmt.Errorf("%w: read manifest: connection reset", store.ErrB2)
}

func TestStorageFailureIs502AndSecretFree(t *testing.T) {
	layout, _ := manifest.NewLayout("")
	s := New(failingStore{store.NewMemory()}, layout, io.Discard)
	w := do(s, "GET", "/api/models/"+repo+"/revision/"+sha, nil)
	if w.Code != 502 {
		t.Fatalf("status %d, want 502", w.Code)
	}
	if strings.Contains(w.Body.String(), "connection reset") {
		t.Fatalf("internal error detail leaked to the client: %s", w.Body)
	}
}

func TestRequestLogCountsJSONResponseBytes(t *testing.T) {
	s, _, log := setup(t)
	for _, target := range []string{"/api/models/" + repo + "/revision/" + sha, "/api/models/" + repo + "/tree/" + sha + "?recursive=true"} {
		log.Reset()
		w := do(s, "GET", target, nil)
		want := fmt.Sprintf("status=200 bytes=%d ", w.Body.Len())
		if w.Body.Len() == 0 || !strings.Contains(log.String(), want) {
			t.Errorf("%s: log %q does not contain %q", target, log.String(), want)
		}
	}
}

func TestRequestLogCountsErrorAndHealthBytes(t *testing.T) {
	s, _, log := setup(t)
	for _, target := range []string{"/healthz", "/api/models/" + repo + "/revision/" + sha2} {
		log.Reset()
		w := do(s, "GET", target, nil)
		want := fmt.Sprintf(" bytes=%d ", w.Body.Len())
		if w.Body.Len() == 0 || !strings.Contains(log.String(), want) {
			t.Errorf("%s: log %q does not contain %q", target, log.String(), want)
		}
	}
}

func TestRequestLogRecordsManifestReads(t *testing.T) {
	s, mem, log := setup(t)
	do(s, "GET", "/api/models/"+repo+"/revision/"+sha, nil)
	if !strings.Contains(log.String(), "b2_manifest=read") {
		t.Errorf("first request: %s", log)
	}
	log.Reset()
	do(s, "GET", "/"+repo+"/resolve/"+sha+"/config.json", nil)
	if !strings.Contains(log.String(), "b2_manifest=cache") || !strings.Contains(log.String(), "b2_read=full") {
		t.Errorf("cached request: %s", log)
	}
	log.Reset()
	do(s, "GET", "/api/models/"+repo+"/revision/"+sha2, nil)
	if !strings.Contains(log.String(), "b2_manifest=not_found") {
		t.Errorf("unmirrored revision: %s", log)
	}
	// A file the manifest lists but B2 no longer has.
	key := "test-runs/test/run/mirror/" + repo + "/" + sha + "/files/config.json"
	vs, _ := mem.Versions(context.Background(), key)
	for _, v := range vs {
		_ = mem.DeleteVersion(context.Background(), v)
	}
	log.Reset()
	w := do(s, "GET", "/"+repo+"/resolve/"+sha+"/config.json", nil)
	if w.Code != 404 || !strings.Contains(log.String(), "b2_error=not_found") {
		t.Errorf("missing object: status %d log %s", w.Code, log)
	}
}

type brokenReadStore struct{ *store.Memory }

func (b brokenReadStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader("0123"), errReader{})), nil
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, fmt.Errorf("b2 download reset") }

type failingWriter struct{ *httptest.ResponseRecorder }

func (f failingWriter) Write([]byte) (int, error) { return 0, fmt.Errorf("broken pipe") }

func TestRequestLogSeparatesB2ReadErrorsFromClientAborts(t *testing.T) {
	_, mem, _ := setup(t)
	layout, _ := manifest.NewLayout("test-runs/test/run/")
	var log bytes.Buffer
	s := New(brokenReadStore{mem}, layout, &log)
	do(s, "GET", "/"+repo+"/resolve/"+sha+"/sub/model.bin", nil)
	if !strings.Contains(log.String(), "b2_read_error=") || strings.Contains(log.String(), "client_aborted") {
		t.Errorf("B2 read failure not tagged as such: %s", log.String())
	}
	log.Reset()
	s2 := New(mem, layout, &log)
	req := httptest.NewRequest("GET", "http://mirror.test/"+repo+"/resolve/"+sha+"/sub/model.bin", nil)
	s2.ServeHTTP(failingWriter{httptest.NewRecorder()}, req)
	if !strings.Contains(log.String(), "client_aborted") || strings.Contains(log.String(), "b2_read_error") {
		t.Errorf("client write failure not tagged client_aborted: %s", log.String())
	}
}

type ctxBlockingStore struct {
	*store.Memory
	midStream bool
}

func (c ctxBlockingStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if !c.midStream {
		<-ctx.Done()
		return nil, fmt.Errorf("interrupted: read %s: %w", key, ctx.Err())
	}
	return io.NopCloser(io.MultiReader(strings.NewReader("0123"), ctxWait{ctx})), nil
}

type ctxWait struct{ ctx context.Context }

func (c ctxWait) Read([]byte) (int, error) { <-c.ctx.Done(); return 0, c.ctx.Err() }

func TestClientDisconnectIsTaggedClientAborted(t *testing.T) {
	_, mem, _ := setup(t)
	layout, _ := manifest.NewLayout("test-runs/test/run/")
	for _, mid := range []bool{false, true} {
		var log bytes.Buffer
		s := New(ctxBlockingStore{mem, mid}, layout, &log)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		req := httptest.NewRequest("GET", "http://mirror.test/"+repo+"/resolve/"+sha+"/sub/model.bin", nil).WithContext(ctx)
		s.ServeHTTP(httptest.NewRecorder(), req)
		if !strings.Contains(log.String(), "client_aborted") || strings.Contains(log.String(), "b2_error") ||
			strings.Contains(log.String(), "b2_read_error") {
			t.Errorf("midStream=%v: a client disconnect was not tagged client_aborted: %s", mid, log.String())
		}
	}
}

// shortReadStore returns fewer bytes than the manifest lists, ending with a
// clean io.EOF, for both whole and ranged reads.
type shortReadStore struct{ *store.Memory }

func (s shortReadStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.GetRange(ctx, key, 0, -1)
}

func (s shortReadStore) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasSuffix(key, "manifest.json") {
		return s.Memory.GetRange(ctx, key, offset, length)
	}
	return io.NopCloser(strings.NewReader("0123")), nil
}

func TestRequestLogTagsAShortB2Read(t *testing.T) {
	_, mem, _ := setup(t)
	layout, _ := manifest.NewLayout("test-runs/test/run/")
	for _, hdr := range []map[string]string{nil, {"Range": "bytes=2-20"}} {
		var log bytes.Buffer
		s := New(shortReadStore{mem}, layout, &log)
		do(s, "GET", "/"+repo+"/resolve/"+sha+"/sub/model.bin", hdr)
		if !strings.Contains(log.String(), "b2_short_read=4/") || strings.Contains(log.String(), "client_aborted") {
			t.Errorf("range %v: a B2 read that ended early was not tagged: %s", hdr, log.String())
		}
	}
}
