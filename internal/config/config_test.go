package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadReadsStandardNames(t *testing.T) {
	c, err := Load(env(map[string]string{
		"B2_APPLICATION_KEY_ID": "id-value-123", "B2_APPLICATION_KEY": "key-value-456",
		"B2_BUCKET_NAME": "bucket-a", "B2_REGION": "ca-east-006",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.KeyID != "id-value-123" || c.Key != "key-value-456" || c.Bucket != "bucket-a" || c.Region != "ca-east-006" {
		t.Fatalf("unexpected config: bucket=%q region=%q", c.Bucket, c.Region)
	}
}

func TestMissingEnvConfigIsAConfigErrorNamingEveryKey(t *testing.T) {
	_, err := Load(env(map[string]string{"B2_APPLICATION_KEY": "super-secret-value"}))
	if err == nil {
		t.Fatal("Load accepted missing configuration")
	}
	if !errors.Is(err, ErrConfig) {
		t.Fatalf("error %v is not ErrConfig", err)
	}
	for _, k := range []string{"B2_APPLICATION_KEY_ID", "B2_BUCKET_NAME", "B2_REGION"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error %q does not name %s", err, k)
		}
	}
	if strings.Contains(err.Error(), "super-secret-value") {
		t.Fatal("error message leaks a credential value")
	}
}

func TestInvalidRegionRejectedWithoutEchoingSecrets(t *testing.T) {
	_, err := Load(env(map[string]string{
		"B2_APPLICATION_KEY_ID": "id", "B2_APPLICATION_KEY": "secret-xyz",
		"B2_BUCKET_NAME": "b", "B2_REGION": "your-region",
	}))
	if err == nil || !errors.Is(err, ErrConfig) || !strings.Contains(err.Error(), "B2_REGION") {
		t.Fatalf("want a B2_REGION config error, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-xyz") {
		t.Fatal("error message leaks a credential value")
	}
}

func TestDotEnvFillsOnlyUnsetVariables(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".env")
	content := "# comment\nB2_BUCKET_NAME=from-file\nB2_REGION=\"ca-west-007\"\nexport B2_APPLICATION_KEY_ID=file-id\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	vals, err := ReadDotEnv(p)
	if err != nil {
		t.Fatal(err)
	}
	get := Layered(env(map[string]string{"B2_BUCKET_NAME": "from-env"}), vals)
	if get("B2_BUCKET_NAME") != "from-env" {
		t.Error("the environment must win over .env")
	}
	if get("B2_REGION") != "ca-west-007" || get("B2_APPLICATION_KEY_ID") != "file-id" {
		t.Errorf("unexpected .env values: region=%q", get("B2_REGION"))
	}
	if _, err := ReadDotEnv(filepath.Join(dir, "missing.env")); err != nil {
		t.Errorf("a missing .env must not be an error, got %v", err)
	}
}
