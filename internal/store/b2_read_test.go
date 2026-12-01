package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Each B2 download request is one chunk. The first is small so the first byte
// arrives early; the rest of the range comes in as few requests as possible.
func TestPlanReadUsesASmallFirstChunkThenLargeOnes(t *testing.T) {
	cases := []struct {
		name     string
		length   int64
		first    int64
		requests int
	}{
		{"17 MiB weights file", 17756393, 256 << 10, 2},
		{"small file", 100 << 10, 100 << 10, 1},
		{"exactly the first chunk", 256 << 10, 256 << 10, 1},
		{"1 GiB file", 1 << 30, 256 << 10, 1 + 32},
	}
	for _, c := range cases {
		p := planRead(c.length)
		if p.first != c.first || p.requests != c.requests {
			t.Errorf("%s: plan %+v, want first %d and %d requests", c.name, p, c.first, c.requests)
		}
		if p.restChunk > maxRestChunk {
			t.Errorf("%s: rest chunk %d exceeds %d", c.name, p.restChunk, maxRestChunk)
		}
	}
	if p := planRead(-1); p.first != 256<<10 || p.restChunk != maxRestChunk {
		t.Errorf("unknown length: plan %+v, want a 256 KiB first chunk and %d-byte chunks after", p, maxRestChunk)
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
