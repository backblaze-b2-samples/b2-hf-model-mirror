package manifest

import (
	"strings"
	"testing"
)

const sha = "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837"

func TestKeysFollowLayoutUnderPrefix(t *testing.T) {
	l, err := NewLayout("test-runs/b2-hf-model-mirror/run-1/")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := l.ManifestKey("prajjwal1/bert-tiny", sha), "test-runs/b2-hf-model-mirror/run-1/mirror/prajjwal1/bert-tiny/"+sha+"/manifest.json"; got != want {
		t.Fatalf("manifest key = %q, want %q", got, want)
	}
	if got, want := l.FileKey("prajjwal1/bert-tiny", sha, "sub/dir/vocab.txt"), "test-runs/b2-hf-model-mirror/run-1/mirror/prajjwal1/bert-tiny/"+sha+"/files/sub/dir/vocab.txt"; got != want {
		t.Fatalf("file key = %q, want %q", got, want)
	}
}

func TestEmptyPrefixIsTheDefaultForRealUsers(t *testing.T) {
	l, err := NewLayout("")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := l.ManifestKey("org/model", sha), "mirror/org/model/"+sha+"/manifest.json"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPrefixValidation(t *testing.T) {
	for _, p := range []string{"no-trailing-slash", "/abs/", "a/../b/", "a//b/", "./a/"} {
		if _, err := NewLayout(p); err == nil {
			t.Errorf("NewLayout(%q) accepted an invalid prefix", p)
		}
	}
}

func TestValidRepoIDs(t *testing.T) {
	for _, id := range []string{"prajjwal1/bert-tiny", "Org_1/model.v2", "a/b"} {
		if err := ValidateRepoID(id); err != nil {
			t.Errorf("ValidateRepoID(%q) = %v, want nil", id, err)
		}
	}
}

func TestRepoIDTraversalAndMalformedRejected(t *testing.T) {
	for _, id := range []string{
		"", "bert-tiny", "../etc/passwd", "org/..", "org/../x", "org/model/extra",
		"org/.hidden", "org\\model", "org/mo del", "org/model\x00", "/org/model", "org/",
		"org/" + strings.Repeat("a", 97),
	} {
		if err := ValidateRepoID(id); err == nil {
			t.Errorf("ValidateRepoID(%q) accepted a malformed repo id", id)
		}
	}
}

func TestRevisionMustBeFullCommitHash(t *testing.T) {
	if err := ValidateRevision(sha); err != nil {
		t.Fatalf("ValidateRevision(sha) = %v", err)
	}
	for _, r := range []string{"main", "v1.0", sha[:12], strings.ToUpper(sha), sha + "0", "../" + sha[3:]} {
		if err := ValidateRevision(r); err == nil {
			t.Errorf("ValidateRevision(%q) accepted a non-commit revision", r)
		}
	}
}

func TestFilePathTraversalRejected(t *testing.T) {
	for _, p := range []string{"config.json", "sub/dir/file.bin", ".gitattributes", "onnx/model.onnx"} {
		if err := ValidateFilePath(p); err != nil {
			t.Errorf("ValidateFilePath(%q) = %v, want nil", p, err)
		}
	}
	for _, p := range []string{"", "../manifest.json", "a/../../b", "/etc/passwd", "a//b", "a/./b", ".", "..", "a\\b", "a\x00b", "a/"} {
		if err := ValidateFilePath(p); err == nil {
			t.Errorf("ValidateFilePath(%q) accepted a traversal or malformed path", p)
		}
	}
}

func TestManifestRoundTripAndLookup(t *testing.T) {
	m := &Manifest{
		Schema: 1, RepoID: "org/model", Revision: sha, Upstream: "https://huggingface.co",
		Files: []File{
			{Path: "config.json", Size: 3, SHA256: strings.Repeat("a", 64), GitOID: strings.Repeat("b", 40)},
			{Path: "model.bin", Size: 10, SHA256: strings.Repeat("c", 64), GitOID: strings.Repeat("d", 40), LFS: true},
		},
	}
	data, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	back, err := Decode(data, "org/model", sha)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := back.Lookup("model.bin")
	if !ok || f.Size != 10 || !f.LFS {
		t.Fatalf("Lookup(model.bin) = %+v, %v", f, ok)
	}
	if _, ok := back.Lookup("missing"); ok {
		t.Fatal("Lookup found a file that is not in the manifest")
	}
	if back.TotalSize() != 13 {
		t.Fatalf("TotalSize = %d, want 13", back.TotalSize())
	}
	// The ETag follows the Hub convention: SHA-256 for LFS files, git blob id otherwise.
	if got := f.ETag(); got != strings.Repeat("c", 64) {
		t.Fatalf("LFS ETag = %q", got)
	}
	cfg, _ := back.Lookup("config.json")
	if got := cfg.ETag(); got != strings.Repeat("b", 40) {
		t.Fatalf("non-LFS ETag = %q", got)
	}
}

func TestDecodeRejectsMismatchedOrUnsafeManifest(t *testing.T) {
	good := &Manifest{Schema: 1, RepoID: "org/model", Revision: sha,
		Files: []File{{Path: "a.txt", Size: 1, SHA256: strings.Repeat("a", 64), GitOID: strings.Repeat("b", 40)}}}
	data, _ := good.Encode()
	if _, err := Decode(data, "org/other", sha); err == nil {
		t.Error("Decode accepted a manifest for a different repo")
	}
	bad := *good
	bad.Files = []File{{Path: "../escape", Size: 1, SHA256: strings.Repeat("a", 64), GitOID: strings.Repeat("b", 40)}}
	data, _ = bad.Encode()
	if _, err := Decode(data, "org/model", sha); err == nil {
		t.Error("Decode accepted a manifest with a traversal path")
	}
	if _, err := Decode([]byte("{not json"), "org/model", sha); err == nil {
		t.Error("Decode accepted invalid JSON")
	}
}
