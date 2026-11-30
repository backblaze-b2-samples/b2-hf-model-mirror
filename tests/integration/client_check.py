"""Download a mirrored revision through the real Hugging Face clients.

Run with HF_ENDPOINT pointing at the mirror service and HF_HOME at an empty
directory. Prints one JSON document on stdout with everything e2e.py checks:
client versions, the revision info, per-file hashes of a snapshot_download, a
Transformers load and forward pass, a ranged second download of the weights
through HfFileSystem, and the errors returned for requests the mirror refuses.
"""

import argparse
import hashlib
import json
import os
import sys
import tempfile


def file_hashes(path):
    sha = hashlib.sha256()
    size = os.path.getsize(path)
    git = hashlib.sha1(b"blob %d\x00" % size)
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            sha.update(block)
            git.update(block)
    return {"size": size, "sha256": sha.hexdigest(), "git_oid": git.hexdigest()}


def stage(msg):
    """Progress line on stderr; e2e.py echoes these while the client runs."""
    print(f"client: {msg}", file=sys.stderr, flush=True)


def expect_error(fn, *names):
    try:
        fn()
    except Exception as e:  # noqa: BLE001 - the class name is the result
        return {"raised": type(e).__name__, "ok": type(e).__name__ in names}
    return {"raised": None, "ok": False}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--repo", required=True)
    ap.add_argument("--revision", required=True)
    ap.add_argument("--weights", required=True, help="largest file, read again with ranged requests")
    args = ap.parse_args()

    # Imported after argument parsing: huggingface_hub reads HF_ENDPOINT at import time.
    import huggingface_hub
    import torch
    import transformers
    from huggingface_hub import HfApi, HfFileSystem, hf_hub_download, snapshot_download

    endpoint = os.environ["HF_ENDPOINT"]
    out = {
        "endpoint": endpoint,
        "versions": {
            "huggingface_hub": huggingface_hub.__version__,
            "transformers": transformers.__version__,
            "torch": torch.__version__,
            "python": sys.version.split()[0],
        },
    }

    stage(f"model_info {args.repo}@{args.revision[:12]} via {endpoint}")
    info = HfApi().model_info(args.repo, revision=args.revision, files_metadata=True)
    out["model_info"] = {
        "id": info.id,
        "sha": info.sha,
        "siblings": sorted(s.rfilename for s in info.siblings),
    }

    with tempfile.TemporaryDirectory() as cache:
        stage("snapshot_download into an empty cache")
        path = snapshot_download(args.repo, revision=args.revision, cache_dir=cache)
        files = {}
        for root, _, names in os.walk(path):
            for n in names:
                full = os.path.join(root, n)
                files[os.path.relpath(full, path).replace(os.sep, "/")] = file_hashes(full)
        out["snapshot_download"] = {"files": files}

    with tempfile.TemporaryDirectory() as cache:
        # The model's config.json has no model_type, so Transformers 5 cannot pick
        # the architecture with the Auto classes; name the BERT classes directly.
        stage("Transformers BertTokenizer + BertModel load into a second empty cache")
        tok = transformers.BertTokenizer.from_pretrained(args.repo, revision=args.revision, cache_dir=cache)
        model = transformers.BertModel.from_pretrained(args.repo, revision=args.revision, cache_dir=cache)
        model.eval()
        batch = tok(["Backblaze B2 stores this model."], return_tensors="pt")
        with torch.no_grad():
            hidden = model(**batch).last_hidden_state
        out["transformers"] = {
            "tokenizer": type(tok).__name__,
            "model": type(model).__name__,
            "parameters": sum(p.numel() for p in model.parameters()),
            "input_tokens": int(batch["input_ids"].shape[1]),
            "last_hidden_state_shape": list(hidden.shape),
            "finite": bool(torch.isfinite(hidden).all()),
        }

    # Second download of the weights: HfFileSystem fetches blocks of its own
    # choosing with HTTP Range requests, each served by a ranged B2 read.
    # e2e.py reports the block sizes the service logged.
    stage(f"ranged second download of {args.weights} with HfFileSystem")
    fs = HfFileSystem(endpoint=endpoint, skip_instance_cache=True)
    sha = hashlib.sha256()
    total = 0
    with fs.open(f"{args.repo}/{args.weights}", "rb", revision=args.revision) as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            sha.update(block)
            total += len(block)
    out["ranged_second_download"] = {"path": args.weights, "size": total, "sha256": sha.hexdigest()}

    stage("requests the mirror must refuse")
    unmirrored = "0" * 40
    with tempfile.TemporaryDirectory() as cache:
        out["negative"] = {
            "unmirrored_revision": expect_error(
                lambda: hf_hub_download(args.repo, "config.json", revision=unmirrored, cache_dir=cache),
                "RevisionNotFoundError"),
            "branch_name": expect_error(
                lambda: hf_hub_download(args.repo, "config.json", revision="main", cache_dir=cache),
                "RevisionNotFoundError"),
            "missing_file": expect_error(
                lambda: hf_hub_download(args.repo, "no-such-file.json", revision=args.revision, cache_dir=cache),
                "RemoteEntryNotFoundError", "EntryNotFoundError"),
        }
    json.dump(out, sys.stdout, indent=2, sort_keys=True)
    print()


if __name__ == "__main__":
    main()
