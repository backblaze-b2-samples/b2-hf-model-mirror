//go:build integration

package mirror

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/config"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

// Run against real B2 (make test does this):
//
//	go test -tags integration ./internal/mirror -run Integration -args -prefix=<run prefix>/
var prefix = flag.String("prefix", "", "B2 key prefix for this run, ending in /")

// A re-mirror of an already served revision against a broken upstream
// (connection reset, short body, corrupt bytes) writes no new version of a
// served file and leaves the revision verifying in B2. A first mirror that
// gets corrupt bytes deletes the version it wrote.
func TestIntegrationFailedRemirrorKeepsTheServedRevision(t *testing.T) {
	if *prefix == "" || !strings.HasSuffix(*prefix, "/") {
		t.Fatal("pass -args -prefix=<run prefix>/")
	}
	vals, err := config.ReadDotEnv("../../.env")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Layered(os.Getenv, vals))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.NewB2(ctx, cfg.KeyID, cfg.Key, cfg.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := manifest.NewLayout(*prefix + "remirror-check/")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := manifest.NewLayout(*prefix + "corrupt-check/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, l := range []manifest.Layout{layout, fresh} {
			n, err := Cleanup(ctx, st, l, repo, commit, io.Discard)
			t.Logf("cleanup of %s removed %d object versions (err %v)", l.Prefix(), n, err)
			if vs, err := st.Versions(ctx, l.Prefix()); err != nil || len(vs) != 0 {
				t.Errorf("after cleanup %d versions remain under %s (err %v)", len(vs), l.Prefix(), err)
			}
		}
	}()

	good := httptest.NewServer((&fakeHub{files: sampleFiles()}).handler(t))
	_, err = Run(ctx, Options{Upstream: good.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st, Out: io.Discard})
	good.Close()
	if err != nil {
		t.Fatalf("first mirror: %v", err)
	}
	if err := Verify(ctx, st, layout, repo, commit, io.Discard, io.Discard); err != nil {
		t.Fatalf("first mirror does not verify: %v", err)
	}
	for _, mode := range []string{"reset", "short", "corrupt"} {
		var bad *httptest.Server
		if mode == "corrupt" {
			bad = httptest.NewServer((&fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}).handler(t))
		} else {
			bad = brokenUpstream(t, mode)
		}
		_, err := Run(ctx, Options{Upstream: bad.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st})
		bad.Close()
		if err != nil {
			t.Errorf("%s: re-mirror of the served revision failed: %v", mode, err)
		}
		for _, f := range sampleFiles() {
			if vs, err := st.Versions(ctx, layout.FileKey(repo, commit, f.path)); err != nil || len(vs) != 1 {
				t.Errorf("%s: %s has %d versions in B2 (err %v), want only the served one", mode, f.path, len(vs), err)
			}
		}
		if err := Verify(ctx, st, layout, repo, commit, io.Discard, io.Discard); err != nil {
			t.Errorf("%s: the served revision no longer verifies in B2: %v", mode, err)
		} else {
			t.Logf("%s: re-mirror wrote no served file again; the served revision still verifies in B2", mode)
		}
	}

	bad := httptest.NewServer((&fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}).handler(t))
	_, err = Run(ctx, Options{Upstream: bad.URL, RepoID: repo, Revision: commit, Layout: fresh, Store: st})
	bad.Close()
	if !errors.Is(err, ErrIntegrity) || !strings.Contains(err.Error(), "was deleted") {
		t.Fatalf("corrupt first mirror: err = %v, want an integrity error saying its version was deleted", err)
	}
	t.Logf("corrupt first mirror failed as expected: %v", err)
	key := fresh.FileKey(repo, commit, "sub/model.bin")
	if vs, err := st.Versions(ctx, key); err != nil || len(vs) != 0 {
		t.Errorf("%d versions of %s remain after the integrity failure (err %v)", len(vs), key, err)
	} else {
		t.Logf("no version of %s remains in B2 after the integrity failure", key)
	}
}
