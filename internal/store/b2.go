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

// Reader tuning for GetRange. Blazer returns no byte until the chunk it is
// reading has fully arrived, and each chunk is one B2 download request.
const (
	firstChunkSize  = 256 << 10 // the first request: small, so the first byte arrives early
	maxRestChunk    = 32 << 20  // the requests after it: as large as the range, up to 32 MiB
	restConcurrency = 2         // rest chunks downloaded in parallel
)

// readPlan splits one read into B2 download requests.
type readPlan struct {
	first     int64 // bytes in the first request
	restChunk int   // chunk size of the requests after the first (0: none)
	requests  int   // download requests for a known length (0 when unknown)
}

// planRead plans a read of length bytes (length < 0 reads to the end of the
// object): one small first request, then chunks sized by what remains, so a
// 17 MiB read takes 2 requests instead of one per small chunk.
func planRead(length int64) readPlan {
	if length >= 0 && length <= firstChunkSize {
		return readPlan{first: length, requests: 1}
	}
	p := readPlan{first: firstChunkSize, restChunk: maxRestChunk}
	if length < 0 {
		return p
	}
	rest := length - firstChunkSize
	if rest < maxRestChunk {
		p.restChunk = int(rest)
	}
	p.requests = 1 + int((rest+int64(p.restChunk)-1)/int64(p.restChunk))
	return p
}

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

// GetRange reads with Blazer's ranged reader (Object.NewRangeReader) in two
// parts, as planRead says: the small first chunk is read here, so a missing
// object surfaces as ErrNotFound before the caller writes response headers,
// and the download of the rest starts at once in the background.
func (s *B2) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if length == 0 {
		if _, err := s.Size(ctx, key); err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	obj := s.bucket.Object(key)
	p := planRead(length)
	head := obj.NewRangeReader(ctx, offset, p.first)
	head.ChunkSize = int(p.first)
	head.ConcurrentDownloads = 1
	buf, err := readHead(head, p.first)
	_ = head.Close()
	if err != nil {
		return nil, fail(ctx, "read "+key, err, s.secrets)
	}
	if int64(len(buf)) < p.first || p.restChunk == 0 {
		// The object ended inside the first chunk, or the range fits in it.
		return newSplitReader(buf, nil, nil), nil
	}
	restLen := int64(-1)
	if length > 0 {
		restLen = length - p.first
	}
	rctx, cancel := context.WithCancel(ctx)
	rest := obj.NewRangeReader(rctx, offset+p.first, restLen)
	rest.ChunkSize = p.restChunk
	rest.ConcurrentDownloads = restConcurrency
	return newSplitReader(buf, rest, cancel), nil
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

// readHead reads up to n bytes. Only a bare io.EOF ends the object early:
// Blazer reports a download that kept breaking off as a wrapped
// io.ErrUnexpectedEOF, which is returned as the failure it is.
func readHead(r io.Reader, n int64) ([]byte, error) {
	buf := make([]byte, n)
	got := 0
	for got < len(buf) {
		k, err := r.Read(buf[got:])
		got += k
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return buf[:got], nil
}

// splitReader returns head, then the bytes of rest. The first Read of rest
// starts in the background when the reader is created, so its download runs
// while head is being consumed.
type splitReader struct {
	head   []byte
	rest   io.ReadCloser
	cancel context.CancelFunc
	ready  chan struct{} // closed once the background first Read of rest returned
	pbuf   []byte        // bytes from that first Read not yet returned
	perr   error         // its error, returned after pbuf
}

func newSplitReader(head []byte, rest io.ReadCloser, cancel context.CancelFunc) *splitReader {
	r := &splitReader{head: head, rest: rest, cancel: cancel, ready: make(chan struct{})}
	if rest == nil {
		close(r.ready)
		return r
	}
	go func() {
		defer close(r.ready)
		buf := make([]byte, 32<<10)
		n, err := rest.Read(buf)
		r.pbuf, r.perr = buf[:n], err
	}()
	return r
}

func (r *splitReader) Read(p []byte) (int, error) {
	if len(r.head) > 0 {
		n := copy(p, r.head)
		r.head = r.head[n:]
		return n, nil
	}
	if r.rest == nil {
		return 0, io.EOF
	}
	<-r.ready
	if len(r.pbuf) > 0 {
		n := copy(p, r.pbuf)
		r.pbuf = r.pbuf[n:]
		return n, nil
	}
	if r.perr != nil {
		return 0, r.perr
	}
	return r.rest.Read(p)
}

func (r *splitReader) Close() error {
	if r.rest == nil {
		return nil
	}
	if r.cancel != nil {
		r.cancel()
	}
	<-r.ready
	return r.rest.Close()
}
