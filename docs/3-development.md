# Development

Information relevant for KubuSAN developers.

## Where things live

The full architecture — components, CRDs, the blob abstraction, the
device-mapper stack and the NBD-based pool migration — is documented in
[docs/2-architecture.md](2-architecture.md); read that first and treat
it as the source of truth.  This page covers the repository layout and
the day-to-day build/test loop only.

As before, the code separates a *manager* layer (all storage on the
backing shared volume group: LVM, device mapper, NBD) from the *CSI
gRPC* layer (which knows neither LVM nor NBD).  The split now lives
in — paths in alphabetical order:

| Path | Contents |
|---|---|
| `.github/` | CI and release workflows (`workflows/ci.yml`, `workflows/release.yml`) |
| `api/` | one API group (`kubusan.io/v1alpha1`): CRD Go types — `Volume`, `Snapshot`, `ThinPoolLv`, `NBDExport`, `KubuSanStorage`, `KubuSanDeviceInventory` |
| `bundle/` + `bundle.Dockerfile` | OLM bundle (CSV, CRDs, metadata, scorecard tests) — generated, never hand-edited: `make bundle` regenerates, CI diffs it (drift = red) |
| `cmd/` | one binary (`main.go`) for everything; the first argument selects the mode (`csi-controller-plugin`, `csi-node-plugin`, `cluster-controller-manager`, `node-controller-manager`, `preflight-storage`) |
| `config/` | `operator/` holds the CSV source (kustomize) consumed by `make bundle`; `make generate` writes generated CRD/RBAC YAML into `deploy/kubernetes/{crd,rbac}` |
| `deps/` | `Containerfile` packaging pre-built dependency layers (published under `quay.io/kubusan-csi/`, consumed by the driver's `Containerfile`; never run standalone) |
| `deploy/` | install overlays: `kubernetes/` (plain-kustomize: `crd`, `rbac`, `manager`, `csi`, `preflight`, `examples`, priority class), `openshift/`, `devel/` (dev overlays), `namespace/`, `operator/extras/` (generated) |
| `docs/` | the numbered documentation canon (this page is [docs/3](3-development.md); architecture truth lives in [docs/2](2-architecture.md)) |
| `hack/` | generators only: `generate_bundle.py`/`.sh`, `generate_operands.py`/`.sh` (what `make bundle` invokes) |
| `img/` | artwork, single source `kubu.svg` — every image is rendered from it (never hand-made, never image-generated) |
| `internal/common` | shared helpers: `commands`, `config`, `dm`, `nbd`, `quiesce`, `slices`, `takeover` |
| `internal/csi` | CSI identity/controller/node gRPC services |
| `internal/lockd` | lock-stack supervision, including telling foreign `lvmlockd`/`sanlock` daemons apart from ours |
| `internal/manager/cluster` | cluster-scoped reconcilers (Volume/Snapshot intent, operand bootstrap); no host access |
| `internal/manager/common/blobs` | `BlobManager` interface plus the thin- and linear-mode implementations |
| `internal/manager/node` | node-scoped reconcilers (the actual LVM/NBD work, QMP `NbdExport` serving) |
| `internal/operator` | OLM operator: `operands` (reconciler plus the embedded manifests `make` generates into it) and `csvpolicy` |
| `internal/preflight` | the read-only host/storage probe behind `kubusan preflight-storage`, the wizard and the device inventory |
| `internal/testutil` | test fixtures: `crds` (envtest assets), `fakeexec` (scripted host commands) |
| `tests/` | e2e canon (see "Running e2e tests" below): `run.sh`, `t/` (the suite tests), `t-data/`, `lib/`, `deployers/`, `kubevirt/` (VM harness), `preflight/`, `lab/` and `lab3/` (mini-labs) |
| `vendor/` | vendored Go dependencies (`go mod vendor`); after touching `go.mod`/`go.sum`, re-run `go mod vendor` and commit the result — CI builds against the tree |

Everything else at the top level is build output or local work, not
tracked: `bin/` (downloaded tools — `setup-envtest`, `golangci-lint`,
envtest assets under `bin/k8s/`, build products), `artifacts/` (test
output), and a developer-local `ai-workspace/` journal plus an optional
local `lab/` scratch directory (git-ignored, nothing the project needs
to build).  Root files worth knowing: `Makefile` (every pinned tool
version), `Containerfile` (the driver image), `release.sh` (the
release flow, dry-run in CI), `CHANGELOG.md`, `PROJECT`
(kubebuilder's scaffold metadata).

Cloning notes: in the default *thin* mode clones and restores are
native LVM thin snapshots — no data copy; where bytes do need to be
populated (linear mode, some restore paths) the node controller runs
`dd` itself as a cancellable reconcile worker, not via a Kubernetes
`Job` as an early design once did.

## Day-to-day loop

- Build: `go build ./...` or `make build` (also regenerates and lints;
  binary lands in `bin/kubusan`).
- Format: `make fmt`; the pinned linter enforces `gofmt`/`goimports`
  anyway (config: `.golangci.yml`).
- Lint: `make lint` (`make lint-fix` to auto-fix).  Uses a pinned
  `golangci-lint` (version `GOLANGCI_LINT_VERSION` in the `Makefile`)
  that the `Makefile` downloads into `bin/` on first use.  `go vet`
  runs as `make vet` and as a prerequisite of the test targets.
- Unit tests (envtest): `make test-unit`.  This runs `vet` and `lint`
  first, then `go test ./...` with kubebuilder control-plane binaries
  provided by `setup-envtest`; the `Makefile` fetches the assets (k8s
  `ENVTEST_K8S_VERSION`, currently 1.29.0) into `bin/` and passes them
  via `KUBEBUILDER_ASSETS`.  The equivalent manual invocation:

  ```console
  WATCH_NAMESPACE=kubusan-system \
      KUBEBUILDER_ASSETS="$(bin/setup-envtest-release-0.20 use 1.29.0 --bin-dir bin -p path)" \
      go test ./...
  ```

- Coverage: `make test-cover` writes `cover.out`; inspect with
  `go tool cover -func=cover.out`.  CI enforces a total-coverage floor
  — raise it together with new tests, never lower it.
- Regenerate CRDs/deepcopy after touching `api/` or `+kubebuilder`
  markers: `make generate` (pinned `controller-gen`).  CI fails if
  generated files are out of date.
- Container image: `make container` (test) / `container-multiarch`
  (release), built from `Containerfile`.

## CI and releases

- `.github/workflows/ci.yml` runs on every push/PR: generated-files
  check, lint + vet, unit tests with coverage and the coverage floor,
  the bundle drift job (re-runs `make bundle` with the CSV `createdAt`
  pinned from the committed file and diffs `bundle/`,
  `deploy/operator/extras/` and `internal/operator/operands/`),
  a container-image build validation, the `dco` sign-off check, and
  the `release.sh` dry-run guard (see below).
- `.github/workflows/release.yml` runs on `v*` tags: publishes the
  container image to `ghcr.io/kubusan-csi/kubusan` (`<tag>` + `latest`,
  linux/amd64 only — `make container-multiarch` exists locally but
  nothing publishes multi-arch yet) and creates the GitHub release.
  Maintainers run `release.sh` locally to prepare the release commit
  (version pins, generated files, plus operator bundle regeneration).
  `./release.sh --dry-run VERS PREV` rehearses the whole flow — every
  edit, generator and verification — without committing, and CI runs
  exactly that on every push/PR (the `release.sh dry-run` job), so a
  broken release script is red before anyone reaches for it.

## Running e2e tests

`tests/run.sh` runs the tests in `tests/t/` either against a fresh VM
cluster it builds itself (kcli backend) or against an existing cluster
(`--use external`, with `--kubeconfig` and `--vg`).  Run it without
arguments for the full usage; highlights:

- `tests/run.sh all` — every test in a fresh cluster.
- `tests/run.sh --use external ... suite` — install the driver once on
  the existing cluster and run the whole canon unattended, with JUnit
  XML + per-test logs under `--artifacts`.
- `--pause-on-failure` — interactive shell after a failing test, with
  helper commands for CSI logs and ssh into cluster nodes.
- `sandbox` / `sandbox-no-install` — set up a cluster (optionally
  without installing KubuSAN) and drop you into a shell; useful for
  experimentation and demos.

The kcli backend provisions real VMs; on libvirt hosts you may need to
add yourself to the `libvirt` group to avoid repeated password prompts.

Two lighter-weight labs are documented separately:

- `tests/lab/` — single-node mini-lab (Tier T1, loopback LUN).
- `tests/lab3/` — 3-node k3s-on-qemu mini-lab with a shared block LUN
  (Tier T2); `build-cluster.sh`, `deploy.sh`, `smoke.sh`,
  `power-fail.sh`; see its README.

Test-area conventions, the `KUBUSAN_FSTYPE` replay mechanism and the
feature gates are documented in
[`tests/README.md`](../tests/README.md).
