package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/config"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/manifest"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/mirror"
	"github.com/backblaze-b2-samples/b2-hf-model-mirror/internal/store"
)

func TestExitCodesLetCallersTellFailuresApart(t *testing.T) {
	cases := []struct {
		err  error
		code int
		tag  string
	}{
		{fmt.Errorf("%w: missing B2_BUCKET_NAME", config.ErrConfig), 2, "config"},
		{fmt.Errorf("%w repo id", manifest.ErrInvalid), 2, "usage"},
		{fmt.Errorf("%w: unauthorized", store.ErrB2), 3, "b2"},
		{fmt.Errorf("%w: manifest", store.ErrNotFound), 3, "not-found"},
		{fmt.Errorf("%w: HTTP 404", mirror.ErrUpstream), 4, "upstream"},
		{fmt.Errorf("%w: sha mismatch", mirror.ErrIntegrity), 5, "integrity"},
		{fmt.Errorf("interrupted: %w", context.Canceled), 130, "interrupted"},
		{errors.New("other"), 1, "error"},
	}
	for _, c := range cases {
		code, tag := classify(c.err)
		if code != c.code || tag != c.tag {
			t.Errorf("classify(%v) = %d %q, want %d %q", c.err, code, tag, c.code, c.tag)
		}
	}
}

func TestMissingConfigFailsFastWithExitCode2(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"mirror", "--repo", "org/model", "--revision", "main"},
		func(string) string { return "" }, dir, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit %d, want 2; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "error (config)") || !strings.Contains(stderr.String(), "B2_APPLICATION_KEY_ID") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestDotEnvSecretsNeverPrintedOnConfigError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("B2_APPLICATION_KEY=very-secret-value-123\nB2_REGION=bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"serve"}, func(string) string { return "" }, dir, &stdout, &stderr)
	if code != 2 || strings.Contains(stderr.String()+stdout.String(), "very-secret-value-123") {
		t.Fatalf("exit %d, output leaked or wrong: %q", code, stderr.String())
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"bogus"}, {"mirror"}, {"cleanup", "--repo", "org/model"}, {"serve", "--prefix", "no-slash"}} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, func(string) string { return "" }, t.TempDir(), &stdout, &stderr)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2 (stderr %q)", args, code, stderr.String())
		}
	}
}

// check-config validates the B2 settings without a network call when they
// are missing or malformed, so make can run it before installing anything.
func TestCheckConfigReportsMissingSettingsAsConfigErrors(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"check-config"}, func(string) string { return "" }, t.TempDir(), &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "error (config)") || !strings.Contains(stderr.String(), "B2_BUCKET_NAME") {
		t.Fatalf("exit %d, stderr %q; want exit 2 with a config error naming the missing settings", code, stderr.String())
	}
}
