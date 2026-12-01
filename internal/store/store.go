// Package store is the object-storage boundary: the B2 implementation uses
// Blazer for every operation, and Memory is an in-process double for tests.
package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrNotFound means the key does not exist.
	ErrNotFound = errors.New("object not found")
	// ErrB2 wraps any other storage failure (auth, network, service).
	ErrB2 = errors.New("b2 error")
	// ErrSource means the reader given to Put failed or ended before size
	// bytes; nothing is stored.
	ErrSource = errors.New("source read error")
	// ErrShortSource is the ErrSource case where the reader ended without error
	// but yielded other than the expected size.
	ErrShortSource = fmt.Errorf("%w: wrong size", ErrSource)
)

// Version is one stored version of a key. ID identifies it (the B2 file id).
type Version struct {
	Key string
	ID  string
	ref any
}

// Store is what the mirror and the server need from object storage.
type Store interface {
	// Put stores size bytes from r at key and returns the id of the version it
	// created; progress (optional) receives bytes sent. If r fails or yields
	// other than size bytes it stores nothing and returns ErrSource. The id is
	// returned only on success: with any error it is empty, so a caller never
	// has a version of its own to remove after a failed Put.
	Put(ctx context.Context, key string, r io.Reader, size int64, progress func(done int64)) (string, error)
	// Get opens the whole object.
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	// GetRange opens length bytes from offset (length < 0 reads to the end).
	// A known length lets the B2 store plan fewer download requests.
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
	// Size returns the stored size from the object's attributes.
	Size(ctx context.Context, key string) (int64, error)
	// Versions lists every version of every key under prefix.
	Versions(ctx context.Context, prefix string) ([]Version, error)
	// DeleteVersion deletes one version.
	DeleteVersion(ctx context.Context, v Version) error
}

// Memory is a thread-safe in-memory Store that also records range reads.
type Memory struct {
	mu         sync.Mutex
	objs       map[string][]memVersion // versions, oldest first
	seq        int
	RangeReads []string // "key offset length" for every GetRange call
}

type memVersion struct {
	id   string
	data []byte
}

// NewMemory returns an empty Memory store.
func NewMemory() *Memory { return &Memory{objs: map[string][]memVersion{}} }

func (m *Memory) Put(_ context.Context, key string, r io.Reader, size int64, progress func(int64)) (string, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrSource, key, err)
	}
	if int64(len(b)) != size {
		return "", fmt.Errorf("%w: %s: got %d bytes, expected %d", ErrShortSource, key, len(b), size)
	}
	if progress != nil {
		progress(size)
	}
	return m.commit(key, b), nil
}

// commit stores b as a new version of key and returns its id.
func (m *Memory) commit(key string, b []byte) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	id := fmt.Sprintf("v%d", m.seq)
	m.objs[key] = append(m.objs[key], memVersion{id: id, data: b})
	return id
}

// Commit stores b as a new version of key without any checks (tests use it to
// seed versions, such as files an earlier or failed run left behind).
func (m *Memory) Commit(key string, b []byte) string { return m.commit(key, b) }

func (m *Memory) latest(key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.objs[key]
	if len(vs) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
	}
	return vs[len(vs)-1].data, nil
}

func (m *Memory) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b, err := m.latest(key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *Memory) GetRange(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	b, err := m.latest(key)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.RangeReads = append(m.RangeReads, fmt.Sprintf("%s %d %d", key, offset, length))
	m.mu.Unlock()
	if offset > int64(len(b)) {
		offset = int64(len(b))
	}
	end := int64(len(b))
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(b[offset:end])), nil
}

func (m *Memory) Size(_ context.Context, key string) (int64, error) {
	b, err := m.latest(key)
	if err != nil {
		return 0, err
	}
	return int64(len(b)), nil
}

func (m *Memory) Versions(_ context.Context, prefix string) ([]Version, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Version
	for k, vs := range m.objs {
		if strings.HasPrefix(k, prefix) {
			for _, v := range vs {
				out = append(out, Version{Key: k, ID: v.id})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (m *Memory) DeleteVersion(_ context.Context, v Version) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.objs[v.Key]
	for i, x := range vs {
		if x.id == v.ID {
			vs = append(vs[:i:i], vs[i+1:]...)
			if len(vs) == 0 {
				delete(m.objs, v.Key)
			} else {
				m.objs[v.Key] = vs
			}
			return nil
		}
	}
	return fmt.Errorf("%w: version %s of %s", ErrNotFound, v.ID, v.Key)
}

// Keys returns the keys that currently have at least one version.
func (m *Memory) Keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.objs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
