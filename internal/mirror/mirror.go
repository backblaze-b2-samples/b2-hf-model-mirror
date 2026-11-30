// Package mirror copies one pinned Hugging Face model revision into B2 and
// removes it again. Files are streamed from the upstream Hub straight into B2
// while their SHA-256 and git blob id are computed and checked against what
// the Hub reports; manifest.json is written last, so an interrupted or
// rejected run never becomes a served revision.
package mirror

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

var (
	// ErrUpstream means the upstream Hub could not be reached or refused a request.
	ErrUpstream = errors.New("upstream error")
	// ErrIntegrity means bytes stored in B2 do not match what the Hub reports.
	ErrIntegrity = errors.New("integrity error")
)

// UserAgent identifies the sample to the upstream Hub as well.
const UserAgent = "b2ai-hf-model-mirror"

// ProgressInterval is how often a running transfer prints its progress.
var ProgressInterval = 2 * time.Second

// Options configures one mirror run.
type Options struct {
	Upstream string // e.g. https://huggingface.co
	RepoID   string
	Revision string // commit hash, branch or tag; stored under the resolved commit
	Layout   manifest.Layout
	Store    store.Store
	Out      io.Writer
	Client   *http.Client // optional; built from the timeouts below when nil

	// HeaderTimeout bounds the wait for upstream response headers (default 30s).
	HeaderTimeout time.Duration
	// IdleTimeout aborts an upstream response body that sends nothing for this long (default 60s).
	IdleTimeout time.Duration
}

type upstreamEntry struct {
	Type string `json:"type"`
	OID  string `json:"oid"`
	Size int64  `json:"size"`
	Path string `json:"path"`
	LFS  *struct {
		OID  string `json:"oid"`
		Size int64  `json:"size"`
	} `json:"lfs"`
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Run mirrors opts.RepoID at opts.Revision and returns the stored manifest.
func Run(ctx context.Context, opts Options) (*manifest.Manifest, error) {
	if err := manifest.ValidateRepoID(opts.RepoID); err != nil {
		return nil, err
	}
	if opts.Revision == "" || strings.ContainsAny(opts.Revision, "\x00\\") || strings.Contains(opts.Revision, "..") {
		return nil, fmt.Errorf("%w revision %q", manifest.ErrInvalid, opts.Revision)
	}
	if opts.HeaderTimeout <= 0 {
		opts.HeaderTimeout = 30 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = 60 * time.Second
	}
	if opts.Client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = opts.HeaderTimeout
		opts.Client = &http.Client{Transport: tr}
	}
	up := strings.TrimSuffix(opts.Upstream, "/")
	out := opts.Out

	fmt.Fprintf(out, "asking the Hub for %s@%s ...\n", opts.RepoID, opts.Revision)
	var info struct {
		SHA string `json:"sha"`
	}
	if err := getJSON(ctx, opts, up+"/api/models/"+opts.RepoID+"/revision/"+url.PathEscape(opts.Revision), &info, nil); err != nil {
		return nil, err
	}
	if !commitRE.MatchString(info.SHA) {
		return nil, fmt.Errorf("%w: revision info for %s@%s has no commit hash", ErrUpstream, opts.RepoID, opts.Revision)
	}
	commit := info.SHA
	fmt.Fprintf(out, "resolved %s@%s -> commit %s\n", opts.RepoID, opts.Revision, commit)

	var files []upstreamEntry
	next := up + "/api/models/" + opts.RepoID + "/tree/" + commit + "?recursive=true"
	for next != "" {
		var page []upstreamEntry
		var link string
		if err := getJSON(ctx, opts, next, &page, &link); err != nil {
			return nil, err
		}
		for _, e := range page {
			if e.Type != "file" {
				continue
			}
			if err := manifest.ValidateFilePath(e.Path); err != nil {
				return nil, fmt.Errorf("%w: upstream listed an unsafe path: %v", ErrUpstream, err)
			}
			files = append(files, e)
		}
		next = nextLink(link)
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	fmt.Fprintf(out, "mirroring %d files (%s) to %s\n", len(files), human(total), opts.Layout.RevisionPrefix(opts.RepoID, commit))

	m := &manifest.Manifest{
		Schema: 1, RepoID: opts.RepoID, Revision: commit, Requested: opts.Revision, Upstream: up,
		MirroredAt: time.Now().UTC().Format(time.RFC3339),
	}
	var done int64
	for i, f := range files {
		label := fmt.Sprintf("[%d/%d] %s", i+1, len(files), f.Path)
		mf, err := mirrorFile(ctx, opts, up, commit, f, label)
		if err != nil {
			return nil, err
		}
		done += f.Size
		pct := 100.0
		if total > 0 {
			pct = float64(done) * 100 / float64(total)
		}
		fmt.Fprintf(out, "%s %s sha256=%s  (overall %.0f%%)\n", label, human(f.Size), mf.SHA256[:12], pct)
		m.Files = append(m.Files, mf)
	}
	data, err := m.Encode()
	if err != nil {
		return nil, err
	}
	key := opts.Layout.ManifestKey(opts.RepoID, commit)
	if _, err := opts.Store.Put(ctx, key, strings.NewReader(string(data)), int64(len(data)), nil); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "wrote %s (%d files, %s); revision %s is now served\n", key, len(m.Files), human(total), commit)
	return m, nil
}

