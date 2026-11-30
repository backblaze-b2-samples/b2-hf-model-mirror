package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMemoryRoundTripRangeAndVersions(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	if _, err := m.Put(ctx, "p/a", strings.NewReader("hello world"), 11, nil); err != nil {
		t.Fatal(err)
	}
	rc, err := m.GetRange(ctx, "p/a", 6, 5)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "world" {
		t.Fatalf("GetRange = %q", b)
	}
	rc, _ = m.GetRange(ctx, "p/a", 6, -1)
	b, _ = io.ReadAll(rc)
	if string(b) != "world" {
		t.Fatalf("GetRange(rest) = %q", b)
	}
	if n, err := m.Size(ctx, "p/a"); err != nil || n != 11 {
		t.Fatalf("Size = %d, %v", n, err)
	}
	if _, err := m.Get(ctx, "p/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
	}
	_, _ = m.Put(ctx, "p/a", strings.NewReader("v2"), 2, nil)
	_, _ = m.Put(ctx, "q/other", strings.NewReader("x"), 1, nil)
	vs, err := m.Versions(ctx, "p/")
	if err != nil || len(vs) != 2 {
		t.Fatalf("Versions(p/) = %v, %v; want 2 versions of p/a", vs, err)
	}
	for _, v := range vs {
		if err := m.DeleteVersion(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Get(ctx, "p/a"); !errors.Is(err, ErrNotFound) {
		t.Fatal("p/a still readable after deleting every version")
	}
	if _, err := m.Get(ctx, "q/other"); err != nil {
		t.Fatal("deleting under p/ touched q/other")
	}
}

// The B2 client is built by Blazer, not an S3 SDK the standards checker can
// inspect, so this test fails whenever the custom user agent is missing.
func TestB2ClientSendsCustomUserAgent(t *testing.T) {
	var mu sync.Mutex
	var agents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		agents = append(agents, r.Header.Get("User-Agent"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":401,"code":"unauthorized","message":"test"}`))
	}))
	defer srv.Close()

	_, err := NewB2(context.Background(), "test-key-id", "test-application-key", "bucket", withAPIBase(srv.URL))
	if err == nil {
		t.Fatal("expected the fake authorize call to fail")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(agents) == 0 {
		t.Fatal("the B2 client made no request")
	}
	for _, ua := range agents {
		if !strings.Contains(ua, UserAgent) {
			t.Fatalf("User-Agent %q does not contain %q", ua, UserAgent)
		}
	}
	if UserAgent != "b2ai-hf-model-mirror" {
		t.Fatalf("UserAgent = %q, want b2ai-hf-model-mirror", UserAgent)
	}
}

func TestB2AuthFailureIsSecretSafe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"status":401,"code":"bad_auth_token","message":"echo test-application-key"}`))
	}))
	defer srv.Close()
	_, err := NewB2(context.Background(), "test-key-id", "test-application-key", "bucket", withAPIBase(srv.URL))
	if !errors.Is(err, ErrB2) {
		t.Fatalf("err = %v, want ErrB2", err)
	}
	if bytes.Contains([]byte(err.Error()), []byte("test-application-key")) || strings.Contains(err.Error(), "test-key-id") {
		t.Fatalf("error leaks a credential: %q", err)
	}
}

func TestB2CancelledContextIsInterrupted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	_, err := NewB2(ctx, "test-key-id", "test-application-key", "bucket", withAPIBase(srv.URL))
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want an interrupted error wrapping context.Canceled", err)
	}
}

func TestWrapKeepsContextCancellation(t *testing.T) {
	err := wrap("read x", fmt.Errorf("transport: %w", context.Canceled), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("wrap dropped context.Canceled: %v", err)
	}
}

func TestMemoryPutStoresNothingWhenTheSourceFails(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()
	_, err := m.Put(ctx, "k/err", io.MultiReader(strings.NewReader("half"), iotestErr{}), 8, nil)
	if !errors.Is(err, ErrSource) {
		t.Fatalf("source error: err = %v, want ErrSource", err)
	}
	_, err = m.Put(ctx, "k/short", strings.NewReader("half"), 8, nil)
	if !errors.Is(err, ErrSource) {
		t.Fatalf("short source: err = %v, want ErrSource", err)
	}
	if len(m.Keys()) != 0 {
		t.Fatalf("keys stored after failed puts: %v", m.Keys())
	}
}

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, errors.New("connection reset by peer") }
