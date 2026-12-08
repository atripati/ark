# ARK Core RC1 — Artifact Manifest

This manifest pins the exact immutable artifact for the real-world validation phase. Every future
experiment MUST cite this source commit / tag and verify the bridge + wheel SHA-256 below.

```
source commit:   bdf7d37044f3c9632f617832e4a83f40c04fb08d
git tag:         v0.1.0-rc1   (annotated, local; NOT pushed)
package version: 0.1.0rc1
build timestamp: 2026-09-05T00:17:54Z (UTC)
```

## Toolchain

```
Go:               go1.26.1 darwin/arm64
Python (builder): CPython 3.14.3
build backend:    setuptools (python -m build 1.6.0), build_wheel.sh (release script)
```

## Bridge (Go supervision bridge — bundled in the wheel as ark/_bridge/ark-bridge)

```
filename:  ark-bridge
sha256:    32fb7e206db904539cc5cb871dd621f3f41cd679cf3d1ce6e01231181e3f1e3f
size:      6664002 bytes
type:      Mach-O 64-bit executable arm64 (CGO_ENABLED=0, -trimpath -ldflags="-s -w")
build:     from source commit bdf7d37, in an isolated `git worktree` at tag v0.1.0-rc1
```

The bridge bundled INSIDE the wheel was verified byte-identical (same SHA-256) to this frozen build.

```
protocol_version: 1
capabilities:
  supervision
  action_binding
  consume
  authorization_id
  namespace
  transaction_isolation
  freshness
  durable_authz
  trusted_provider
  status_reconcile
  audit
```

## Wheel (Python SDK)

```
filename: ark_agent_runtime-0.1.0rc1-py3-none-macosx_12_0_arm64.whl
version:  0.1.0rc1
sha256:   17609a540f8709411e7108ff9c20dd6316a99a312f98c5d23b42770d09f69c6b
size:     2765915 bytes
tag:      py3-none-macosx_12_0_arm64  (any Python 3; macOS floor 12.0; Apple Silicon)
location: RELEASE_RC1/ark_agent_runtime-0.1.0rc1-py3-none-macosx_12_0_arm64.whl
```

**Platform scope (honest):** this freeze built and verified the **macOS arm64** wheel only. The
four other release targets (linux x86_64, linux arm64, macOS x86_64, windows x86_64) cross-compile
cleanly via `GOOS`/`GOARCH` in `build_wheel.sh` but were **not** built or tested in this freeze;
build and verify them on their platforms (CI matrix) before using them in any experiment.

## Test summary (on the frozen source, pre-commit working tree == committed RC1 content)

```
go vet (authz, supervise, telemetry, ark-bridge, cmd/ark):   clean
go test (per package, top-level+subtests):
    pkg/authz       28
    pkg/supervise   48
    pkg/telemetry   11
    cmd/ark-bridge  46
go test -race (authz, supervise, telemetry, ark-bridge):     clean
go test ./... (whole module):                                all packages ok
multi-process durability (spawns real processes):            3/3 pass
    TestMultiProcess_ExactlyOneConsumer
    TestMultiProcess_ReplayAfterRestartRefused
    TestMultiProcess_UnavailableStoreFailsClosed
Python (PYTHONPATH=sdk/python pytest):                        122 passed, 1 skipped
    (the 1 skip is the live-OpenAI test — no network credential in this env)
clean-install verification (installed wheel, outside repo):  13/13 pass
    import, bundled-bridge discovery, handshake, protocol=1, supervision-off-by-default,
    trusted-provider ALLOW, poisoned-proposal REJECT, safe ALLOW, consume, duplicate-consume
    refused, action-mismatch refused, durable single-use replay refused, stale-bridge fails loud
```

## Python compatibility

The wheel is `py3-none` (ABI-independent — the bridge is a subprocess, not a C extension), so it
imports on any CPython 3.9+. Clean-install enforcement was verified locally on CPython 3.14.3. The
repository CI compatibility matrix covers Python 3.9–3.14; that matrix was not re-run as part of
this local freeze.

## Reproducing this artifact

```bash
git checkout v0.1.0-rc1                 # or commit bdf7d37
cd sdk/python && ./build_wheel.sh       # builds bridge from source, then the wheel
shasum -a 256 ark/_bridge/ark-bridge    # must equal the bridge sha256 above
shasum -a 256 dist/*.whl                # must equal the wheel sha256 above (per platform)
```

_No secrets or machine credentials are recorded here. Not pushed; local freeze pending review._
