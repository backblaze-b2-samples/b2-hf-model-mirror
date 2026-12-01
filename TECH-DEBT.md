# Known technical debt

Open issues found in review that are not fixed yet. Each entry says where it is, what happens, and
the suggested fix. Remove an entry when its fix lands.

## Manifest read errors cause a full re-mirror

- Where: `internal/mirror/mirror.go`, where the existing manifest is read before a re-mirror.
- What happens: if reading an existing `manifest.json` fails with anything other than not-found or
  a cancelled run, the mirror writes every file again. That creates new versions of keys a served
  revision uses, which the re-mirror logic otherwise avoids.
- Suggested fix: fail with a B2 error (exit 3) instead of continuing.

## "Mirror again" does not always repair a failed delete

- Where: `internal/mirror/mirror.go`, the integrity error raised when deleting the version a run
  wrote fails.
- What happens: in a narrow chain of failures (manifest read error, then corrupt upstream bytes of
  the same size, then a failed delete), the corrupt version stays the latest one. The next mirror
  keeps it, because a served file is skipped when its stored size matches, without re-hashing it.
  `verify` still reports the mismatch.
- Suggested fix: make the message say "run cleanup", or re-hash before keeping a served file, or
  compare the latest version id with the one the manifest recorded.

## Re-mirror integration test no longer exercises aborted uploads

- Where: `internal/mirror/mirror_integration_test.go`.
- What happens: because a re-mirror now skips files that are already served, the reset, short and
  corrupt re-mirrors never download file bytes from the failing upstream. Aborted uploads are
  still covered at the store level by the store integration test.
- Suggested fix: add a case that re-mirrors a revision with a changed file, so the failing upstream
  is actually read.

## No request timeouts on B2 calls

- Where: `internal/store/b2.go` (Blazer client setup and calls).
- What happens: Blazer sets no request or read timeout. When connections to B2 are slow or fail,
  a call can block until the caller gives up. During testing on a slow network, the real-B2
  integration test blocked inside a metadata call until the Go test timeout.
- Suggested fix: a per-request context deadline (or HTTP transport timeouts) on every B2 call, so a
  stall becomes a bounded B2 error (exit 3).
