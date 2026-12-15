# Contributing to KubuSAN

Thanks for your interest in contributing!  This document covers the
mechanics: how to build, test and submit changes.  For code design and
background, see [docs/3-development.md](docs/3-development.md).

## Prerequisites

- **Go** — the version from `go.mod` (`go 1.26.0` at the time of
  writing; a newer 1.26.x works too).
- **make** and **git**.
- **podman** or **docker** — only needed to build container images
  (`make container`); the Makefile defaults to podman via
  `CONTAINER_TOOL`.
- **kubectl** and **python3** with **PyYAML** — only needed for
  `make bundle` (the bundle generator renders the kustomize manifests
  with `kubectl kustomize` and splits them with a Python script).
- **shellcheck** — only needed to pre-lint the test suite tree; CI's
  *Shell lint (shellcheck)* job runs it on every pull request.
- Nothing else has to be installed by hand: the Makefile downloads its
  tools into `./bin` with pinned versions (controller-gen,
  setup-envtest, golangci-lint, operator-sdk).

All commands below run from the repository root.  `make help` lists
the available targets.

## Building

```console
$ make build        # runs generate + vet + lint, then builds bin/kubusan
$ make container    # build a single-arch container image (podman)
```

## Running the unit tests

```console
$ make test-unit
```

The target fetches the envtest kubebuilder assets (via its
`setup-envtest` target, Kubernetes 1.29 assets) and sets
`KUBEBUILDER_ASSETS` for you.  It also exports `WATCH_NAMESPACE`
(default `kubusan-system`) — that variable is required because the
config package resolves the namespace during package init; tests fail
without it.  If you prefer to invoke `go test` directly, you must set
both variables yourself, mirroring the recipe in the Makefile (after
`make envtest` has downloaded the assets):

```console
$ WATCH_NAMESPACE=kubusan-system \
  KUBEBUILDER_ASSETS="$(bin/setup-envtest-release-0.20 use 1.29.0 --bin-dir "$PWD/bin" -p path)" \
  go test ./...
```

(The simpler and recommended way is `make test-unit`.)  CI runs
`make test-cover` and enforces a total-coverage floor of 30%;
reproduce locally with the same command:

```console
$ make test-cover
```

## Linting and formatting

```console
$ make lint         # golangci-lint (pinned version, in bin/)
$ make lint-fix     # same, applying auto-fixes where possible
$ make vet          # go vet
$ make fmt          # go fmt
```

`make build` and the test targets run vet and lint as prerequisites,
so a clean `make test-unit` already covers them.

If you change API types (`api/v1alpha1/*_types.go`) or RBAC markers,
regenerate the derived files — CI fails if they are out of date:

```console
$ make generate
```

The full map of committed generator output — never edit these by hand,
change the source and re-run the generator in the same commit:

| Generated file(s) | Source | Generator |
|---|---|---|
| `deploy/kubernetes/crd/`, `deploy/kubernetes/rbac/role.yaml` | API types and `+kubebuilder:rbac` markers | `make generate` |
| `bundle/`, `deploy/operator/extras/`, `internal/operator/operands/manifests.yaml` | kustomize manifests under `deploy/kubernetes/`, `deploy/snapshots/` and `config/operator/` | `make bundle` |
| `img/kubu-icon.png`, `img/kubu-social-preview.png` | `img/kubu.svg` (the single artwork source) | re-render the SVG (see *Artwork* below) |

## Writing tests

The suite tree is shell; CI lints it with **shellcheck** and runs
offline **shell selftests** (guest-console parser, kubevirt relay, trio
ledger, preflight quorum).  Reproduce both locally before pushing:

```console
$ shellcheck -S warning tests/**/*.sh          # or the CI job's file list
$ python3 -m unittest discover -s tests/kubevirt   # console harness UTs
```

Every new or substantially changed test under `tests/` adds **one row
to the catalogue** in [tests/README.md](tests/README.md): path, a
one-sentence purpose (link the issue/PR it came from and name any twin
tests), supported modes, storage classes, and execution form — follow
the existing rows.  When a test is first validated on a real cluster,
record the verdict (date, cluster, image, result) in
[docs/10-test-status.md](docs/10-test-status.md).  That file is the
project's test memory; an unrecorded verdict effectively did not
happen.

## Operator bundle

The OLM bundle under `bundle/` is generated from the kustomize
manifests; see [docs/5-operator.md](docs/5-operator.md) before
touching anything in that area.

```console
$ make bundle            # regenerate bundle/ (hack/generate-bundle.sh)
$ make bundle-validate   # validate with the pinned operator-sdk in bin/
$ make bundle-build      # build the bundle image locally
```

`make bundle-validate` downloads operator-sdk (pinned version,
checksum-verified) into `bin/` automatically.