func mirrorFile(ctx context.Context, opts Options, up, commit string, f upstreamEntry, label string) (manifest.File, error) {
	key := opts.Layout.FileKey(opts.RepoID, commit, f.Path)
	resp, err := get(ctx, opts, up+"/"+opts.RepoID+"/resolve/"+commit+"/"+escapePath(f.Path))
	if err != nil {
		if ctx.Err() != nil {
			return manifest.File{}, fmt.Errorf("interrupted while mirroring %s: %w", f.Path, ctx.Err())
		}
		return manifest.File{}, err
	}
	defer resp.Body.Close()

	sum256 := sha256.New()
	git := sha1.New()
	fmt.Fprintf(git, "blob %d\x00", f.Size)
	var read, sent atomic.Int64
	body := io.TeeReader(io.LimitReader(resp.Body, f.Size+1), io.MultiWriter(sum256, git, counter{&read}))

	stop := ticker(opts.Out, func() string {
		return fmt.Sprintf("%s  downloaded %s, uploaded to B2 %s (%s)", label,
			percent(read.Load(), f.Size), percent(sent.Load(), f.Size), human(f.Size))
	})
	version, err := opts.Store.Put(ctx, key, body, f.Size, func(n int64) { sent.Store(n) })
	stop()
	if err != nil {
		if ctx.Err() != nil {
			// Put aborted the upload, so nothing was committed for this key.
			return manifest.File{}, fmt.Errorf("interrupted while mirroring %s: %w", f.Path, ctx.Err())
		}
		switch {
		case resp.Body.(*idleBody).stalled.Load():
			return manifest.File{}, fmt.Errorf("%w: GET %s stalled: no data from the Hub for %s", ErrUpstream, resp.Request.URL.Path, opts.IdleTimeout)
		case errors.Is(err, store.ErrSource):
			// Put committed nothing: earlier versions of this key stay untouched.
			return manifest.File{}, fmt.Errorf("%w: GET %s failed after %d of %d bytes: %s", ErrUpstream, resp.Request.URL.Path,
				read.Load(), f.Size, sourceClass(err))
		}
		// A store failure that still committed a version: remove only that version,
		// never versions an earlier mirror wrote.
		deleteVersion(ctx, opts.Store, key, version)
		return manifest.File{}, err
	}
	// GitOID keeps the oid the Hub lists, so tree listings match the Hub: the
	// content's blob id (checked below) or, for an LFS file, its pointer's blob id.
	mf := manifest.File{Path: f.Path, Size: f.Size, SHA256: hexOf(sum256), GitOID: f.OID, LFS: f.LFS != nil}
	var mismatch string
	switch {
	case !commitRE.MatchString(f.OID):
		mismatch = "the Hub listed no valid git oid"
	case read.Load() != f.Size:
		mismatch = fmt.Sprintf("read %d bytes, expected %d", read.Load(), f.Size)
	case f.LFS != nil && mf.SHA256 != f.LFS.OID:
		mismatch = "SHA-256 differs from the Hub's LFS oid"
	case f.LFS == nil && hexOf(git) != f.OID:
		mismatch = "git blob id differs from the Hub's oid"
	}
	if mismatch == "" {
		// Read the stored object's attributes back from B2 (Object.Attrs).
		size, err := opts.Store.Size(ctx, key)
		if err != nil {
			deleteVersion(ctx, opts.Store, key, version)
			return manifest.File{}, err
		}
		if size != f.Size {
			mismatch = fmt.Sprintf("B2 reports %d bytes, expected %d", size, f.Size)
		}
	}
	if mismatch != "" {
		deleteVersion(ctx, opts.Store, key, version)
		return manifest.File{}, fmt.Errorf("%w: %s: %s; the version this run wrote was deleted and no manifest was written", ErrIntegrity, f.Path, mismatch)
	}
	return mf, nil
}

