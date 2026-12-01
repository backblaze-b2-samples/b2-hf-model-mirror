"""End-to-end check against real B2 (driven by `make test` and `make demo`).

1. Mirror the pinned model revision into B2 under a per-run prefix.
2. Read every object back from B2 and compare SHA-256 with the manifest.
3. Start the service and download through HF_ENDPOINT with the real clients
   (tests/integration/client_check.py): snapshot_download, a Transformers
   load, and a ranged second download of the weights.
4. Compare every downloaded file with the hashes the upstream Hub reports for
   that revision, and confirm from the service log that the second download
   was served by ranged B2 reads.
5. Check the refusals: unmirrored revision, branch name, path traversal, writes.
6. Delete exactly the keys this run wrote and confirm the revision is gone.

Uses only the standard library; the clients run in the sample's virtualenv.
Writes logs and results.json to .local/runs/<nonce>/ (gitignored).
"""

import argparse
import json
import os
import re
import signal
import socket
import subprocess
import sys
import time
import urllib.error
import urllib.request

REPO = "prajjwal1/bert-tiny"
REVISION = "6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837"
WEIGHTS = "pytorch_model.bin"
UPSTREAM = "https://huggingface.co"
USER_AGENT = "b2ai-hf-model-mirror"
HERE = os.path.dirname(os.path.abspath(__file__))


class Checks:
    def __init__(self):
        self.items = []
        self.warnings = []

    def check(self, name, ok, detail=""):
        self.items.append({"check": name, "ok": bool(ok), "detail": detail})
        print(f"{'PASS' if ok else 'FAIL'}  {name}{('  ' + detail) if detail else ''}", flush=True)

    def warn(self, name, detail=""):
        """A finding that does not fail the run but should not pass silently."""
        self.warnings.append({"warning": name, "detail": detail})
        print(f"WARN  {name}{('  ' + detail) if detail else ''}", flush=True)

    @property
    def failed(self):
        return [c for c in self.items if not c["ok"]]