CI re-runs `make bundle` in the *Bundle, extras and embedded operands
in sync* job (pinned `kubectl`, `BUNDLE_CREATED_AT` taken from the
committed CSV) and fails when `bundle/`, `deploy/operator/extras/` or
the operator's embedded operand manifests
(`internal/operator/operands/manifests.yaml`) drifted from their
sources — if you touch `deploy/kubernetes/`, `config/operator/` or
`hack/generate_bundle.py`, regenerate and commit the output in the
same pull request.  The rendering is byte-sensitive to the kustomize
version, so use the `kubectl` version the CI jobs pin
(`KUBECTL_VERSION` in `.github/workflows/ci.yml`); if your only diff
is the CSV `createdAt` line, see the normalisation note in
[docs/6-public-migration.md](docs/6-public-migration.md).

## Changelog

User-visible changes add an entry under `[Unreleased]` in
[CHANGELOG.md](CHANGELOG.md) in the same pull request — one paragraph
per change, Keep-a-Changelog sections (`Added`/`Changed`/`Fixed`/…),
written for whoever hits the behaviour later, naming the issue or PR.
Releases date the section; contributors never re-date old entries.

## End-to-end tests

The e2e suite lives in [tests/](tests/README.md) and runs against a
**real Kubernetes cluster** — it cannot run in CI or on a laptop
without one.  Entry point:

```console
$ make test-e2e      # = tests/run.sh all; see tests/run.sh --help
```

See [tests/README.md](tests/README.md) and
[docs/3-development.md](docs/3-development.md) for cluster setup and
suite options, and [docs/10-test-status.md](docs/10-test-status.md)
for what is validated where.

## Developer Certificate of Origin (DCO)

Every commit must be signed off per the [Developer Certificate of
Origin](https://developercertificate.org/).  Use the `-s` flag:

```console
$ git commit -s -m "csi: fix the thing"
```

This appends a trailer like:

```
Signed-off-by: Jane Doe <jane@example.com>
```

The name and e-mail in the trailer must match the commit author, and
signing declares that you have the right to submit the change under
the project's Apache 2.0 license.  CI enforces this with a `dco` job
on every pull request; it compares the trailer's name and e-mail
against the commit author (case-insensitively).  Forgot to sign a
commit?  Fix it with `git commit --amend -s` or
`git rebase --signoff <base>`.

## Commit message style

History uses a lowercase, imperative subject prefixed with the area
the change touches, for example:

```
csi: keep clone/restore UUID regeneration robust
manager: stop announcing Frozen for freezes that never happened
docs: quiesced snapshots bring file-system consistency
```

Conventional-commit style scopes (`feat(node):`, `fix(cluster):`) also
appear; either form is fine as long as the prefix says which part of
the codebase changed.  Explain the *why* in the body.

## Pull request flow

1. Branch from `main`, make your changes (signed commits, see above).
2. Before pushing, run at least `make test-unit` (and `make generate`
   if you touched types/RBAC).
3. Open a pull request against `main`.  Describe what changed and
   why; link related issues.  A finding that first needs proving —
   a bug you have to demonstrate, an unexplained failure — gets an
   issue with the evidence attached before the fix lands.
4. All CI jobs must pass before merge: build/lint/unit tests, the
   bundle/extras/embedded-operand drift check, the container image
   build, the `release.sh` dry-run guard, and the `dco` check.
5. Maintainers merge pull requests with a **merge commit** — do not
   squash or rebase a branch after review feedback has been given;
   address comments in new commits instead.

### External contributions

Pull requests from outside the maintainers are welcome — fixes, docs,
tests and features alike.  Because KubuSAN is storage infrastructure
that runs privileged on every node, we apply a few extra guardrails to
contributions we do not author ourselves:

* Every pull request gets a human maintainer review before merge;
  green CI is necessary, never sufficient.  Maintainers merge, nobody
  else.
* First-time contributors' workflow runs are approved by a maintainer
  before they execute (GitHub's default for fork pull requests), and
  fork CI never receives repository secrets.
* Changes to the trust-critical surface — `.github/workflows/`,
  `release.sh`, `hack/` generators, the operator bundle/CSV, and
  `SECURITY.md` — are reworked or explicitly co-authored by a
  maintainer, never merged verbatim from an outside branch.
* For larger features, open an issue first so design happens before
  code; a pull request is not the place for that discussion.

`CODEOWNERS` names the maintainer(s) whose review a change needs.

By contributing you agree that your contributions are licensed under
the Apache 2.0 license, as stated in [LICENSE](LICENSE).

New files carry a one-line license header with the SPDX identifier, in
the file type's comment syntax (`# SPDX-License-Identifier: Apache-2.0`
for shell, YAML and the like; `// SPDX-License-Identifier: Apache-2.0`
for Go): short, scannable, and machine-readable, so license scanners
attribute every file without full boilerplate.

## Artwork

Every repository graphic renders from the single source
`img/kubu.svg`: `img/kubu-icon.png` (512 px) and
`img/kubu-social-preview.png` (1280×640, white background — the GitHub
social-preview size); the overview diagram lives beside them with its
`overview.excalidraw` source.  Change the SVG and re-render the PNGs in the
same commit; do not draw replacements by hand, and never create
project artwork with image generators.

## Code of conduct

Participation is governed by our [Code of Conduct](CODE_OF_CONDUCT.md).