// Cleanup deletes every version of the keys a mirrored revision owns: the
// files its manifest lists and the manifest itself. Without a manifest (an
// interrupted run) it deletes what was uploaded under the revision's files/
// prefix. Nothing outside <prefix>mirror/<repo-id>/<revision>/ is listed or deleted.
func Cleanup(ctx context.Context, st store.Store, layout manifest.Layout, repoID, revision string, out io.Writer) (int, error) {
	if err := manifest.ValidateRepoID(repoID); err != nil {
		return 0, err
	}
	if err := manifest.ValidateRevision(revision); err != nil {
		return 0, err
	}
	prefix := layout.RevisionPrefix(repoID, revision)
	mkey := layout.ManifestKey(repoID, revision)
	want := map[string]bool{}
	m, err := loadManifest(ctx, st, layout, repoID, revision)
	switch {
	case err == nil:
		want[mkey] = true
		for _, f := range m.Files {
			want[layout.FileKey(repoID, revision, f.Path)] = true
		}
	case errors.Is(err, store.ErrNotFound):
		fmt.Fprintf(out, "no manifest at %s; removing files left by an interrupted mirror run\n", mkey)
		want = nil
	default:
		return 0, err
	}
	return deleteKeys(ctx, st, prefix, want, out)
}

// deleteVersion best-effort deletes the one version id of key (the version
// this run created); other versions of the key are kept.
func deleteVersion(ctx context.Context, st store.Store, key, id string) {
	if id == "" {
		return
	}
	vs, err := st.Versions(ctx, key)
	if err != nil {
		return
	}
	for _, v := range vs {
		if v.Key == key && v.ID == id {
			_ = st.DeleteVersion(ctx, v)
		}
	}
}

func loadManifest(ctx context.Context, st store.Store, layout manifest.Layout, repoID, revision string) (*manifest.Manifest, error) {
	rc, err := st.Get(ctx, layout.ManifestKey(repoID, revision))
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 16<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("interrupted: read manifest: %w", ctx.Err())
		}
		return nil, fmt.Errorf("%w: read manifest: %v", store.ErrB2, err)
	}
	m, err := manifest.Decode(data, repoID, revision)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrB2, err)
	}
	return m, nil
}

// Verify reads every file of a mirrored revision back from B2 and checks its
// size and SHA-256 against the manifest, printing key, size and hash per object.
func Verify(ctx context.Context, st store.Store, layout manifest.Layout, repoID, revision string, out io.Writer) error {
	if err := manifest.ValidateRepoID(repoID); err != nil {
		return err
	}
	if err := manifest.ValidateRevision(revision); err != nil {
		return err
	}
	m, err := loadManifest(ctx, st, layout, repoID, revision)
	if err != nil {
		return fmt.Errorf("revision %s of %s: %w", revision, repoID, err)
	}
	var bad []string
	for i, f := range m.Files {
		key := layout.FileKey(repoID, revision, f.Path)
		rc, err := st.Get(ctx, key)
		if err != nil {
			return err
		}
		h := sha256.New()
		var readBack atomic.Int64
		label := fmt.Sprintf("[%d/%d] %s", i+1, len(m.Files), f.Path)
		stop := ticker(out, func() string {
			return fmt.Sprintf("%s  read back from B2 %s (%s)", label, percent(readBack.Load(), f.Size), human(f.Size))
		})
		n, err := io.Copy(io.MultiWriter(h, counter{&readBack}), rc)
		stop()
		rc.Close()
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("interrupted: read back %s: %w", key, ctx.Err())
			}
			return fmt.Errorf("%w: read back %s: %v", store.ErrB2, key, bounded(err))
		}
		got := hexOf(h)
		status := "ok"
		if n != f.Size || got != f.SHA256 {
			status = "MISMATCH"
			bad = append(bad, f.Path)
		}
		fmt.Fprintf(out, "%s  key=%s  size=%d  sha256=%s\n", status, key, n, got)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: %d of %d objects differ from the manifest: %s", ErrIntegrity, len(bad), len(m.Files), strings.Join(bad, ", "))
	}
	fmt.Fprintf(out, "%d of %d objects match the manifest (%s)\n", len(m.Files), len(m.Files), human(m.TotalSize()))
	return nil
}

// deleteKeys deletes all versions under prefix whose key is in want (or, when
// want is nil, every key under prefix+"files/").
func deleteKeys(ctx context.Context, st store.Store, prefix string, want map[string]bool, out io.Writer) (int, error) {
	versions, err := st.Versions(ctx, prefix)
	if err != nil {
		return 0, err
	}
	// The manifest goes first: an interrupted cleanup then leaves an unserved
	// revision, never a served one with missing files.
	sort.SliceStable(versions, func(i, j int) bool {
		return versions[i].Key == prefix+"manifest.json" && versions[j].Key != prefix+"manifest.json"
	})
	n, kept := 0, 0
	for _, v := range versions {
		ok := want[v.Key]
		if want == nil {
			ok = strings.HasPrefix(v.Key, prefix+"files/")
		}
		if !ok {
			kept++
			continue
		}
		if err := st.DeleteVersion(ctx, v); err != nil {
			return n, err
		}
		n++
		fmt.Fprintf(out, "deleted version of %s\n", v.Key)
	}
	if kept > 0 {
		fmt.Fprintf(out, "kept %d object versions under %s that this revision does not own\n", kept, prefix)
	}
	return n, nil
}

