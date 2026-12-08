# AGENTS.md

Canonical instructions for AI coding agents and people working on `b2-hf-model-mirror`.
`CLAUDE.md` only points here.

## What this is

A Go CLI and service that mirrors pinned Hugging Face model revisions into Backblaze B2 and
serves them read-only behind Hub-compatible endpoints, so `huggingface_hub`, Transformers or
vLLM download through `HF_ENDPOINT`.

- Entrypoints: `cmd/b2-hf-model-mirror/main.go` with the commands `mirror`, `serve`,
  `manifest`, `verify`, `cleanup` and `check-config`.
- Packages: `internal/manifest` (key layout, validation of repo ids, commits and paths, the
  manifest format), `internal/store` (the B2 boundary; `Memory` is the test double),
  `internal/mirror` (upstream copy, read-back verification, cleanup), `internal/hub` (HTTP
  handlers), `internal/config` (B2_* settings and `.env`).
- Extension points: a new Hub endpoint goes in `internal/hub/server.go` (`route`); new per-file
  metadata goes in `manifest.File` and is filled in `internal/mirror/mirror.go` (`mirrorFile`);
  another storage backend implements `store.Store`.

## Commands

| Purpose | Command | Needs B2 credentials |
|---|---|---|
| Setup | `cp .env.example .env` (fill in), then `make build` | No |
| Unit tests | `make unit` | No |
| Check the B2 settings (authorize, open the bucket) | `make check-config` | Yes |
| Tests (unit + real-B2 integration checks + end-to-end against real B2) | `make test` | Yes |
| Demo against real B2 (prints the manifest) | `make demo` | Yes |
| Cleanup of a kept run | `make cleanup NONCE=<nonce>` (plus the same `PREFIX=` if that run set one) | Yes |

`make test` and `make demo` run `check-config` first, then create `.local/venv` with the
pinned, hash-checked clients from `tests/integration/requirements.txt` (Python 3.11+) and write
logs and `results.json` to `.local/runs/<nonce>/`.

## B2 integration

- Blazer (`github.com/Backblaze/blazer/b2`) for every B2 operation, as the sample requires; there
  is no S3 client. The client sets the user agent `b2ai-hf-model-mirror` where it is
  constructed: `internal/store/b2.go` (`NewB2`, `b2.UserAgent(UserAgent)`).
  `TestB2ClientSendsCustomUserAgent` fails if it is missing.
- Blazer calls: `b2.NewClient`, `Client.Bucket`, `Object.NewWriter` (with `WithProgress` and
  `WithCancelOnError`), `Object.Attrs`, `Object.NewRangeReader`,
  `Bucket.List` with `ListPrefix` and `ListHidden`, `Object.Delete`. Do not use
  `ListUnfinished`: a failed upload is cancelled by `WithCancelOnError`, so none is left to list
  (before Blazer v0.11.0, `ListUnfinished` ignored `ListPrefix` and listed the whole bucket).
- Configuration comes only from the environment or `.env`, under `B2_APPLICATION_KEY_ID`,
  `B2_APPLICATION_KEY`, `B2_BUCKET_NAME` and `B2_REGION` (`B2_PUBLIC_URL_BASE` is unused), with
  no aliases.
- Key layout: `<prefix>mirror/<repo-id>/<commit>/files/<path>` and
  `<prefix>mirror/<repo-id>/<commit>/manifest.json`. `--prefix` is empty for normal use. The
  demo and tests write and list only under the make variable `PREFIX`, by default
  `b2-hf-model-mirror-tests/<nonce>/` with a new nonce per run, and clean up only the exact keys
  that run wrote. No bucket, lifecycle, CORS or key changes.
- `store.Put` stores nothing when its source fails or ends early (`ErrSource`): it cancels the
  writer's context before `Close`, because Blazer commits buffered bytes on a plain `Close`.
  `Put` returns the id of the version it created, and an empty id with any error. After an
  integrity mismatch `mirrorFile` deletes only that version (`deleteVersion`), never versions an
  earlier mirror wrote, and the error says whether the delete failed. A re-mirror of a served
  revision skips each file whose manifest entry matches the Hub listing and whose stored size
  matches (`keepServed`), so it never writes a new version of a served key. The real-B2
  checks are `internal/store/b2_integration_test.go` and `internal/mirror/mirror_integration_test.go`
  (build tag `integration`, run by `make test`).
- `cleanup` deletes every version of `manifest.json` (first, so an interrupted cleanup leaves an
  unserved revision) and of every key under the revision's `files/`, listed or not.
- Reads: `store.B2.GetRange` ramps the request size (`planRead`): 256 KiB (fast first byte), 1 MiB,
  then 4 MiB requests two at a time, so chunk size times concurrency stays at or below 8 MiB
  (`maxInFlight`, also the memory an open read holds). One Blazer reader per segment, chained by
  `seqReader`; callers pass the known length. A segment that ends before its planned size ends the
  read, never splices the next one. Only a bare `io.EOF` ends a read; Blazer's wrapped
  `io.ErrUnexpectedEOF` is a failure.

## Known technical debt

Open review findings live in `TECH-DEBT.md`; read it before changing reads, re-mirror or cleanup.

## Conventions

- Credentials, bucket names, account and bucket ids, tokens and signed URLs never reach output,
  logs or commits. `.env` and `.local/` stay gitignored.
- Only full 40-character commit hashes are served, and only once their manifest exists;
  `manifest.json` is written last. Branch and tag names get 404 `RevisionNotFound`.
- Every repo id, commit and file path is validated before it becomes a B2 key; traversal gets
  400 and never reaches storage.
- The mirror emits no Xet headers (`X-Xet-*`), so clients use plain HTTP downloads.
- Results go to stdout (the `verify` lines and summary, the manifest JSON, the mirror's final
  line, the cleanup count); progress and status lines go to stderr (`Options.Progress`, the
  `progress` writer of `Verify`). `mirror` prints download and upload percentages and `verify`
  prints read-back percentage every 2 seconds per file (`internal/mirror/mirror.go`, `ticker`).
  Upstream requests time out after 30 seconds without response headers or 60 seconds without
  data (`Options.HeaderTimeout`, `Options.IdleTimeout`).
- Errors are short and secret-safe, and callers tell them apart by exit code: 2 usage or
  configuration, 3 B2, 4 upstream Hub, 5 integrity, 130 interrupted, 1 other. An interrupted
  mirror leaves no manifest, so it is not served, and a rerun overwrites it.
- Tests come first (`go test ./...`); handlers are tested with `store.Memory`, and the real
  boundary with `make test`.