def run_tool(binary, args, log_path, echo=True):
    """Run the Go binary, streaming its output to the console and a log file."""
    with open(log_path, "w") as log:
        proc = subprocess.Popen([binary] + args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        try:
            for line in proc.stdout:
                log.write(line)
                if echo:
                    print("  " + line, end="", flush=True)
            return proc.wait()
        except KeyboardInterrupt:
            # Let the Go command stop cleanly (it aborts uploads), then pass the interrupt on.
            proc.send_signal(signal.SIGINT)
            proc.wait()
            raise


def http(method, url, headers=None):
    req = urllib.request.Request(url, method=method, headers={"User-Agent": USER_AGENT, **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=60) as r:
            return r.status, r.headers, r.read()
    except urllib.error.HTTPError as e:
        return e.code, e.headers, e.read()


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def upstream_tree():
    status, _, body = http("GET", f"{UPSTREAM}/api/models/{REPO}/tree/{REVISION}?recursive=true")
    if status != 200:
        raise SystemExit(f"error (upstream): cannot list {REPO}@{REVISION} on the Hub (HTTP {status})")
    return {e["path"]: e for e in json.loads(body) if e["type"] == "file"}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin", required=True)
    ap.add_argument("--python", required=True, help="virtualenv python with the pinned clients")
    ap.add_argument("--prefix", required=True)
    ap.add_argument("--run-dir", required=True)
    ap.add_argument("--demo", action="store_true", help="also print the revision manifest")
    ap.add_argument("--keep", action="store_true", help="skip cleanup (leaves the mirrored revision in B2)")
    args = ap.parse_args()
    os.makedirs(args.run_dir, exist_ok=True)
    c = Checks()
    common = ["--repo", REPO, "--revision", REVISION, "--prefix", args.prefix]
    results = {"repo": REPO, "revision": REVISION, "prefix": args.prefix, "upstream": UPSTREAM}
    state = {"server": None, "mirrored": False}
    interrupted = False
    try:
        steps(args, c, common, results, state)
    except KeyboardInterrupt:
        interrupted = True
        results["interrupted"] = True
        print("interrupted", flush=True)
    finally:
        if state["server"] is not None:
            state["server"].terminate()
            state["server"].wait(timeout=10)
        if state["mirrored"] and not args.keep:
            print("== 6/6 cleanup: delete exactly the keys this run wrote", flush=True)
            code = run_tool(args.bin, ["cleanup"] + common, os.path.join(args.run_dir, "cleanup.log"))
            c.check("cleanup command exits 0", code == 0, f"exit {code}")
            gone = subprocess.run([args.bin, "manifest"] + common, capture_output=True, text=True)
            c.check("revision is gone from B2 after cleanup (manifest: not-found, exit 3)",
                    gone.returncode == 3 and "not-found" in gone.stderr, f"exit {gone.returncode}")
            again = subprocess.run([args.bin, "cleanup"] + common, capture_output=True, text=True)
            c.check("a second cleanup finds nothing left under the revision prefix",
                    again.returncode == 0 and "cleanup removed 0 object versions" in again.stdout
                    and "kept " not in again.stdout + again.stderr,
                    again.stdout.strip().splitlines()[-1] if again.stdout.strip() else "")
    code = finish(c, results, args, interrupted)
    return 130 if interrupted else code


def steps(args, c, common, results, state):
    print(f"== 1/6 mirror {REPO}@{REVISION} into B2 under {args.prefix}", flush=True)
    state["mirrored"] = True  # cleanup also removes files of a failed or interrupted mirror
    code = run_tool(args.bin, ["mirror", "--repo", REPO, "--revision", REVISION, "--prefix", args.prefix],
                    os.path.join(args.run_dir, "mirror.log"))
    c.check("mirror command exits 0", code == 0, f"exit {code}")
    if code != 0:
        return

    print("== 2/6 read every object back from B2 and compare with the manifest", flush=True)
    code = run_tool(args.bin, ["verify"] + common, os.path.join(args.run_dir, "verify.log"))
    c.check("B2 read-back matches manifest SHA-256 for every object", code == 0, f"exit {code}")
    with open(os.path.join(args.run_dir, "manifest.json"), "w") as f:
        mcode = subprocess.run([args.bin, "manifest"] + common, stdout=f, stderr=subprocess.PIPE, text=True).returncode
    with open(os.path.join(args.run_dir, "manifest.json")) as f:
        manifest = json.load(f)
    results["manifest_files"] = manifest["files"]
    c.check("manifest command prints the revision manifest", mcode == 0 and manifest["revision"] == REVISION)

    print("== 3/6 serve and download through HF_ENDPOINT with the real clients", flush=True)
    port = free_port()
    endpoint = f"http://127.0.0.1:{port}"
    server_log = open(os.path.join(args.run_dir, "server.log"), "w")
    server = state["server"] = subprocess.Popen([args.bin, "serve", "--addr", f"127.0.0.1:{port}", "--prefix", args.prefix],
                              stdout=server_log, stderr=subprocess.STDOUT)
    for _ in range(100):
        try:
            if http("GET", endpoint + "/healthz")[0] == 200:
                break
        except OSError:
            pass
        time.sleep(0.1)
    else:
        c.check("service starts", False)
        return
    hf_home = os.path.join(args.run_dir, "hf-home")
    env = {k: v for k, v in os.environ.items() if not k.startswith(("B2_", "HF_"))}
    env.update(HF_ENDPOINT=endpoint, HF_HOME=hf_home, HF_HUB_DISABLE_TELEMETRY="1", TOKENIZERS_PARALLELISM="false")
    # Stage lines stream live; the full client log (library warnings included)
    # goes to client-stderr.log and the JSON result to client.json.
    client_json = os.path.join(args.run_dir, "client.json")
    tail = []
    with open(client_json, "w") as out, open(os.path.join(args.run_dir, "client-stderr.log"), "w") as log:
        proc = subprocess.Popen([args.python, os.path.join(HERE, "client_check.py"), "--repo", REPO,
                                 "--revision", REVISION, "--weights", WEIGHTS],
                                env=env, stdout=out, stderr=subprocess.PIPE, text=True)
        for line in proc.stderr:
            log.write(line)
            tail = (tail + [line.rstrip()])[-8:]
            if line.startswith("client: "):
                print("  " + line, end="", flush=True)
        code = proc.wait()
    c.check("client_check.py exits 0", code == 0, f"exit {code}" + ("" if code == 0 else ": " + " | ".join(tail)[-600:]))
    if code != 0:
        return
    with open(client_json) as f:
        client = json.load(f)
    results["client"] = client
    print(f"  clients: huggingface_hub {client['versions']['huggingface_hub']}, "
          f"transformers {client['versions']['transformers']}, torch {client['versions']['torch']}", flush=True)

    print("== 4/6 compare with the upstream Hub revision and check ranged reads", flush=True)
    up = upstream_tree()
    results["upstream_tree"] = up
    mi = client["model_info"]
    c.check("revision endpoint returns the pinned commit and every file",
            mi["sha"] == REVISION and mi["siblings"] == sorted(up), f"{len(mi['siblings'])} siblings")
    got = client["snapshot_download"]["files"]
    c.check("snapshot_download returns exactly the upstream file list", sorted(got) == sorted(up),
            f"{len(got)} files")
    by_path = {f["path"]: f for f in manifest["files"]}
    for path, e in sorted(up.items()):
        g = got.get(path, {})
        if e.get("lfs"):
            ok = g.get("sha256") == e["lfs"]["oid"]
            ref = f"sha256 {e['lfs']['oid'][:16]}... (Hub LFS oid)"
        else:
            ok = g.get("git_oid") == e["oid"]
            ref = f"git blob {e['oid'][:16]}... (Hub oid)"
        ok = ok and g.get("size") == e["size"] and by_path.get(path, {}).get("sha256") == g.get("sha256")
        c.check(f"{path}: downloaded bytes match the Hub revision and the manifest", ok, f"{g.get('size')} bytes, {ref}")
    t = client["transformers"]
    c.check("Transformers loads the model and runs a forward pass",
            t["finite"] and t["last_hidden_state_shape"][-1] == 128,
            f"{t['model']} {t['parameters']} params, hidden state {t['last_hidden_state_shape']}")
    rd = client["ranged_second_download"]
    c.check("ranged second download matches the Hub SHA-256", rd["sha256"] == up[WEIGHTS]["lfs"]["oid"],
            f"{rd['size']} bytes")
    server_log.flush()
    ranged = []
    with open(os.path.join(args.run_dir, "server.log")) as f:
        for line in f:
            if f"/resolve/{REVISION}/{WEIGHTS}" in line and "status=206" in line and "b2_range=" in line:
                ranged.append(line.strip())
    served = 0
    blocks = []
    for line in ranged:
        served += int(line.split(" bytes=")[1].split()[0])
        blocks.append(int(line.split("b2_range=")[1].split()[0].split("+")[1]))
    results["ranged_log_lines"] = ranged
    results["ranged_block_bytes"] = blocks
    c.check("second download was served by ranged B2 reads (HTTP 206, NewRangeReader)",
            len(ranged) >= 2 and served >= up[WEIGHTS]["size"],
            f"{len(ranged)} ranged reads of {', '.join(map(str, blocks))} bytes, {served} bytes in total")
    # Downloads the clients gave up on and retried still end with the right
    # bytes, so they never fail a check; count them so a slow link shows up.
    issues = {"client_aborted": 0, "b2_read_error": 0, "b2_short_read": 0}
    with open(os.path.join(args.run_dir, "server.log")) as f:
        for line in f:
            for tag in issues:
                if re.search(rf"\b{tag}\b", line):
                    issues[tag] += 1
    results["interrupted_downloads"] = issues
    detail = ", ".join(f"{k}={v}" for k, v in issues.items())
    if any(issues.values()):
        c.warn("service log shows interrupted downloads that clients retried "
               "(on a slow link, raise HF_HUB_DOWNLOAD_TIMEOUT)", detail)
    else:
        print(f"INFO  no interrupted downloads in the service log  {detail}", flush=True)
    for name, r in sorted(client["negative"].items()):
        c.check(f"client gets the right error for {name.replace('_', ' ')}", r["ok"], f"raised {r['raised']}")

    s, _, b = http("GET", f"{endpoint}/api/models/{REPO}/tree/{REVISION}?recursive=true")
    mine = {e["path"]: e for e in json.loads(b) if e["type"] == "file"} if s == 200 else {}
    same = sorted(mine) == sorted(up) and all(
        mine[p]["oid"] == e["oid"] and mine[p]["size"] == e["size"]
        and (mine[p].get("lfs") or {}).get("oid") == (e.get("lfs") or {}).get("oid") for p, e in up.items())
    c.check("tree endpoint lists the same paths, sizes, oids and LFS oids as the Hub", same, f"{len(mine)} files")

    print("== 5/6 refusals", flush=True)
    s, h, b = http("GET", f"{endpoint}/api/models/{REPO}/revision/{'0' * 40}")
    c.check("unmirrored revision: 404 RevisionNotFound with a clear message",
            s == 404 and h.get("X-Error-Code") == "RevisionNotFound" and b"not mirrored" in b, b.decode()[:120])
    s, _, _ = http("GET", f"{endpoint}/{REPO}/resolve/{REVISION}/..%2Fmanifest.json")
    c.check("path traversal in the file path: 400", s == 400, f"HTTP {s}")
    s, _, _ = http("GET", f"{endpoint}/api/models/..%2F..%2Fx/y/revision/{REVISION}")
    c.check("path traversal in the repo id: 400", s == 400, f"HTTP {s}")
    s, _, _ = http("PUT", f"{endpoint}/{REPO}/resolve/{REVISION}/config.json")
    c.check("writes are refused: 405", s == 405, f"HTTP {s}")
    s, h, _ = http("HEAD", f"{endpoint}/{REPO}/resolve/{REVISION}/{WEIGHTS}")
    c.check("HEAD sends ETag, X-Repo-Commit, X-Linked-Size and no Xet headers",
            s == 200 and h.get("X-Repo-Commit") == REVISION and h.get("X-Linked-Size") == str(up[WEIGHTS]["size"])
            and h.get("ETag") == f'"{up[WEIGHTS]["lfs"]["oid"]}"' and not any(k.lower().startswith("x-xet") for k in h),
            f"ETag {h.get('ETag')}")
    unsupported = []
    with open(os.path.join(args.run_dir, "server.log")) as f:
        for line in f:
            if "status=404" in line and "resolve" not in line and "revision/" not in line:
                unsupported.append(line.split(" path=")[1].split()[0])
    results["optional_endpoint_404s"] = sorted(set(unsupported))

    if args.demo:
        print("== revision manifest (from B2)", flush=True)
        with open(os.path.join(args.run_dir, "manifest.json")) as f:
            print(f.read(), flush=True)


def finish(c, results, args, interrupted=False):
    results["checks"] = c.items
    results["warnings"] = c.warnings
    with open(os.path.join(args.run_dir, "results.json"), "w") as f:
        json.dump(results, f, indent=2, sort_keys=True)
    total = len(c.items)
    passed = total - len(c.failed)
    where = os.path.relpath(args.run_dir)
    if interrupted:
        print(f"\ninterrupted: the run did not finish ({passed} of the {total} checks that ran passed); details in {where}/",
              flush=True)
    else:
        warned = f", {len(c.warnings)} warning(s)" if c.warnings else ""
        print(f"\n{passed} of {total} checks passed{warned}; details in {where}/", flush=True)
    return 1 if c.failed else 0


if __name__ == "__main__":
    sys.exit(main())
