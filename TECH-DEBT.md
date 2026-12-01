# Known technical debt

Open issues found in review that are not fixed yet. Each entry says where it is, what happens, and
the suggested fix. Remove an entry when its fix lands.

## Long gap with no bytes on slow links (affects users)

- Where: `internal/store/b2.go` (`planRead`, `splitReader`) and `internal/hub/server.go` (full reads).
- What happens: after the first 256 KiB, a read requests chunks of up to 32 MiB, two in parallel.
  Blazer returns no byte of a chunk until the whole chunk has arrived, so a client waits for about
  min(remaining, 64 MiB) divided by the B2 bandwidth before the next byte. `huggingface_hub` gives up
  after 10 seconds without data by default. A large file then needs more than about 6.4 MB/s from B2
  to the service, and the 17 MiB test file more than about 1.7 MB/s. Each client retry only gains
  256 KiB, so on a slow link a download can fail even with retries. The README Limits section
  currently only suggests raising `HF_HUB_DOWNLOAD_TIMEOUT`.
- Suggested fix: ramp the chunk size (256 KiB, 1 MiB, 4 MiB, 8 MiB, ...) or cap chunk size times
  concurrency at about 4 to 8 MiB on the serving path. That keeps the request count low without
  long silences.

## Memory per open read

- Where: same code as above.
- What happens: each open read can buffer about 64 MiB (two 32 MiB chunks). With the default eight
  parallel downloads of `snapshot_download`, the service can hold about 512 MiB.
- Suggested fix: the same chunk cap as above.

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

## Expected output not refreshed for the latest commit

- Where: `README.md`, the expected-output block and the line that records the last full test run.
- What happens: both still come from the run before the latest commit, which changed some output
  (a configuration check line before the client install, and an INFO or WARN line about client
  retries). No full `make test` or `make demo` finished on the latest commit because the network
  was slow at the time.
- Suggested fix: run `make test` and `make demo` on a healthy network and paste the new output.
