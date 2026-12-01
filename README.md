# Private Hugging Face model mirror on Backblaze B2 (HF_ENDPOINT, Go)

Host Hugging Face models on object storage: mirror a pinned model revision once, then point
`huggingface_hub`, Transformers or vLLM at a small Go service with `HF_ENDPOINT` and they
download from your own bucket. Only the commits you mirrored are served, so a deployment cannot
drift to a newer upstream revision. It stores its data in [Backblaze B2 Cloud Storage](https://www.backblaze.com/sign-up/ai-cloud-storage?utm_source=github&utm_medium=referral&utm_campaign=ai_artifacts&utm_content=b2ai-hf-model-mirror) through the [Blazer](https://github.com/Backblaze/blazer) Go SDK.

## Quick start

You need a Backblaze B2 bucket and an application key for it, Go 1.26.10 or later (the version in
`go.mod`; an older Go 1.21+ downloads that toolchain automatically), and Python 3.11 or later
(used only by the end-to-end check, inside `.local/venv`).

```bash
git clone https://github.com/backblaze-b2-samples/b2-hf-model-mirror.git
cd b2-hf-model-mirror
cp .env.example .env   # then fill in your B2 values
make demo
```

`make demo` builds the service, mirrors [`prajjwal1/bert-tiny`](https://huggingface.co/prajjwal1/bert-tiny)
at commit `6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837` (about 17 MiB) into your bucket, serves it,
downloads it through `HF_ENDPOINT` with the real `huggingface_hub` and Transformers clients,
compares every file with the hashes the Hub reports for that commit, prints the revision
manifest, and deletes what it wrote. The first run installs the pinned client libraries
(including a CPU build of PyTorch) into `.local/venv`.

## Expected output

Copied from a real run. Lines marked `[... N lines elided ...]` were left out and long lines end
in `[...]`; the run's key prefix is shown as the default `b2-hf-model-mirror-tests/<nonce>/`,
the local port as `<port>`, the B2 region as `<region>` and test durations as `(...)`. The first run also prints
`installing pinned clients ...` and the pip install of the pinned client libraries.

```text
B2 settings OK: the key authorized and opened the bucket (region <region>)
== real-B2 checks: a failing upload source leaves no object, and a failed re-mirror keeps the served revision
[... 2 lines elided ...]
    b2_integration_test.go:74: short-source: no object at b2-hf-model-mirror-tests/<nonce>/abort-check/short-source after the failed upload
    b2_integration_test.go:74: source-error: no object at b2-hf-model-mirror-tests/<nonce>/abort-check/source-error after the failed upload
    b2_integration_test.go:93: existing: the original version (65536 bytes) is the only version after a failed overwrite
--- PASS: TestIntegrationPutLeavesNothingWhenTheSourceFails (...)
[... 3 lines elided ...]
    mirror_integration_test.go:93: reset: re-mirror wrote no served file again; the served revision still verifies in B2
    mirror_integration_test.go:93: short: re-mirror wrote no served file again; the served revision still verifies in B2
    mirror_integration_test.go:93: corrupt: re-mirror wrote no served file again; the served revision still verifies in B2
    mirror_integration_test.go:103: corrupt first mirror failed as expected: integrity error: sub/model.bin: SHA-256 differs from the Hub's LFS oid; the version this run wrote was deleted and no manifest was written
    mirror_integration_test.go:108: no version of b2-hf-model-mirror-tests/<nonce>/corrupt-check/mirror/org/model/6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837/files/sub/model.bin remains in B2 after the integrity failure
    mirror_integration_test.go:57: cleanup of b2-hf-model-mirror-tests/<nonce>/remirror-check/ removed 7 object versions (err <nil>)
    mirror_integration_test.go:57: cleanup of b2-hf-model-mirror-tests/<nonce>/corrupt-check/ removed 1 object versions (err <nil>)
--- PASS: TestIntegrationFailedRemirrorKeepsTheServedRevision (...)
[... 4 lines elided ...]
== 1/6 mirror prajjwal1/bert-tiny@6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837 into B2 under b2-hf-model-mirror-tests/<nonce>/
  asking the Hub for prajjwal1/bert-tiny@6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837 ...
  resolved prajjwal1/bert-tiny@6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837 -> commit 6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837
  mirroring 5 files (17.2 MiB) to b2-hf-model-mirror-tests/<nonce>/mirror/prajjwal1/bert-tiny/6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837/
  [1/5] .gitattributes  downloaded 100%, uploaded to B2 100% (345 B)
  [1/5] .gitattributes 345 B sha256=9e5095cca6b0  (overall 0%)
  [2/5] README.md  downloaded 100%, uploaded to B2 100% (2.5 KiB)
  [2/5] README.md 2.5 KiB sha256=55ce99eb2a82  (overall 0%)
  [3/5] config.json 285 B sha256=cf3179684f7c  (overall 0%)
  [4/5] pytorch_model.bin  downloaded 90%, uploaded to B2 0% (16.9 MiB)
  [4/5] pytorch_model.bin  downloaded 100%, uploaded to B2 7% (16.9 MiB)
[... 14 lines elided ...]
  [4/5] pytorch_model.bin  downloaded 100%, uploaded to B2 100% (16.9 MiB)
  [4/5] pytorch_model.bin  downloaded 100%, uploaded to B2 100% (16.9 MiB)
  [4/5] pytorch_model.bin 16.9 MiB sha256=dab2c2bddcfb  (overall 99%)
  [5/5] vocab.txt 226.1 KiB sha256=07eced375cec  (overall 100%)
  wrote b2-hf-model-mirror-tests/<nonce>/mirror/prajjwal1/bert-tiny/6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837/manifest.json (5 files, 17.2 MiB); revision 6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837 is now served
PASS  mirror command exits 0  exit 0
== 2/6 read every object back from B2 and compare with the manifest
[... 3 lines elided ...]
  [4/5] pytorch_model.bin  read back from B2 1% (16.9 MiB)
  [4/5] pytorch_model.bin  read back from B2 1% (16.9 MiB)
[... 16 lines elided ...]
  5 of 5 objects match the manifest (17.2 MiB)
PASS  B2 read-back matches manifest SHA-256 for every object  exit 0
PASS  manifest command prints the revision manifest
== 3/6 serve and download through HF_ENDPOINT with the real clients
  client: model_info prajjwal1/bert-tiny@6f75de8b60a9 via http://127.0.0.1:<port>
  client: snapshot_download into an empty cache
  client: Transformers BertTokenizer + BertModel load into a second empty cache
  client: ranged second download of pytorch_model.bin with HfFileSystem
  client: requests the mirror must refuse
PASS  client_check.py exits 0  exit 0
  clients: huggingface_hub 2.4.0, transformers 5.23.0, torch 2.15.0
== 4/6 compare with the upstream Hub revision and check ranged reads
PASS  revision endpoint returns the pinned commit and every file  5 siblings
PASS  snapshot_download returns exactly the upstream file list  5 files
PASS  .gitattributes: downloaded bytes match the Hub revision and the manifest  345 bytes, git blob dc08351d4dc0732d... (Hub oid)
PASS  README.md: downloaded bytes match the Hub revision and the manifest  2560 bytes, git blob 488d07a361bd823c... (Hub oid)
PASS  config.json: downloaded bytes match the Hub revision and the manifest  285 bytes, git blob 234608c922aaf398... (Hub oid)
PASS  pytorch_model.bin: downloaded bytes match the Hub revision and the manifest  17756393 bytes, sha256 dab2c2bddcfb48ea... (Hub LFS oid)
PASS  vocab.txt: downloaded bytes match the Hub revision and the manifest  231508 bytes, git blob fb140275c155a9c7... (Hub oid)
PASS  Transformers loads the model and runs a forward pass  BertModel 4385920 params, hidden state [1, 11, 128]
PASS  ranged second download matches the Hub SHA-256  17756393 bytes
PASS  second download was served by ranged B2 reads (HTTP 206, NewRangeReader)  3 ranged reads of 6291456, 6291456, 5173481 bytes, 17756393 bytes in total
WARN  service log shows interrupted downloads that clients retried (on a slow link, raise HF_HUB_DOWNLOAD_TIMEOUT)  client_aborted=1, b2_read_error=0, b2_short_read=0
PASS  client gets the right error for branch name  raised RevisionNotFoundError
PASS  client gets the right error for missing file  raised RemoteEntryNotFoundError
PASS  client gets the right error for unmirrored revision  raised RevisionNotFoundError
PASS  tree endpoint lists the same paths, sizes, oids and LFS oids as the Hub  5 files
== 5/6 refusals
PASS  unmirrored revision: 404 RevisionNotFound with a clear message  {"error":"revision 0000000000000000000000000000000000000000 of prajjwal1/bert-tiny is not mirrored; mirror it first with
PASS  path traversal in the file path: 400  HTTP 400
PASS  path traversal in the repo id: 400  HTTP 400
PASS  writes are refused: 405  HTTP 405
PASS  HEAD sends ETag, X-Repo-Commit, X-Linked-Size and no Xet headers  ETag "dab2c2bddcfb48ea430ef63fd76d46d67d704487844d967256a50dd7d7fd0a66"
== revision manifest (from B2)
{
  "schema": 1,
  "repo_id": "prajjwal1/bert-tiny",
  "revision": "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837",
  "requested_revision": "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837",
  "upstream": "https://huggingface.co",
  "mirrored_at": "2026-12-01T18:22:29Z",
  "files": [
    [... 21 lines elided ...]
    {
      "path": "pytorch_model.bin",
      "size": 17756393,
      "sha256": "dab2c2bddcfb48ea430ef63fd76d46d67d704487844d967256a50dd7d7fd0a66",
      "git_oid": "27df7aef8d7989e557b54552c0690e7fa1b2bc8c",
      "lfs": true
    },
    [... 7 lines elided ...]
  ]
}

== 6/6 cleanup: delete exactly the keys this run wrote
  deleted version of b2-hf-model-mirror-tests/<nonce>/mirror/prajjwal1/bert-tiny/6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837/manifest.json
  [... 5 lines elided ...]
  cleanup removed 6 object versions
PASS  cleanup command exits 0  exit 0
PASS  revision is gone from B2 after cleanup (manifest: not-found, exit 3)  exit 3
PASS  a second cleanup finds nothing left under the revision prefix  cleanup removed 0 object versions

26 of 26 checks passed, 1 warning(s); details in .local/runs/<nonce>/
```

`make test` runs the Go unit tests, `check-config`, two real-B2 checks (a failing or short
upload source leaves no object, and a re-mirror against a broken upstream keeps an already
served revision intact:
`internal/store/b2_integration_test.go`, `internal/mirror/mirror_integration_test.go`), and then
the same end-to-end check without printing the manifest.

## Clean up

`make demo` and `make test` delete every version of the keys they wrote, under
`b2-hf-model-mirror-tests/<nonce>/` (a new nonce per run; override with `PREFIX=.../`), and
then confirm the revision is gone. To keep a run's mirror in B2, pass `E2E_FLAGS=--keep`; remove
it later with `make cleanup NONCE=<nonce>`, adding the same `PREFIX=<prefix>/` if that run set
one (the nonce alone only finds runs that used the default prefix).

For a revision you mirrored yourself:

```bash
./bin/b2-hf-model-mirror cleanup --repo prajjwal1/bert-tiny --revision 6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837
```

It deletes every version of the manifest and of every file under the revision's `files/`
prefix, including a file a failed re-mirror left that the manifest does not list, and nothing
outside `mirror/<repo-id>/<commit>/`.

## Mirror and serve your own model

```bash
make build
# 1. Copy a pinned revision into B2 (a branch or tag is resolved to its commit).
./bin/b2-hf-model-mirror mirror --repo prajjwal1/bert-tiny --revision 6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837
# 2. Serve every mirrored revision in the bucket.
./bin/b2-hf-model-mirror serve --addr 127.0.0.1:8080
```

Then, in another terminal, download through the mirror with the commit hash as the revision.
`make venv` installs the pinned `huggingface_hub` into `.local/venv` (or use any Python with
`pip install huggingface_hub`):

```bash
make venv
export HF_ENDPOINT=http://127.0.0.1:8080
.local/venv/bin/python -c "from huggingface_hub import snapshot_download; print(snapshot_download('prajjwal1/bert-tiny', revision='6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837'))"
```

Transformers (`from_pretrained(..., revision=<commit>)`) and vLLM download through
`huggingface_hub`, so the same `HF_ENDPOINT` applies to them. The tests exercise
`huggingface_hub` and Transformers; vLLM is not exercised here.

Other commands: `manifest` prints a revision's `manifest.json` from B2, `verify` reads
every object back from B2 and checks its size and SHA-256 against the manifest, and
`check-config` checks the B2 settings in a few seconds (it authorizes the key and opens the
bucket; `make test` and `make demo` run it before installing anything). All commands take
`--prefix` to place the mirror under a key prefix (empty by default).

Results go to stdout (the manifest, the `verify` lines and summary, the line naming the
written manifest, the cleanup count) and progress goes to stderr, so `> file` captures only
results. `mirror` and `verify` print progress for every file that takes more than 2 seconds
(download and upload percentages, or read-back percentage). Upstream requests give up when the Hub sends no
response headers for 30 seconds or no data for 60 seconds. A Hub answer of 401 or 403 is reported
as "repo not found, private or gated (the mirror sends no Hub token)".

Exit codes let scripts tell failures apart: 2 usage or configuration, 3 B2 (including
not found), 4 upstream Hub, 5 integrity, 130 interrupted, 1 anything else. Errors never print
credentials.

## How it works

1. **Mirror.** `mirror` asks the upstream Hub for the commit behind `--revision`
   (`/api/models/{repo}/revision/{rev}`) and its recursive file listing
   (`/api/models/{repo}/tree/{commit}`). Each file streams from the Hub straight into B2 with
   Blazer's `Object.NewWriter`, while the service computes its SHA-256 and git blob id and
   compares them with what the Hub lists (the LFS SHA-256 for large files, the git oid for the
   rest). `Object.Attrs` then confirms the stored size. Any mismatch deletes the version this run
   wrote (by its B2 file id; older versions of the key stay) and stops the run; if that delete
   fails, the error says so. If the Hub connection fails or ends early, the upload is aborted
   (the writer's context is cancelled before `Close`, so Blazer commits nothing) and the run
   stops with an upstream error (exit 4). Re-mirroring a revision that is already served
   keeps every file whose manifest entry matches the Hub listing and whose stored size matches,
   without downloading or uploading it again, so a re-mirror never writes a new version of a
   file clients are being served.
   `manifest.json` (paths, sizes, SHA-256, Hub oids) is written last, so an interrupted run is
   never served.
2. **Layout in B2.** `mirror/<repo-id>/<commit>/files/<path>` for the files and
   `mirror/<repo-id>/<commit>/manifest.json` beside them, under an optional `--prefix`.
3. **Serve.** `serve` answers the Hub endpoints a plain `snapshot_download` uses, from the
   manifest, and streams file bytes from B2 with `Object.NewRangeReader`. A `Range` request
   reads only that window, so resumed downloads and block readers such as `HfFileSystem` fetch
   only the bytes they ask for. Blazer returns no byte until its current chunk (one B2 download
   request) has arrived, so each read starts with one 256 KiB request, which keeps the first
   byte early for clients with a per-read timeout (`huggingface_hub` waits 10 seconds by
   default), and fetches the rest of the range in requests of up to 32 MiB, started while the
   first chunk is being sent.

| Endpoint | Answer |
|---|---|
| `GET /api/models/{repo_id}/revision/{commit}` | `id`, `sha` and `siblings` (with sizes and LFS info when `blobs=true`) |
| `GET /api/models/{repo_id}/tree/{commit}[/{path}]` | files and folders, `recursive=true` supported, same oids as the Hub |
| `HEAD`, `GET /{repo_id}/resolve/{commit}/{path}` | `ETag`, `X-Linked-Etag`, `X-Repo-Commit`, `X-Linked-Size`, `Accept-Ranges`; `Range` gives `206` with `Content-Range` |
| `GET /healthz` | `ok`: an operational liveness check, not part of the Hub API |

The `ETag` follows the Hub: the SHA-256 for LFS files and the git blob id for the rest, so
clients name their cache files exactly as they would for the Hub. Revisions that are not
mirrored, and branch or tag names, get `404` with `X-Error-Code: RevisionNotFound`, which
`huggingface_hub` raises as `RevisionNotFoundError`. A missing file gets `EntryNotFound`.
Malformed or traversal paths get `400`, and any method other than `GET` and `HEAD` gets `405`.

The mirror emits no Xet transfer headers (`X-Xet-*`), so clients that have `hf_xet` installed
still use plain HTTP downloads from the mirror.

Every B2 call goes through Blazer with the user agent `b2ai-hf-model-mirror` (see
`internal/store/b2.go`): `NewClient`, `Bucket`, `NewWriter`, `NewRangeReader`,
`Attrs`, and for cleanup `List` with `ListPrefix` and `ListHidden` plus `Delete`.

## Correctness evidence

`make test` checks the whole path against real B2 and the real clients
(`tests/integration/e2e.py` and `client_check.py`):

- every object read back from B2 matches the manifest's SHA-256;
- `snapshot_download` through `HF_ENDPOINT` returns exactly the Hub's file list for the commit,
  and each file matches the Hub's own hash for it (LFS SHA-256 or git blob id) and the manifest;
- the tree endpoint lists the same paths, sizes, oids and LFS oids as the Hub;
- Transformers loads the model from the mirror and runs a forward pass;
- a second download of the weights through `HfFileSystem`, which reads in blocks of its own
  choosing (in the recorded run, 6 MiB blocks with the last one holding the remainder; the check
  prints the sizes the service logged), arrives as HTTP `206` responses that
  the service log shows were served by ranged B2 reads, and matches the Hub's SHA-256;
- unmirrored revisions, branch names, missing files, path traversal and writes are refused with
  the errors above;
- cleanup removes the revision, the manifest lookup then returns not-found, and a second
  cleanup finds nothing left;
- the service log is scanned for downloads that clients gave up on and retried (`client_aborted`,
  `b2_read_error`, `b2_short_read`); they never fail a check, but a nonzero count prints a
  `WARN` line;
- before that, two Go checks against real B2: an upload whose source fails or ends early leaves
  no object (and keeps an existing version); a re-mirror of a served revision against a broken
  upstream (connection reset, short body, corrupt bytes) writes no new version of a served file
  and leaves the revision verifying; and a first mirror that gets corrupt bytes deletes the
  version it wrote.

Tested with `huggingface_hub` 2.4.0, Transformers 5.23.0 and PyTorch 2.15.0 (pinned with hashes
in `tests/integration/requirements.txt`), Blazer v0.10.1, on macOS arm64 CPU, on
2026-12-01: both Go integration checks and 26 of 26 end-to-end checks passed. The Go unit tests (`make unit`, also run in CI without
credentials) cover the handlers, range parsing, validation, the mirror's integrity checks and
cleanup with an in-memory store.

## Why not adapt an existing mirror

Before building, we reviewed the open-source Hub mirrors (olah, DingoSpeed, MatrixHub,
KohakuHub, and public mirror-site tooling). They are proxy caches that fill a local disk on first
request, or full registries with their own database, accounts and web UI. This sample needs
the opposite: no upstream access at serve time, only revisions mirrored on purpose, B2 as the only
storage, and a small read-only surface through the Blazer SDK. Adapting any of them would have
meant replacing most of its code, so the service implements the three endpoints a plain
`snapshot_download` uses. Those endpoints, their headers and error codes were checked against the
`huggingface_hub` 2.4.0 source (`snapshot_download`, `HfApi.model_info`, `list_repo_tree`,
`get_hf_file_metadata`, `hf_raise_for_status`, `HfFileSystem`).

## When to use it

- Inference or training jobs that download models with `huggingface_hub`, Transformers or vLLM
  and must get the same bytes every time: pin a commit once, serve it from B2.
- Private networks or clusters that should download models from your bucket rather than from
  the public Hub, without changing client code beyond one environment variable.
- Keeping an auditable record of what was deployed: the manifest lists every file's SHA-256.

## When not to use it

- **vLLM reading weights straight from B2.** If you control the vLLM launch, it can stream
  weights from a B2 prefix over the S3 API with no mirror service in between: see
  [vllm-object-storage-model-serving](https://github.com/backblaze-b2-samples/vllm-object-storage-model-serving).
  Use this mirror when clients expect the Hub API (`HF_ENDPOINT`) or several tools share one source.
- **Sharing a Hugging Face cache across machines.** To sync a local `HF_HOME` cache with B2
  instead of serving the Hub API, use [hf-cache-sync](https://github.com/backblaze-labs/hf-cache-sync).
- **Caching Hugging Face downloads in CI.** A CI cache step fits that job better than a mirror
  service.
- **Tracking the latest upstream revision.** The mirror only serves commits you mirrored, by
  design; it never follows `main`.

## Limits

- Model repositories only: no datasets or Spaces.
- Namespaced repo ids only (`<namespace>/<name>`, as the Hub uses today); a bare legacy name such
  as `bert-base-uncased` is rejected. Use its namespaced id, for example
  `google-bert/bert-base-uncased`.
- Read-only: no uploads, commits or other write endpoints.
- No authentication on the service and no gated or private upstream models. Run it on a
  private network or behind your own proxy.
- Clients must pass the full 40-character commit hash as the revision. Tags and branch names
  get `RevisionNotFound`.
- Only the endpoints a plain `snapshot_download` needs are implemented. Optional calls some
  clients make (Transformers asks `/api/models/{repo_id}` without a revision and probes files
  such as `model.safetensors`) get `404`, and those clients carry on. Full Hub API compatibility
  is out of scope.
- No Xet transfer headers; downloads use plain HTTP.
- No cache synchronization: the service reads B2 on every request for file bytes.
- `serve` caches each manifest in memory after its first request. After `cleanup` removes a
  revision, restart `serve`: until then it still lists that revision, and its file downloads
  fail with `404 EntryNotFound` ("missing from B2").
- `HEAD` on a resolve URL answers from the cached manifest and does not touch B2, so it does
  not notice an object deleted behind the service's back; the following `GET` does.
- `huggingface_hub` gives up on a read after 10 seconds without data and retries. After the
  first 256 KiB, the service sends nothing until the next whole chunk (up to 32 MiB) has
  arrived from B2, so on a slow link between the service and B2, or between the client and the
  service, raise `HF_HUB_DOWNLOAD_TIMEOUT` (seconds) in the client's environment.
- Each open read holds up to two 32 MiB chunks in memory while it streams.
- `serve` stops gracefully on Ctrl+C or SIGTERM and then exits 0. The other commands exit 130
  when interrupted.
- Unfinished large-file uploads: a failed upload is cancelled right away, but if the process is
  killed during a file larger than 100 MB, the unfinished upload stays in the bucket. Blazer's
  unfinished-upload listing is bucket-wide, so `cleanup` does not list it; cancel it with the
  `b2` CLI or let a lifecycle rule remove it.

## FAQ

**Why does Transformers need `BertModel` instead of `AutoModel` for the demo model?**
The demo model's `config.json` has no `model_type`, so Transformers 5 cannot pick the
architecture with the Auto classes. The test names the BERT classes directly. Models whose
config has `model_type` work with the Auto classes.

**Can I serve several models and revisions?**
Yes. Mirror each one; one `serve` process answers for every revision with a manifest under its
prefix.

**What happens if a mirror run is interrupted?**
The manifest is written last, so that revision is not served. Run `mirror` again to finish it,
or `cleanup` to remove the uploaded files.

**Does the service need write access to B2?**
`serve` only reads from B2. `mirror` writes and `cleanup` deletes, so those need a key that
can write and delete in the bucket.

## License

MIT, see [LICENSE](LICENSE).

The demo model is [`prajjwal1/bert-tiny`](https://huggingface.co/prajjwal1/bert-tiny) at commit
`6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837`, licensed MIT by its publisher (model card
`license: mit`). Its model card states it was converted from the compact BERT checkpoints in the
[official Google BERT repository](https://github.com/google-research/bert) (Apache-2.0),
introduced in Turc et al., "Well-Read Students Learn Better" (arXiv:1908.08962), and ported in
Bhargava et al., "Generalization in NLI" (arXiv:2110.01518). The mirror stores and serves the
files unmodified.

Dependencies: [Blazer](https://github.com/Backblaze/blazer) (Apache-2.0), and for the tests
[huggingface_hub](https://github.com/huggingface/huggingface_hub) and
[Transformers](https://github.com/huggingface/transformers) (Apache-2.0) and
[PyTorch](https://github.com/pytorch/pytorch) (BSD-3-Clause).
