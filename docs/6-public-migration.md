# 6. Public migration runbook

Everything that must happen — in order — when this repository and its
images move from private to public.  Publishing and OperatorHub
submission are deliberately decoupled: once the publication steps
(Step 0 through Step 3) are done, anyone who knows the repository URL
has both documented installation paths working (the operator via Quick
Start A's own catalog, and the plain manifests), while the
community-operators submission (Step 4) follows as an independent
phase.  Prepared before
the switch so the day itself is mechanical.  Owner: maintainer; steps marked *(user)* need accounts
only the maintainer controls.

## Step -1 — KubuSAN rename sprint (precondition) — **DONE 2026-11-25**

Executed in place: repo sweep merged (PR #74 et al.), GitHub org
renamed `kubesan-csi` → `kubusan-csi` and repo `kubesan` → `kubusan` (the bare
`kubusan` handle is permanently blocked by GitHub, see docs/7), ghcr
images migrated with the org, Quay org `kubusan-csi` created with the
rebuilt dependency images, both labs rebuilt green on `kubusan.io`.
This runbook now speaks the final names throughout; remaining
`kubesan*` mentions would be historical only.

## Step 0 — freeze

* Finish/merge all open PRs; pause feature branches.
* Everyone with a clone: note pinned commits — the history rewrite in
  Step 1 invalidated all clones and CI caches that predate it
  (re-clone; old local tags still pointing at pre-purge objects are
  dead).

## Step 1 — purge historical blobs (force-push!) — **DONE 2026-11-29**

`artifacts/` (127 MB of pod logs) had been accidentally committed in
the v0.12.0 release and removed in v0.14.0, but the blobs lived on in
history.  Purged with git-filter-repo and force-pushed; verified
against GitHub: no branch and no tag tree contains `artifacts/`
anymore (local clones predating the rewrite still *show* the old tags
— stale objects, re-clone).  Commands, kept for the record:

```console
pip install --user git-filter-repo
git clone --mirror git@github.com:kubusan-csi/kubusan.git kubusan-mirror
cd kubusan-mirror
git count-objects -v        # note size-in-packfile
git filter-repo --path artifacts/ --invert-paths
git count-objects -v        # should drop by ~127 MB
git fsck
git push --force --all origin
git push --force --tags origin
```

GH support can run `git gc` on the backend if the repo size does not
shrink promptly.

### Bewusst akzeptiert (2026-11-29; corrected after an external review)

* Issue/PR cross-references still point into the purged pod logs.
  What is actually in them: the original entry recorded "a full scan
  confirmed zero credential patterns" - that claim was wrong. An
  external review found kubeconfig remnants in those logs, including
  service-account tokens and internal network addresses. Every one
  of them belonged to our own test clusters - clusters that were
  never public, whose certificates, tokens and identities we control
  outright.
* Why acceptance still carries here: the repository was private from
  its very first commit, so the logs' exposure surface was GitHub's
  own internal systems (stored objects, support tooling) and never
  the public internet; and because the affected clusters are ours,
  the mitigation is one-sided and complete - rotate the tokens or
  retire the clusters, at any time, without consulting anyone. That
  is exactly the policy at the end of this list.
* A second history rewrite would not even change the mechanics: a
  local filter-repo pass cannot reach GitHub's `refs/pull/*`
  references, so deleting those objects is a GitHub-support act,
  not a git act - and it is not worth opening that door for material
  that was never publicly reachable.
* Lab names in issue text revisions (edit history): accepted, same
  reasoning.
* Credential policy for anything that could ever have been logged or
  shown up in history: **rotate, never rewrite**.

## Step 2 — flip the repo and packages to public *(user)* — **DONE; verified 2026-12-07**

GitHub package visibility is **not** inherited from the repository
(GitHub docs), so every asset flips on its own, in this order:

1. **Repository public** — Settings → General → *Change visibility* →
   Public.  **DONE** (flipped; items 2–4 verified against the live
   repo on 2026-12-07).
2. **Private vulnerability reporting** — *immediately afterwards*:
   Settings → Security → Advanced Security → *Private vulnerability
   reporting* → *Enable*.  This cannot precede the flip — GitHub
   offers PVR only on public repositories (docs: "Owners and
   administrators of public repositories can …").  Enabling it is
   what brings the advisory machinery to life: the Security tab's
   "Report a vulnerability" form and the reporting route SECURITY.md
   links start working at that moment (until then the advisories
   path 404s, which is why SECURITY.md says "if enabled").
3. **ghcr package public** — ghcr.io → package `kubusan-csi/kubusan` →
   *Package settings* → *Change visibility* → **PUBLIC**.  **This is
   one-way** (a public package cannot be made private again), and it
   applies to all versions.  If the old `kubusan-csi/kubesan` package
   still exists, flip or delete it the same way.  Re-tag/re-push any
   release version that was private-only.  **DONE** — the package is
   public (one-way flip), verified via anonymous pull below.
4. **Verify anonymous access** — mint an anonymous pull token and GET
   the release manifest by tag *and* by digest; both must return 200,
   not 401/DENIED:

```console
TOKEN=$(curl -s "https://ghcr.io/token?scope=repository:kubusan-csi/kubusan:pull" \
    | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
for ref in v0.17.1 sha256:64a0d033d6906b87ac78ef1f848a540a85ba180afbe3e5dbc295143de92be7e1; do
    curl -s -o /dev/null -w "%{http_code}  ${ref}\n" \
      -H "Authorization: Bearer ${TOKEN}" \
      -H 'Accept: application/vnd.docker.distribution.manifest.v2+json, application/vnd.oci.image.manifest.v1+json' \
      "https://ghcr.io/v2/kubusan-csi/kubusan/manifests/${ref}"
  done
```

   (The digest is that of the `v0.17.1` release image built by
   `release.yml` (confirm against `podman manifest inspect
   ghcr.io/kubusan-csi/kubusan:v0.17.1` right before the flip); the
   digest GET is what proves old pinned references — e.g. the
   bundle's — keep working.)  **DONE 2026-12-07** — GETs for the tag
   and for digest `sha256:64a0d033d6906b87ac78ef1f848a540a85ba180afbe3e5dbc295143de92be7e1`
   both returned 200 anonymously.
5. **Social preview** — Settings → General → *Social preview*: upload
   `img/kubu-social-preview.png` (Kubu on white, 1280×640 — GitHub's
   recommended size; rendered from `img/kubu.svg`).  The section only
   appears once the repository is public; it cannot be set via the API.
   **Done 2026-12-09** — `img/kubu-social-preview.png` (rendered from
   `img/kubu.svg`) uploaded on the Settings page.
6. **Branch protection** — protect `main`: required status checks
   *DCO sign-off*, *Build, lint and unit tests*, *Bundle, extras and
   embedded operands in sync*, *Container image builds* and
   *release.sh dry-run*; allow merge commits only (disable squash and
   rebase merges, per the merge-commit policy in CONTRIBUTING.md).
   **DONE** — `main` is protected with the five required checks and
   merge commits only (verified 2026-12-07).
7. **Delete stale branches** — every already-merged feature/release
   branch, so the public branch list is clean.  **DONE** — the remote
   carries only `main` (verified 2026-12-07).
8. **OperatorHub (phase 2, independent of the switch)** — the Quay
   bundle is already public and the CSV references the operand image
   by tag, so listing costs nothing but the community-operators pull
   requests (docs/5, OperatorHub-PR tasks).  Until the listing is
   live, README Quick Start A and docs/1 are the canonical operator
   installation path for testers; nothing there depends on this step.

Known non-issue once public: the bundle's CSV `createdAt` is derived
from the HEAD committer date, so every new commit makes `make bundle`
rewrite that single line.  The committed bundle is in sync whenever a
re-run's diff is *only* the `createdAt` line — normalize the check
with `git diff -- bundle/ deploy/operator/extras/ | grep -v createdAt`
(nothing left but the matching +/- lines) instead of chasing the
timestamp, or pin it via `BUNDLE_CREATED_AT` for a byte-exact rerun.

## Step 3 — Quay bundle image *(user)* — **DONE for `v0.17.1` (2026-12-07)**

OperatorHub pipelines build/validate bundles from Quay; create a
public application repository under a Quay org:

* *(user)* Quay org `kubusan-csi` — **exists since 2026-11-25**; still
  needed: public application repository `kubusan-operator-bundle`
  (Quay robots cannot create repos, so a human creates it once).
* Build and push:

```console
make bundle                                   # from the release tag
podman build -f bundle.Dockerfile \
    -t quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.1
podman push quay.io/kubusan-csi/kubusan-operator-bundle:v0.17.1
```

* `operator-sdk bundle validate <image> --image-builder podman \
    --select-optional 'name in (operatorhubv2,operatorhub,community,capabilities,categories)'`
  locally before pushing (operator-sdk ≥ 1.40 renamed the old
  `--select-all`; run `--list-optional` for the current set);
  `optional` findings are OK, `required` are not (mirrors what the
  OperatorHub CI runs). Verified green 2026-12-02 with operator-sdk
  v1.42.3 on the bundle built from the re-rolled `v0.17.0-beta` tag,
  and again 2026-12-06 (operatorhub validator, from the `v0.17.1`
  release tree).
* The bundle must be built from the release tag being published; the
  first bundle pushed on 2026-12-02 predated the automation wave and
  lacked the operand-bootstrap RBAC and the sidecar-linked
  permissions — re-pushing the same tag replaces it on Quay.
* **Anti-stale gate after any bundle push** — verify what the tag
  actually serves, from outside, before believing the push:

```console
TOKEN=$(curl -s "https://quay.io/v2/auth?scope=repository:\
    kubusan-csi/kubusan-operator-bundle:pull&service=quay.io" \
    | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
curl -sI -H "Authorization: Bearer ${TOKEN}" \
    -H 'Accept: application/vnd.oci.image.manifest.v1+json' \
    "https://quay.io/v2/kubusan-csi/kubusan-operator-bundle/manifests/v0.17.1" \
    | grep -i docker-content-digest
# then pull that digest, extract /manifests (podman create + cp; the
# bundle image is scratch, no shell), and check BOTH:
#   grep -c escalate  <csv>   # >= 1: operand-bootstrap RBAC present
#   grep createdAt    <csv>   # matches the date of the bundle build
```

  (A same-name push of an old local image silently passes `podman
  push` and leaves the tag stale — caught this way on 2026-12-03.)
* [ ] **After every Quay bundle push: refresh the lab catalog index**
  with `hack/build-catalog-index.sh` (digest-pinned bundle ref, new
  index tag) and patch the `kubusan-catalog` CatalogSource to the
  printed ref — the lab then sees the release immediately instead of
  waiting on the OCP-pinned `community-operators` catalog, which
  deliberately lags the hub (docs/1-getting-started.md, Step 1B):

  ```console
  hack/build-catalog-index.sh \
      --bundles quay.io/kubusan-csi/kubusan-operator-bundle@sha256:<digest> \
      --tag vX.Y.Z
  ```

## Step 4 — community-operators pull requests — **DONE for `v0.23.0` (submitted 2026-12-15, k8s-operatorhub/community-operators#10270)**

Submit against **`k8s-operatorhub/community-operators`** (verified
2026-12-15 via operatorhub.io "Add your Operator"; the former target
`operator-framework/community-operators` is archived — re-check at
every submission, this has moved before).  Package name is
**`kubusan-operator`**, derived from the CSV name prefix
`kubusan-operator.vX.Y.Z` (issue #431 — the directory must carry that
name, not the Quay repo name `kubusan-csi`).

1. Directory `operators/kubusan-operator/<version>/`: copy `manifests/`,
   `metadata/` and `tests/` from this repo's `bundle/` (scorecard
   config already pins the test image by digest).
2. First version: `replaces`/`skipRange` empty, `supersedes` omitted.
   Every later version: the cut already carries `spec.replaces`
   (inherited from the committed bundle CSV by default, or explicit
   via `./release.sh --replaces vPREV vX.Y.Z`; docs/5-operator.md,
   "Upgrading through a self-hosted catalog") - normally no manual
   CSV edits here.  **Standing exception (issue #653): the edge must
   point at the channel head of the target publication at PR time,
   never at a fixed older version.**  The operatorhub.io chain is
   linear: while a PR waits in the pipeline, other versions can merge
   (ours included), and an edge naming a version the merged head
   already supersedes makes the pipeline's `opm index add` prune that
   head — the `orange` job then fails deterministically.  Lesson from
   v0.25.13: the cut baked `replaces: kubusan-operator.v0.25.10`
   while operatorhub.io had already merged v0.25.12, so the hub PR
   had to re-point the edge v0.25.10 → v0.25.12
   (k8s-operatorhub/community-operators#10388, merged).  Re-check the
   head of `operators/kubusan-operator/` in **both** hubs
   (k8s-operatorhub/community-operators and
   redhat-openshift-ecosystem/community-operators-prod) right before
   submitting; `release.sh` prints the comparison at cut time and
   `./release.sh --check-replaces VERS PREV` reruns it standalone
   (offline-safe: an unreachable hub warns, never blocks).
3. CSV annotations: `containerImage` = the **operator operand image,
   byte-identical to the deployment container** (the hub harness
   `kiwi / Full operator test` fails the PR otherwise: "Value of
   'metadata.annotations.containerImage' not used in any container");
   in practice `ghcr.io/kubusan-csi/kubusan:vX.Y.Z`, same string as
   `install.spec.deployments[...].containers[0].image`. Do NOT put the
   Quay bundle reference here - the bundle is how the catalog ingests
   the manifests, not a workload image.
   `categories: Storage`, capability/feature bars honest
   (`basic install`), description already carries the privileged
   node-agent rationale (docs/5-operator.md item 5).
4. `operators/kubusan-operator/ci.yaml` with `reviewers:` listing the
   maintainer GitHub handles (the upstream repo has no `OWNERS`/
   `OWNERS_ALIASES` files — checked on `main` 2026-12-14; the
   `reviewers` list is what gates the pipeline's `authorized-changes`
   auto-merge, and a PR author listed there self-authorizes; the
   first submission still gets a maintainer look). The list may be
   created in the same PR as the first version. CSV
   `maintainers`/`support` use `kubusan-csi@kubusan.io` (already the
   generator default).
5. Expect the pipeline to re-run bundle-validation and scorecard;
   budget 1–2 days of review-comment iterations.  Answer on the
   maintainer email promptly — stale maintainers get PRs closed.

## Step 5 — after the listing is live

* Docs: install instructions gain the OperatorHub tile; keep the
  kustomize path documented.
* Per-release lab visibility: with every published bundle, refresh the
  lab catalog index via `hack/build-catalog-index.sh` and patch the
  `kubusan-catalog` CatalogSource (Step 3 above) — the OCP-pinned
  `community-operators` catalog will not surface the release for its
  own reasons.
* P6: automate tag → images → bundle → PR in the Release workflow
  (`docs/3-development.md` gets the pipeline notes).
* Optional FBC catalog image (docs/5-operator.md item 4) for CI.

## Release supply chain and attestations (issue #322, state 2026-12-14)

Honest per-artifact map of what publication proves, what it does not,
and who builds what.  The chain hardened in #322: all third-party
Actions in `ci.yml`/`release.yml` are pinned to full commit SHAs, the
CI kubectl downloads verify against `dl.k8s.io`'s published
`kubectl.sha256`, the image's own inputs (Fedora base, node, golang,
the nbd-client helper) are digest-pinned, the security-relevant runtime
RPM set is pinned to exact `name-version-release`, and `vendor/` is
gated against a clean `go mod vendor` resolution in CI.

| Artifact | Built by | Attested? |
|---|---|---|
| `ghcr.io/kubusan-csi/kubusan` | `release.yml` on `v*` tags (buildx) | **yes** — SLSA provenance `mode=max` + SBOM as OCI attachments |
| `quay.io/kubusan-csi/nbd-client-i` | **manual** (`deps/Containerfile` header runbook) | no |
| `quay.io/kubusan-csi/kubusan-tools` | **manual** (same runbook) | no |
| `quay.io/kubusan-csi/kubusan-operator-bundle` | **manual** (`release.sh` regenerates `bundle/`; Step 3 pushes) | no |

**The image attestation.**  Every release workflow run attaches build
provenance and an SBOM next to the pushed manifest (signed keyless via
the runner OIDC identity).  Verify from outside:

```console
cosign verify-attestation --type slsaprovenance1 \
    ghcr.io/kubusan-csi/kubusan:vX.Y.Z \
    --certificate-identity 'https://github.com/kubusan-csi/kubusan/.github/workflows/release.yml@refs/tags/vX.Y.Z' \
    --certificate-oidc-issuer 'https://token.actions.githubusercontent.com'
```

The SBOM (`--type cyclonedx`/`spdx` in the same referrer set) covers
what buildx saw: the built Go module graph (identical to `vendor/` by
CI's re-vendor gate) and the pinned RPM layer.

**The manual artifacts — documented, deliberately not automated.**
The NBD helper and kubusan-tools are cut rarely, by hand, from
`deps/Containerfile`; the nbd source there is pinned to an upstream
commit SHA, the build inputs are now digest-pinned and the nbd-client
build moved to Fedora 45 (the previous Fedora 40 base was EOL).  Their
consumer — the main Containerfile — references the helper by digest,
so a re-push of a helper tag cannot move a release image.  Bundle
publication (Step 3) is likewise the manual `release.sh` + `podman
push` runbook.  We deliberately skip adding SBOM/attestation
automation (e.g. a syft + cosign pipeline) for these three today: the
bundle is a scratch image of static manifests whose integrity the
Step 3 anti-stale gate and the OperatorHub pipeline's own
bundle-validation re-check already police, and the helper images are
reproducible from this repo's pinned Containerfile — an unsigned,
self-issued attestation from the maintainer's build machine would add
ceremony without adding a verifiable third-party claim.  If the
project later wants attestations for the bundle too, the natural home
is the P6 automation (Step 5) that turns tag → images → bundle → PR
into a workflow run: buildx/cosign in CI gives them the same keyless
identity chain the release image has, for free.

**Residual risks, accepted:**

* `dnf update` in the image build still floats the *transitive* RPM set
  under the eight pinned NVRA (`nbd`, `qemu-img`, `util-linux-core`,
  `e2fsprogs`, `xfsprogs`, `lvm2`, `lvm2-lockd`, `sanlock`).  Full
  NEVRA pinning of every transitive package would break the build on
  each Fedora errata refresh for no proportionate gain; instead a pin
  going stale fails the build loudly and forces a reviewed re-pin.
* Manual cuts of helper/bundle images happen on the maintainer's
  machine — the mitigations are reproducibility (pinned sources and
  digests in `deps/Containerfile`) and the post-push verification
  gates (Step 3), not attestation.
* `sbom: true` publishes buildkit's build-time SBOM; it describes the
  build inputs, not an independent scan of the final filesystem.
