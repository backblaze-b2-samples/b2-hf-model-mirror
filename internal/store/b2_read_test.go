package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Each B2 download request is one chunk, and Blazer returns no byte of a chunk
// until all of it has arrived. A read therefore ramps up: small requests first,
// so bytes keep flowing for clients with a short read timeout, then a bulk size
// capped so that chunk size times concurrency stays small (it is also the
// memory one open read holds).
func TestPlanReadRampsChunkSizesAndCapsMemory(t *testing.T) {
	const (
		first = 256 << 10
		mid   = 1 << 20
		bulk  = 4 << 20
	)
	cases := []struct {
		name     string
		length   int64
		sizes    []int64 // bytes per segment, -1 to the end of the object
		chunks   []int   // chunk size per segment
		requests int
	}{
		{"17 MiB weights file", 17756393, []int64{first, mid, 17756393 - first - mid}, []int{first, mid, bulk}, 1 + 1 + 4},
		{"small file", 100 << 10, []int64{100 << 10}, []int{100 << 10}, 1},
		{"exactly the first chunk", first, []int64{first}, []int{first}, 1},
		{"fits the ramp", first + 500<<10, []int64{first, 500 << 10}, []int{first, 500 << 10}, 2},
		{"just past the ramp", first + mid + 10, []int64{first, mid, 10}, []int{first, mid, 10}, 3},
		{"1 GiB file", 1 << 30, []int64{first, mid, 1<<30 - first - mid}, []int{first, mid, bulk}, 2 + 256},
	}
	for _, c := range cases {
		p := planRead(c.length)
		if len(p.segments) != len(c.sizes) || p.requests != c.requests {
			t.Errorf("%s: plan %+v, want %d segments and %d requests", c.name, p, len(c.sizes), c.requests)
			continue
		}
		var total int64
		for i, s := range p.segments {
			if s.size != c.sizes[i] || s.chunk != c.chunks[i] {
				t.Errorf("%s: segment %d is %+v, want size %d and chunk %d", c.name, i, s, c.sizes[i], c.chunks[i])
			}
			if i > 0 && s.chunk < p.segments[i-1].chunk && int64(s.chunk) != s.size { // a short tail is its own chunk
				t.Errorf("%s: chunk sizes must not shrink, segment %d has %d after %d", c.name, i, s.chunk, p.segments[i-1].chunk)
			}
			if s.chunk*s.concurrency > maxInFlight {
				t.Errorf("%s: segment %d holds up to %d bytes in flight, cap is %d", c.name, i, s.chunk*s.concurrency, maxInFlight)
			}
			total += s.size
		}
		if total != c.length {
			t.Errorf("%s: segments cover %d bytes, want %d", c.name, total, c.length)
		}
	}
	// Unknown length: the ramp, then a last segment that reads to the end.
	p := planRead(-1)
	if len(p.segments) != 3 || p.segments[0].size != first || p.segments[1].size != mid ||
		p.segments[2].size != -1 || p.segments[2].chunk != bulk {
		t.Errorf("unknown length: plan %+v, want the ramp then a bulk segment reading to the end", p)
	}
	for _, s := range p.segments {
		if s.chunk*s.concurrency > maxInFlight {
			t.Errorf("unknown length: %+v exceeds the %d-byte cap", s, maxInFlight)
		}
	}
}

type chunkyReader struct {
	data []byte
	step int
	end  error
}

func (c *chunkyReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, c.end
	}
	n := min(len(p), c.step, len(c.data))
	copy(p, c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func (c *chunkyReader) Close() error { return nil }

func TestReadHeadTreatsOnlyABareEOFAsTheEnd(t *testing.T) {
	short := bytes.Repeat([]byte("a"), 1000)
	got, err := readHead(&chunkyReader{data: short, step: 300, end: io.EOF}, 4096)
	if err != nil || !bytes.Equal(got, short) {
		t.Fatalf("bare io.EOF: %d bytes, err %v; want the 1000 bytes and no error", len(got), err)
	}
	// Blazer reports a download that kept ending early as a wrapped
	// io.ErrUnexpectedEOF: that is a failed read, not the end of the object.
	wrapped := fmt.Errorf("b2 reader 0: got 1000B of 4096B after 21 attempts: %w", io.ErrUnexpectedEOF)
	if _, err := readHead(&chunkyReader{data: short, step: 300, end: wrapped}, 4096); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("wrapped io.ErrUnexpectedEOF: err = %v, want it returned", err)
	}
	full := bytes.Repeat([]byte("b"), 4096)
	got, err = readHead(&chunkyReader{data: append(full, 'x'), step: 1000, end: io.EOF}, 4096)
	if err != nil || len(got) != 4096 {
		t.Fatalf("longer source: %d bytes, err %v; want exactly 4096", len(got), err)
	}
}

