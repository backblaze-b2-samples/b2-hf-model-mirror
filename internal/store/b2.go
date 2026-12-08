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

// Reader tuning for GetRange. Blazer returns no byte of a chunk until the whole
// chunk has arrived, and each chunk is one B2 download request. A client with a
// short read timeout (huggingface_hub waits 10 seconds) therefore needs chunks
// that arrive quickly, so a read ramps up: small chunks first, then a bulk size
// capped so that chunk size times concurrency (also the memory one open read
// holds while it streams) stays at or below maxInFlight.
const (
	firstChunkSize  = 256 << 10 // first request: small, so the first byte arrives early
	midChunkSize    = 1 << 20   // second request
	bulkChunkSize   = 4 << 20   // every request after those
	bulkConcurrency = 2         // bulk chunks downloaded in parallel
	maxInFlight     = 8 << 20   // cap on chunk size times concurrency
)

// readSegment is a part of a read that one Blazer range reader fetches in
// chunks of the given size.
type readSegment struct {
	size        int64 // bytes in the segment (-1: to the end of the object)
	chunk       int   // bytes per download request
	concurrency int   // chunks downloaded in parallel
}

// readPlan splits one read into consecutive segments with growing chunks.
type readPlan struct {
	segments []readSegment
	requests int // download requests for a known length (0 when unknown)
}

// planRead plans a read of length bytes (length < 0 reads to the end of the
// object): a 256 KiB request, a 1 MiB request, then 4 MiB requests two at a
// time. A 17 MiB read takes 6 requests.
func planRead(length int64) readPlan {
	var p readPlan
	known := length >= 0
	remaining := length
	add := func(size int64, chunk int64, concurrency int) {
		if known {
			size = min(size, remaining)
			remaining -= size
			chunk = min(chunk, size)
			p.requests += int((size + chunk - 1) / chunk)
		}
		p.segments = append(p.segments, readSegment{size: size, chunk: int(chunk), concurrency: concurrency})
	}
	add(firstChunkSize, firstChunkSize, 1)
	if known && remaining <= 0 {
		return p
	}
	add(midChunkSize, midChunkSize, 1)
	if known && remaining <= 0 {
		return p
	}
	if known {
		add(remaining, bulkChunkSize, bulkConcurrency)
	} else {
		add(-1, bulkChunkSize, bulkConcurrency)
	}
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

// GetRange reads with Blazer's ranged reader (Object.NewRangeReader), one
// reader per segment of planRead. The first segment is read here, so a missing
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
	segs := planRead(length).segments
	first := segs[0]
	head := obj.NewRangeReader(ctx, offset, first.size)
	head.ChunkSize = first.chunk
	head.ConcurrentDownloads = first.concurrency
	buf, err := readHead(head, first.size)
	_ = head.Close()
	if err != nil {
		return nil, fail(ctx, "read "+key, err, s.secrets)
	}
	if int64(len(buf)) < first.size || len(segs) == 1 {
		// The object ended inside the first chunk, or the range fits in it.
		return newSplitReader(buf, nil, nil), nil
	}
	rctx, cancel := context.WithCancel(ctx)
	var rest []segmentSource
	off := offset + first.size
	for _, seg := range segs[1:] {
		start, seg := off, seg
		rest = append(rest, segmentSource{want: seg.size, open: func() io.ReadCloser {
			r := obj.NewRangeReader(rctx, start, seg.size)
			r.ChunkSize = seg.chunk
			r.ConcurrentDownloads = seg.concurrency
			return r
		}})
		off += seg.size
	}
	return newSplitReader(buf, newSeqReader(rest), cancel), nil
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
// Put cancels a failed large upload right away (WithCancelOnError), so there
// is nothing to list. (Blazer v0.11.0 and later honor ListPrefix in
// ListUnfinished; older versions list the whole bucket.)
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

// segmentSource opens one segment's reader when it is first needed.
type segmentSource struct {
	open func() io.ReadCloser
	want int64 // bytes the segment should deliver (-1: to the end of the object)
}

type seqSegment struct {
	src   segmentSource
	r     io.ReadCloser
	got   int64
	warm  bool          // the segment has returned its first Read
	ready chan struct{} // set when a background first Read was started; closed when it returned
	pbuf  []byte        // bytes from that Read not yet returned
	perr  error         // its error, returned after pbuf
}

func (s *seqSegment) ensureOpen() {
	if s.r == nil {
		s.r = s.src.open()
	}
}

// prefetch starts the segment's first Read in the background.
func (s *seqSegment) prefetch() {
	if s.ready != nil {
		return
	}
	s.ensureOpen()
	s.ready = make(chan struct{})
	go func() {
		defer close(s.ready)
		buf := make([]byte, 32<<10)
		n, err := s.r.Read(buf)
		s.pbuf, s.perr = buf[:n], err
	}()
}

func (s *seqSegment) read(p []byte) (int, error) {
	if s.ready != nil {
		<-s.ready
		if len(s.pbuf) > 0 {
			n := copy(p, s.pbuf)
			s.pbuf = s.pbuf[n:]
			return n, nil
		}
		if s.perr != nil {
			return 0, s.perr
		}
	}
	return s.r.Read(p)
}

// seqReader reads its segments one after another. Once a segment has returned
// its first bytes, the next segment's first Read starts in the background, so
// its first chunk is on its way while the current one is still being sent. A
// segment that ends before its planned size (the object is shorter than
// planned) ends the whole read instead of splicing in the next segment.
type seqReader struct {
	segs []*seqSegment
	i    int
}

func newSeqReader(srcs []segmentSource) *seqReader {
	q := &seqReader{}
	for _, src := range srcs {
		q.segs = append(q.segs, &seqSegment{src: src})
	}
	return q
}

func (q *seqReader) Read(p []byte) (int, error) {
	for q.i < len(q.segs) {
		s := q.segs[q.i]
		s.ensureOpen()
		n, err := s.read(p)
		s.got += int64(n)
		if !s.warm {
			s.warm = true
			if q.i+1 < len(q.segs) {
				q.segs[q.i+1].prefetch()
			}
		}
		if err != io.EOF {
			return n, err
		}
		if s.src.want >= 0 && s.got < s.src.want {
			q.i = len(q.segs)
		} else {
			q.i++
		}
		if n > 0 {
			return n, nil
		}
	}
	return 0, io.EOF
}

// Close closes every segment that was opened, after any background Read of it
// has returned. Callers cancel the segments' context first.
func (q *seqReader) Close() error {
	var first error
	for _, s := range q.segs {
		if s.ready != nil {
			<-s.ready
		}
		if s.r != nil {
			if err := s.r.Close(); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}
