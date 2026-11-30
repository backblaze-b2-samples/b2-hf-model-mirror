package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Backblaze/blazer/b2"
)

// Reader tuning for GetRange (see the comment there).
const (
	readChunkSize   = 256 << 10
	readConcurrency = 8
)

// UserAgent is sent on every request the Blazer client makes.
const UserAgent = "b2ai-hf-model-mirror"

// B2 implements Store with the Blazer SDK.
type B2 struct {
	bucket  *b2.Bucket
	secrets []string
}

type option func(*[]b2.ClientOption)

// withAPIBase points the client at another API root (tests only).
func withAPIBase(url string) option {
	return func(o *[]b2.ClientOption) { *o = append(*o, b2.APIBase(url)) }
}

// NewB2 authorizes with B2 (b2.NewClient) and opens the bucket (Client.Bucket).
func NewB2(ctx context.Context, keyID, key, bucket string, opts ...option) (*B2, error) {
	secrets := []string{keyID, key}
	copts := []b2.ClientOption{b2.UserAgent(UserAgent)}
	for _, o := range opts {
		o(&copts)
	}
	client, err := b2.NewClient(ctx, keyID, key, copts...)
	if err != nil {
		return nil, fail(ctx, "authorize the application key (check B2_APPLICATION_KEY_ID and B2_APPLICATION_KEY)", err, secrets)
	}
	bkt, err := client.Bucket(ctx, bucket)
	if err != nil {
		return nil, fail(ctx, "open the bucket named in B2_BUCKET_NAME (check the name and that the key may access it)", err, secrets)
	}
	return &B2{bucket: bkt, secrets: secrets}, nil
}

// fail is wrap plus the caller's context: once ctx is cancelled the error is
// "interrupted" and wraps ctx.Err(), whatever Blazer returned.
func fail(ctx context.Context, action string, err error, secrets []string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("interrupted: %s: %w", action, ctx.Err())
	}
	return wrap(action, err, secrets)
}

// wrap returns a bounded, credential-free error that callers can match with
// errors.Is (ErrNotFound or ErrB2).
func wrap(action string, err error, secrets []string) error {
	if b2.IsNotExist(err) {
		return fmt.Errorf("%w: %s", ErrNotFound, action)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("interrupted: %s: %w", action, err)
	}
	msg := err.Error()
	for _, s := range secrets {
		if len(s) >= 4 {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	if len(msg) > 240 {
		msg = msg[:240] + "..."
	}
	return fmt.Errorf("%w: %s: %s", ErrB2, action, msg)
}

func (s *B2) Put(ctx context.Context, key string, r io.Reader, size int64, progress func(int64)) (string, error) {
	// A failed large-file upload is cancelled right away, so it leaves no
	// unfinished upload behind.
	var mu sync.Mutex
	var cancels []context.CancelFunc
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	wopts := []b2.WriterOption{b2.WithCancelOnError(func() context.Context {
		c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		mu.Lock()
		cancels = append(cancels, cancel)
		mu.Unlock()
		return c
	}, nil)}
	if progress != nil {
		wopts = append(wopts, b2.WithProgress(func(done, _ int64) { progress(done) }))
	}
	// The writer gets its own context: cancelling it before Close makes
	// Blazer abort instead of committing the bytes it has buffered.
	wctx, abort := context.WithCancel(ctx)
	defer abort()
	src := &sourceReader{r: r}
	obj := s.bucket.Object(key)
	w := obj.NewWriter(wctx, wopts...)
	n, err := io.Copy(w, src)
	if src.err != nil || (err == nil && n != size) {
		abort()
		_ = w.Close()
		if ctx.Err() != nil {
			return "", fmt.Errorf("interrupted: upload %s: %w", key, ctx.Err())
		}
		if src.err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrSource, key, src.err)
		}
		return "", fmt.Errorf("%w: %s: got %d bytes, expected %d", ErrShortSource, key, n, size)
	}
	if err != nil {
		abort()
		_ = w.Close()
		return "", fail(ctx, "upload "+key, err, s.secrets)
	}
	if err := w.Close(); err != nil {
		return "", fail(ctx, "finish upload of "+key, err, s.secrets)
	}
	// After a successful Close the Object carries the new file's id.
	return obj.ID(), nil
}

// sourceReader remembers a read error from the caller's reader, so Put can
// tell a failing source from a failing upload.
type sourceReader struct {
	r   io.Reader
	err error
}

func (s *sourceReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.err = err
	}
	return n, err
}

func (s *B2) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.GetRange(ctx, key, 0, -1)
}

// GetRange uses Blazer's ranged reader (Object.NewRangeReader; NewReader is the
// whole-object form). The first Read happens here so a missing object surfaces
// as ErrNotFound before the caller writes response headers.
func (s *B2) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	obj := s.bucket.Object(key)
	var r *b2.Reader
	if offset == 0 && length < 0 {
		r = obj.NewReader(ctx)
	} else {
		r = obj.NewRangeReader(ctx, offset, length)
	}
	// Blazer buffers a whole chunk before the first Read returns, and its
	// default chunk is 10 MB, so a client would see no byte until up to 10 MB
	// arrived. Small chunks fetched in parallel start the response quickly.
	r.ChunkSize = readChunkSize
	r.ConcurrentDownloads = readConcurrency
	pr := &peekReader{r: r}
	if err := pr.fill(); err != nil {
		_ = r.Close()
		return nil, fail(ctx, "read "+key, err, s.secrets)
	}
	return pr, nil
}

// Size reads the object's attributes (Object.Attrs).
func (s *B2) Size(ctx context.Context, key string) (int64, error) {
	a, err := s.bucket.Object(key).Attrs(ctx)
	if err != nil {
		return 0, fail(ctx, "read attributes of "+key, err, s.secrets)
	}
	return a.Size, nil
}

// Versions lists every file version under prefix (Bucket.List with
// ListPrefix and ListHidden). Unfinished large-file uploads are not listed:
// Blazer's ListUnfinished ignores ListPrefix and would list the whole bucket.
// Put cancels a failed large upload instead (WithCancelOnError).
func (s *B2) Versions(ctx context.Context, prefix string) ([]Version, error) {
	var out []Version
	it := s.bucket.List(ctx, b2.ListPrefix(prefix), b2.ListHidden())
	for it.Next() {
		o := it.Object()
		out = append(out, Version{Key: o.Name(), ID: o.ID(), ref: o})
	}
	if err := it.Err(); err != nil {
		return nil, fail(ctx, "list "+prefix, err, s.secrets)
	}
	return out, nil
}

func (s *B2) DeleteVersion(ctx context.Context, v Version) error {
	o, ok := v.ref.(*b2.Object)
	if !ok {
		return fmt.Errorf("%w: version of %s was not listed from B2", ErrB2, v.Key)
	}
	if err := o.Delete(ctx); err != nil {
		return fail(ctx, "delete "+v.Key, err, s.secrets)
	}
	return nil
}

// peekReader holds the first chunk read from B2 so errors are seen early.
type peekReader struct {
	r    *b2.Reader
	buf  []byte
	err  error
	done bool
}

func (p *peekReader) fill() error {
	buf := make([]byte, 32*1024)
	n, err := io.ReadFull(p.r, buf)
	p.buf = buf[:n]
	switch {
	case err == nil:
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		p.done = true
	default:
		return err
	}
	return nil
}

func (p *peekReader) Read(b []byte) (int, error) {
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	if p.done {
		return 0, io.EOF
	}
	return p.r.Read(b)
}

func (p *peekReader) Close() error { return p.r.Close() }