func TestSplitReaderIsByteExactAndKeepsRestErrors(t *testing.T) {
	data := make([]byte, 300_000)
	for i := range data {
		data[i] = byte(i * 7)
	}
	head := 70_000
	r := newSplitReader(data[:head], &chunkyReader{data: data[head:], step: 4093, end: io.EOF}, func() {})
	var out bytes.Buffer
	buf := make([]byte, 3001)
	for {
		n, err := r.Read(buf)
		out.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
	if !bytes.Equal(out.Bytes(), data) {
		t.Fatalf("split read returned %d bytes, not the %d source bytes", out.Len(), len(data))
	}

	wrapped := fmt.Errorf("b2 reader 1: %w", io.ErrUnexpectedEOF)
	r = newSplitReader([]byte("head"), &chunkyReader{data: []byte(strings.Repeat("r", 50_000)), step: 1000, end: wrapped}, func() {})
	if _, err := io.ReadAll(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want the rest reader's error", err)
	}
	_ = r.Close()
}

// closeCounter is a chunkyReader that counts Close calls.
type closeCounter struct {
	chunkyReader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

func seqSource(r *closeCounter, want int64, opened *int) segmentSource {
	return segmentSource{want: want, open: func() io.ReadCloser { *opened++; return r }}
}

func TestSeqReaderJoinsSegmentsByteExactly(t *testing.T) {
	data := make([]byte, 90_000)
	for i := range data {
		data[i] = byte(i * 13)
	}
	cuts := []int{0, 10_000, 40_000, 90_000}
	var rs []*closeCounter
	var opened int
	var srcs []segmentSource
	for i := 0; i < 3; i++ {
		seg := data[cuts[i]:cuts[i+1]]
		rs = append(rs, &closeCounter{chunkyReader: chunkyReader{data: seg, step: 997 + i, end: io.EOF}})
		srcs = append(srcs, seqSource(rs[i], int64(len(seg)), &opened))
	}
	q := newSeqReader(srcs)
	got, err := io.ReadAll(q)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read %d bytes, err %v; want the %d source bytes", len(got), err, len(data))
	}
	_ = q.Close()
	for i, r := range rs {
		if r.closed != 1 {
			t.Errorf("segment %d closed %d times, want once", i, r.closed)
		}
	}
	if opened != 3 {
		t.Errorf("opened %d segments, want 3", opened)
	}
}

// A segment that ends before its planned size means the object is shorter than
// planned: the read must end there, not continue with the next segment's bytes.
func TestSeqReaderStopsAtAShortSegment(t *testing.T) {
	a := &closeCounter{chunkyReader: chunkyReader{data: []byte(strings.Repeat("a", 1000)), step: 300, end: io.EOF}}
	b := &closeCounter{chunkyReader: chunkyReader{data: []byte(strings.Repeat("b", 400)), step: 300, end: io.EOF}} // planned 1000
	c := &closeCounter{chunkyReader: chunkyReader{data: []byte(strings.Repeat("c", 1000)), step: 300, end: io.EOF}}
	var opened int
	q := newSeqReader([]segmentSource{seqSource(a, 1000, &opened), seqSource(b, 1000, &opened), seqSource(c, 1000, &opened)})
	got, err := io.ReadAll(q)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("a", 1000) + strings.Repeat("b", 400); string(got) != want {
		t.Fatalf("got %d bytes, want the first segment and the short second one only (%d)", len(got), len(want))
	}
	_ = q.Close()
}

func TestSeqReaderKeepsSegmentErrors(t *testing.T) {
	wrapped := fmt.Errorf("b2 reader 1: %w", io.ErrUnexpectedEOF)
	a := &closeCounter{chunkyReader: chunkyReader{data: []byte("head"), step: 10, end: io.EOF}}
	b := &closeCounter{chunkyReader: chunkyReader{data: []byte(strings.Repeat("r", 5000)), step: 1000, end: wrapped}}
	var opened int
	q := newSeqReader([]segmentSource{seqSource(a, 4, &opened), seqSource(b, 10_000, &opened)})
	if _, err := io.ReadAll(q); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want the segment's error", err)
	}
	_ = q.Close()
}

// Close must not open segments that were never reached.
func TestSeqReaderCloseSkipsUnopenedSegments(t *testing.T) {
	a := &closeCounter{chunkyReader: chunkyReader{data: []byte(strings.Repeat("a", 5000)), step: 100, end: io.EOF}}
	b := &closeCounter{}
	var opened int
	q := newSeqReader([]segmentSource{seqSource(a, 5000, &opened), seqSource(b, 5000, &opened)})
	buf := make([]byte, 10)
	if _, err := q.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = q.Close()
	if a.closed != 1 {
		t.Errorf("first segment closed %d times, want once", a.closed)
	}
	if b.closed > 1 {
		t.Errorf("second segment closed %d times", b.closed)
	}
}
