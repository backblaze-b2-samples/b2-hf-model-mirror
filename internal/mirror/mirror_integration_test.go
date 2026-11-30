//go:build integration

package mirror

import (
	"context"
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

// A re-mirror of an already served revision that fails (connection reset,
// short body, corrupt bytes) must leave the served revision intact in B2.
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
	defer func() {
		n, err := Cleanup(ctx, st, layout, repo, commit, io.Discard)
		t.Logf("cleanup removed %d object versions (err %v)", n, err)
		if vs, err := st.Versions(ctx, layout.Prefix()); err != nil || len(vs) != 0 {
			t.Errorf("after cleanup %d versions remain under %s (err %v)", len(vs), layout.Prefix(), err)
		}
	}()

	good := httptest.NewServer((&fakeHub{files: sampleFiles()}).handler(t))
	_, err = Run(ctx, Options{Upstream: good.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st, Out: io.Discard})
	good.Close()
	if err != nil {
		t.Fatalf("first mirror: %v", err)
	}
	if err := Verify(ctx, st, layout, repo, commit, io.Discard); err != nil {
		t.Fatalf("first mirror does not verify: %v", err)
	}
	for _, mode := range []string{"reset", "short", "corrupt"} {
		var bad *httptest.Server
		if mode == "corrupt" {
			bad = httptest.NewServer((&fakeHub{files: sampleFiles(), corrupt: "sub/model.bin"}).handler(t))
		} else {
			bad = brokenUpstream(t, mode)
		}
		_, err := Run(ctx, Options{Upstream: bad.URL, RepoID: repo, Revision: commit, Layout: layout, Store: st, Out: io.Discard})
		bad.Close()
		if err == nil {
			t.Fatalf("%s: the failing re-mirror reported success", mode)
		}
		t.Logf("%s re-mirror failed as expected: %v", mode, err)
		if err := Verify(ctx, st, layout, repo, commit, io.Discard); err != nil {
			t.Errorf("%s: the served revision no longer verifies in B2: %v", mode, err)
		} else {
			t.Logf("%s: the served revision still verifies in B2", mode)
		}
	}
}