// get issues a GET with the sample's user agent. Response headers must arrive
// within opts.HeaderTimeout, and the body is aborted if a read waits longer
// than opts.IdleTimeout.
func get(parent context.Context, opts Options, u string) (*http.Response, error) {
	ctx, cancel := context.WithCancel(parent)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := opts.Client.Do(req)
	if err != nil {
		cancel()
		if parent.Err() != nil {
			return nil, fmt.Errorf("interrupted: GET %s: %w", req.URL.Path, parent.Err())
		}
		return nil, fmt.Errorf("%w: GET %s: %s", ErrUpstream, req.URL.Path, netClass(err))
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, fmt.Errorf("%w: GET %s: HTTP %d: repo not found, private or gated (the mirror sends no Hub token)",
				ErrUpstream, req.URL.Path, resp.StatusCode)
		}
		msg := resp.Header.Get("X-Error-Message")
		if msg == "" {
			msg = resp.Header.Get("X-Error-Code")
		}
		return nil, fmt.Errorf("%w: GET %s: HTTP %d %s", ErrUpstream, req.URL.Path, resp.StatusCode, truncate(msg, 160))
	}
	resp.Body = &idleBody{r: resp.Body, idle: opts.IdleTimeout, cancel: cancel}
	return resp, nil
}

var errStalled = errors.New("upstream stalled")

// idleBody cancels the request when a single Read blocks longer than idle.
// Time spent outside Read (for example while B2 uploads a buffered chunk)
// does not count.
type idleBody struct {
	r       io.ReadCloser
	idle    time.Duration
	cancel  context.CancelFunc
	stalled atomic.Bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	t := time.AfterFunc(b.idle, func() { b.stalled.Store(true); b.cancel() })
	n, err := b.r.Read(p)
	t.Stop()
	if err != nil && b.stalled.Load() {
		return n, errStalled
	}
	return n, err
}

func (b *idleBody) Close() error { b.cancel(); return b.r.Close() }

func getJSON(ctx context.Context, opts Options, u string, v any, link *string) error {
	resp, err := get(ctx, opts, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if link != nil {
		*link = resp.Header.Get("Link")
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(v); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("interrupted: GET %s: %w", resp.Request.URL.Path, ctx.Err())
		}
		if errors.Is(err, errStalled) {
			return fmt.Errorf("%w: GET %s stalled: no data from the Hub for %s", ErrUpstream, resp.Request.URL.Path, opts.IdleTimeout)
		}
		return fmt.Errorf("%w: GET %s: invalid JSON: %v", ErrUpstream, resp.Request.URL.Path, err)
	}
	return nil
}

// ticker prints line() every ProgressInterval until the returned stop is called.
func ticker(out io.Writer, line func() string) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(ProgressInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				fmt.Fprintln(out, line())
			}
		}
	}()
	return func() { close(done); <-finished }
}

var nextRE = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

func nextLink(h string) string {
	if m := nextRE.FindStringSubmatch(h); m != nil {
		return m[1]
	}
	return ""
}

func escapePath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) { c.n.Add(int64(len(p))); return len(p), nil }

func hexOf(h hash.Hash) string { return hex.EncodeToString(h.Sum(nil)) }

func bounded(err error) string { return truncate(err.Error(), 200) }

var netAddr = regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?|\[[0-9a-fA-F:]+\](?::\d+)?`)

// netClass names an upstream network failure without raw addresses: the
// kind of failure (timeout, DNS, refused, reset, closed early) plus the
// system error text with any address removed.
func netClass(err error) string {
	var dns *net.DNSError
	var op *net.OpError
	var ne net.Error
	switch {
	case errors.As(err, &dns):
		return "DNS lookup failed: " + dns.Err
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "connection closed before the response was complete"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout waiting for the Hub"
	case errors.As(err, &op):
		msg := "network error during " + op.Op
		if op.Err != nil {
			inner := op.Err.Error()
			if i := strings.LastIndex(inner, ": "); i >= 0 {
				inner = inner[i+2:]
			}
			msg += ": " + netAddr.ReplaceAllString(inner, "<addr>")
		}
		return msg
	}
	return truncate(netAddr.ReplaceAllString(err.Error(), "<addr>"), 200)
}

// sourceClass describes why the upstream body ended early.
func sourceClass(err error) string {
	if errors.Is(err, store.ErrShortSource) {
		return "the Hub sent a different number of bytes than the tree listing says"
	}
	return netClass(err)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func percent(n, total int64) string {
	if total <= 0 {
		return "100%"
	}
	return fmt.Sprintf("%.0f%%", float64(n)*100/float64(total))
}

func human(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
