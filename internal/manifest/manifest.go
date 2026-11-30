// Package manifest defines the B2 key layout of a mirrored revision and its
// manifest.json, and validates every repo id, revision and file path that
// reaches a B2 key, so a request can never address a key outside the mirror.
package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Layout builds B2 keys: <prefix>mirror/<repo-id>/<revision>/manifest.json and
// <prefix>mirror/<repo-id>/<revision>/files/<path>.
type Layout struct{ prefix string }

// NewLayout validates the optional key prefix. Empty is the default; a
// non-empty prefix is relative, ends with "/" and has no empty, "." or ".."
// segments.
func NewLayout(prefix string) (Layout, error) {
	if prefix == "" {
		return Layout{}, nil
	}
	if !strings.HasSuffix(prefix, "/") || strings.HasPrefix(prefix, "/") {
		return Layout{}, fmt.Errorf("prefix %q must be relative and end with \"/\"", prefix)
	}
	for _, seg := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\\x00") {
			return Layout{}, fmt.Errorf("prefix %q has an empty, \".\" or \"..\" segment", prefix)
		}
	}
	return Layout{prefix: prefix}, nil
}

// Prefix returns the configured key prefix.
func (l Layout) Prefix() string { return l.prefix }

// RevisionPrefix is the key prefix that holds one mirrored revision.
func (l Layout) RevisionPrefix(repoID, revision string) string {
	return l.prefix + "mirror/" + repoID + "/" + revision + "/"
}

// ManifestKey is the key of a revision's manifest.json.
func (l Layout) ManifestKey(repoID, revision string) string {
	return l.RevisionPrefix(repoID, revision) + "manifest.json"
}

// FileKey is the key of one mirrored file.
func (l Layout) FileKey(repoID, revision, path string) string {
	return l.RevisionPrefix(repoID, revision) + "files/" + path
}

var (
	repoPart  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ErrInvalid marks a malformed repo id, revision or path.
var ErrInvalid = errors.New("invalid")

// ValidateRepoID accepts namespaced model ids such as "org/name".
func ValidateRepoID(id string) error {
	parts := strings.Split(id, "/")
	if len(parts) != 2 {
		return fmt.Errorf("%w repo id %q: expected <namespace>/<name>", ErrInvalid, id)
	}
	for _, p := range parts {
		if !repoPart.MatchString(p) || strings.Contains(p, "..") {
			return fmt.Errorf("%w repo id %q", ErrInvalid, id)
		}
	}
	return nil
}

// ValidateRevision accepts only a full 40-character lowercase commit hash:
// the mirror serves pinned revisions, never branch or tag names.
func ValidateRevision(rev string) error {
	if !commitSHA.MatchString(rev) {
		return fmt.Errorf("%w revision %q: only full 40-character commit hashes are mirrored", ErrInvalid, rev)
	}
	return nil
}

// ValidateFilePath accepts a relative repo path with no empty, "." or ".."
// segments, backslashes or NUL bytes.
func ValidateFilePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return fmt.Errorf("%w file path %q", ErrInvalid, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w file path %q", ErrInvalid, p)
		}
	}
	return nil
}

// File is one mirrored file. GitOID is the oid the Hub lists (the content's
// git blob id, or for an LFS file its pointer's blob id); SHA256 is computed
// from the bytes stored in B2.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	GitOID string `json:"git_oid"`
	LFS    bool   `json:"lfs"`
}

// ETag follows the Hub: the SHA-256 for LFS files, the git blob id otherwise.
// Clients name cache blobs after it.
func (f File) ETag() string {
	if f.LFS {
		return f.SHA256
	}
	return f.GitOID
}

// Manifest describes one mirrored revision. It is written last, so a revision
// is served only once every file is in B2.
type Manifest struct {
	Schema     int    `json:"schema"`
	RepoID     string `json:"repo_id"`
	Revision   string `json:"revision"`
	Requested  string `json:"requested_revision,omitempty"`
	Upstream   string `json:"upstream,omitempty"`
	MirroredAt string `json:"mirrored_at,omitempty"`
	Files      []File `json:"files"`

	index map[string]int
}

// Encode returns indented JSON.
func (m *Manifest) Encode() ([]byte, error) {
	return json.MarshalIndent(m, "", "  ")
}

// Decode parses a manifest and checks it belongs to repoID@revision and that
// every entry is safe to turn into a key.
func Decode(data []byte, repoID, revision string) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if m.Schema != 1 || m.RepoID != repoID || m.Revision != revision {
		return nil, fmt.Errorf("manifest does not describe %s@%s (schema %d)", repoID, revision, m.Schema)
	}
	m.index = make(map[string]int, len(m.Files))
	for i, f := range m.Files {
		if err := ValidateFilePath(f.Path); err != nil {
			return nil, fmt.Errorf("manifest entry: %w", err)
		}
		if f.Size < 0 || !sha256Hex.MatchString(f.SHA256) || !commitSHA.MatchString(f.GitOID) {
			return nil, fmt.Errorf("manifest entry %q has an invalid size or hash", f.Path)
		}
		if _, dup := m.index[f.Path]; dup {
			return nil, fmt.Errorf("manifest lists %q twice", f.Path)
		}
		m.index[f.Path] = i
	}
	return &m, nil
}

// Lookup returns the entry for a path.
func (m *Manifest) Lookup(path string) (File, bool) {
	if m.index == nil {
		m.index = make(map[string]int, len(m.Files))
		for i, f := range m.Files {
			m.index[f.Path] = i
		}
	}
	i, ok := m.index[path]
	if !ok {
		return File{}, false
	}
	return m.Files[i], true
}

// TotalSize is the sum of all file sizes.
func (m *Manifest) TotalSize() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}
