# b2-hf-model-mirror: build, unit tests, and the end-to-end check against real B2.
#
#   make build    build bin/b2-hf-model-mirror
#   make unit     go vet + unit tests (no credentials, no network)
#   make check-config   check the B2 settings (authorize, open the bucket) in seconds
#   make test     unit tests, then the end-to-end check against real B2
#   make demo     the end-to-end check, printing the revision manifest
#   make cleanup NONCE=<nonce> [PREFIX=<prefix>/]   remove what a kept run left in B2;
#                 pass the same NONCE and, if that run set one, the same PREFIX
#
# Every run writes under b2-hf-model-mirror-tests/<nonce>/ in your bucket (a new
# nonce per run) and deletes exactly what it wrote at the end. Override with
# NONCE=... or PREFIX=... (PREFIX must end in /).

GO      ?= go
PYTHON  ?= python3
VENV    := .local/venv
BIN     := bin/b2-hf-model-mirror
# Expanded once, so every recipe in one make run sees the same nonce.
USER_NONCE := $(NONCE)
NONCE   := $(or $(USER_NONCE),$(shell date -u +%Y%m%dT%H%M%SZ)-$(shell od -An -N2 -tx1 /dev/urandom | tr -d ' \n'))
PREFIX  ?= b2-hf-model-mirror-tests/$(NONCE)/
RUN_DIR := .local/runs/$(NONCE)

.PHONY: build unit check-config test demo e2e cleanup venv clean

build:
	$(GO) build -trimpath -o $(BIN) ./cmd/b2-hf-model-mirror

unit:
	$(GO) vet ./...
	$(GO) test ./...

# Pinned, hash-checked client libraries, inside the repo only.
$(VENV)/.installed: tests/integration/requirements.txt
	@$(PYTHON) -c 'import sys; sys.exit(sys.version_info < (3, 11))' 2>/dev/null || { \
	  echo "error: the end-to-end check needs Python 3.11 or later, but '$(PYTHON)' is missing or older."; \
	  echo "       Install Python 3.11+ or point to it, for example: make test PYTHON=python3.12"; exit 2; }
	@echo "installing pinned clients (huggingface_hub, Transformers, CPU PyTorch) into $(VENV)"
	$(PYTHON) -m venv $(VENV)
	$(VENV)/bin/python -m pip install --disable-pip-version-check --require-hashes -r tests/integration/requirements.txt
	touch $@

venv: $(VENV)/.installed

# Runs before the first-run client install, so wrong B2 settings fail in seconds.
check-config: build
	@$(BIN) check-config

e2e: build check-config venv
	@echo "== real-B2 checks: a failing upload source leaves no object, and a failed re-mirror keeps the served revision"
	$(GO) test -count=1 -tags integration ./internal/store ./internal/mirror -run Integration -v -args -prefix="$(PREFIX)"
	$(VENV)/bin/python tests/integration/e2e.py --bin $(BIN) --python $(VENV)/bin/python \
		--prefix "$(PREFIX)" --run-dir "$(RUN_DIR)" $(E2E_FLAGS)

test: unit
	@$(MAKE) --no-print-directory e2e NONCE="$(NONCE)"

demo:
	@$(MAKE) --no-print-directory e2e NONCE="$(NONCE)" E2E_FLAGS="--demo $(E2E_FLAGS)"

cleanup:
	@test -n "$(USER_NONCE)" || { echo "usage: make cleanup NONCE=<nonce of the kept run>"; exit 2; }
	@$(MAKE) --no-print-directory build
	$(BIN) cleanup --repo prajjwal1/bert-tiny --revision 6f75de8b60a9f8a2fdf7b69cbd86d9e64bcb3837 --prefix "$(PREFIX)"

clean:
	rm -rf bin
