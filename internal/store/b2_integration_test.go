//go:build integration

package store

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/config"
)

// Run against real B2 (make test does this):
//
//	go test -tags integration ./internal/store -run Integration -args -prefix=<run prefix>/
var prefix = flag.String("prefix", "", "B2 key prefix for this run, ending in /")

type failingSource struct {
	data []byte
	err  error
}

func (f *failingSource) Read(p []byte) (int, error) {
	if len(f.data) == 0 {
		return 0, f.err
	}
	n := copy(p, f.data)
	f.data = f.data[n:]
	return n, nil
}

func realB2(t *testing.T) *B2 {
	t.Helper()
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
	st, err := NewB2(context.Background(), cfg.KeyID, cfg.Key, cfg.Bucket)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// A source that fails or ends early must leave no object in B2.
func TestIntegrationPutLeavesNothingWhenTheSourceFails(t *testing.T) {
	st := realB2(t)
	ctx := context.Background()
	half := []byte(strings.Repeat("0123456789abcdef", 4096)) // 64 KiB of a declared 128 KiB
	cases := map[string]io.Reader{
		"source-error": &failingSource{data: half, err: errors.New("connection reset by peer")},
		"short-source": strings.NewReader(string(half)),
	}
	for _, name := range []string{"short-source", "source-error"} { // fixed order
		key := *prefix + "abort-check/" + name
		_, err := st.Put(ctx, key, cases[name], int64(2*len(half)), nil)
		if !errors.Is(err, ErrSource) {
			t.Errorf("%s: Put err = %v, want ErrSource", name, err)
		}
		if _, err := st.Size(ctx, key); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: an object was committed after the source failed (Size err = %v)", name, err)
		} else {
			t.Logf("%s: no object at %s after the failed upload", name, key)
		}
		deleteAll(ctx, t, st, key)
	}

	// An existing version survives a failed overwrite.
	key := *prefix + "abort-check/existing"
	id, err := st.Put(ctx, key, strings.NewReader(string(half)), int64(len(half)), nil)
	if err != nil || id == "" {
		t.Fatalf("good Put: id %q, err %v", id, err)
	}
	_, err = st.Put(ctx, key, &failingSource{data: half[:1000], err: errors.New("connection reset by peer")}, int64(len(half)), nil)
	if !errors.Is(err, ErrSource) {
		t.Errorf("overwrite: Put err = %v, want ErrSource", err)
	}
	vs, _ := st.Versions(ctx, key)
	if n, err := st.Size(ctx, key); err != nil || n != int64(len(half)) || len(vs) != 1 || vs[0].ID != id {
		t.Errorf("overwrite: size %d err %v, %d versions; want the original version only", n, err, len(vs))
	} else {
		t.Logf("existing: the original version (%d bytes) is the only version after a failed overwrite", n)
	}
	deleteAll(ctx, t, st, key)
}

func deleteAll(ctx context.Context, t *testing.T, st *B2, key string) {
	vs, err := st.Versions(ctx, key)
	if err != nil {
		t.Errorf("list %s: %v", key, err)
		return
	}
	for _, v := range vs {
		if v.Key == key {
			if err := st.DeleteVersion(ctx, v); err != nil {
				t.Errorf("delete %s: %v", key, err)
			}
		}
	}
}
