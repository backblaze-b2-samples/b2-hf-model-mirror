// Command b2-hf-model-mirror mirrors pinned Hugging Face model revisions into
// Backblaze B2 and serves them behind a Hub-compatible, read-only endpoint.
//
//	b2-hf-model-mirror mirror   --repo ORG/NAME --revision REV [--prefix P] [--upstream URL]
//	b2-hf-model-mirror serve    [--addr HOST:PORT] [--prefix P]
//	b2-hf-model-mirror manifest --repo ORG/NAME --revision COMMIT [--prefix P]
//	b2-hf-model-mirror verify   --repo ORG/NAME --revision COMMIT [--prefix P]
//	b2-hf-model-mirror cleanup  --repo ORG/NAME --revision COMMIT [--prefix P]
//	b2-hf-model-mirror check-config
//
// Results go to stdout; progress and status lines go to stderr.
//
// Exit codes: 0 ok, 2 usage or configuration, 3 B2, 4 upstream Hub,
// 5 integrity, 130 interrupted, 1 anything else.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/config"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/hub"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/mirror"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

const usage = `usage:
  b2-hf-model-mirror mirror   --repo ORG/NAME --revision REV [--prefix P] [--upstream URL]
  b2-hf-model-mirror serve    [--addr HOST:PORT] [--prefix P]
  b2-hf-model-mirror manifest --repo ORG/NAME --revision COMMIT [--prefix P]
  b2-hf-model-mirror verify   --repo ORG/NAME --revision COMMIT [--prefix P]
  b2-hf-model-mirror cleanup  --repo ORG/NAME --revision COMMIT [--prefix P]
  b2-hf-model-mirror check-config   (validate the B2 settings, authorize and open the bucket)
B2 settings come from B2_APPLICATION_KEY_ID, B2_APPLICATION_KEY, B2_BUCKET_NAME
and B2_REGION in the environment or in ./.env.`

var errUsage = errors.New("usage error")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	wd, _ := os.Getwd()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, wd, os.Stdout, os.Stderr))
}

// classify maps an error to an exit code and a short tag for the message.
func classify(err error) (int, string) {
	switch {
	case errors.Is(err, context.Canceled):
		return 130, "interrupted"
	case errors.Is(err, config.ErrConfig):
		return 2, "config"
	case errors.Is(err, errUsage), errors.Is(err, manifest.ErrInvalid):
		return 2, "usage"
	case errors.Is(err, mirror.ErrIntegrity):
		return 5, "integrity"
	case errors.Is(err, mirror.ErrUpstream):
		return 4, "upstream"
	case errors.Is(err, store.ErrNotFound):
		return 3, "not-found"
	case errors.Is(err, store.ErrB2):
		return 3, "b2"
	}
	return 1, "error"
}

func run(ctx context.Context, args []string, getenv func(string) string, dir string, stdout, stderr io.Writer) int {
	err := dispatch(ctx, args, getenv, dir, stdout, stderr)
	if err == nil {
		return 0
	}
	code, tag := classify(err)
	fmt.Fprintf(stderr, "error (%s): %v\n", tag, err)
	if errors.Is(err, errUsage) {
		fmt.Fprintln(stderr, usage)
	}
	return code
}

type common struct {
	repo, revision, prefix, upstream, addr string
}

func dispatch(ctx context.Context, args []string, getenv func(string) string, dir string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: missing command", errUsage)
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var c common
	fs.StringVar(&c.prefix, "prefix", "", "optional B2 key prefix ending in /, placed before mirror/")
	switch cmd {
	case "mirror":
		fs.StringVar(&c.repo, "repo", "", "model repo id, e.g. prajjwal1/bert-tiny")
		fs.StringVar(&c.revision, "revision", "", "commit hash, branch or tag to pin")
		fs.StringVar(&c.upstream, "upstream", "https://huggingface.co", "upstream Hub to mirror from")
	case "manifest", "verify", "cleanup":
		fs.StringVar(&c.repo, "repo", "", "model repo id")
		fs.StringVar(&c.revision, "revision", "", "mirrored commit hash")
	case "serve":
		fs.StringVar(&c.addr, "addr", "127.0.0.1:8080", "listen address")
	case "check-config":
	default:
		return fmt.Errorf("%w: unknown command %q", errUsage, cmd)
	}
	if err := fs.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("%w: unexpected argument %q", errUsage, fs.Arg(0))
	}
	if cmd != "serve" && cmd != "check-config" && (c.repo == "" || c.revision == "") {
		return fmt.Errorf("%w: %s needs --repo and --revision", errUsage, cmd)
	}
	layout, err := manifest.NewLayout(c.prefix)
	if err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	fileVals, err := config.ReadDotEnv(filepath.Join(dir, ".env"))
	if err != nil {
		return err
	}
	cfg, err := config.Load(config.Layered(getenv, fileVals))
	if err != nil {
		return err
	}
	st, err := store.NewB2(ctx, cfg.KeyID, cfg.Key, cfg.Bucket)
	if err != nil {
		return err
	}
	if cmd == "check-config" {
		fmt.Fprintf(stdout, "B2 settings OK: the key authorized and opened the bucket (region %s)\n", cfg.Region)
		return nil
	}

	switch cmd {
	case "mirror":
		_, err := mirror.Run(ctx, mirror.Options{
			Upstream: c.upstream, RepoID: c.repo, Revision: c.revision, Layout: layout, Store: st, Out: stdout, Progress: stderr,
		})
		return err
	case "manifest":
		if err := manifest.ValidateRepoID(c.repo); err != nil {
			return err
		}
		if err := manifest.ValidateRevision(c.revision); err != nil {
			return err
		}
		rc, err := st.Get(ctx, layout.ManifestKey(c.repo, c.revision))
		if err != nil {
			return fmt.Errorf("revision %s of %s: %w", c.revision, c.repo, err)
		}
		defer rc.Close()
		if _, err := io.Copy(stdout, rc); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("interrupted: %w", ctx.Err())
			}
			return fmt.Errorf("%w: read manifest: %v", store.ErrB2, err)
		}
		fmt.Fprintln(stdout)
		return nil
	case "verify":
		return mirror.Verify(ctx, st, layout, c.repo, c.revision, stdout, stderr)
	case "cleanup":
		n, err := mirror.Cleanup(ctx, st, layout, c.repo, c.revision, stderr)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "cleanup removed %d object versions\n", n)
		return nil
	default:
		return serve(ctx, c.addr, cfg.Region, layout, st, stdout)
	}
}

func serve(ctx context.Context, addr, region string, layout manifest.Layout, st store.Store, out io.Writer) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("%w: cannot listen on %s: %v", config.ErrConfig, addr, err)
	}
	srv := &http.Server{Handler: hub.New(st, layout, out), ReadHeaderTimeout: 10 * time.Second}
	fmt.Fprintf(out, "serving pinned model revisions from B2 (region %s, prefix %q) on http://%s\n", region, layout.Prefix(), ln.Addr())
	fmt.Fprintf(out, "point clients at it with: HF_ENDPOINT=http://%s\n", ln.Addr())
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
		fmt.Fprintln(out, "server stopped")
		return nil
	}
}
