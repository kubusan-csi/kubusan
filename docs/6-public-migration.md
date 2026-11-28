# 6. Public migration runbook

Everything that must happen — in order — when this repository and its
images move from private to public, and the operator is submitted to
OperatorHub.  Prepared before the switch so the day itself is
mechanical.  Owner: maintainer; steps marked *(user)* need accounts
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
* Everyone with a clone: note pinned commits — history rewriting in
  Step 1 invalidates all existing clones and CI caches.

## Step 1 — purge historical blobs (force-push!)

`artifacts/` (127 MB of pod logs) was accidentally committed in the
v0.12.0 release and removed in v0.14.0, but the blobs live on in
history.  Purge before making anything public:

```console
$ pip install --user git-filter-repo
$ git clone --mirror git@github.com:kubusan-csi/kubusan.git kubusan-mirror
$ cd kubusan-mirror
$ git count-objects -v        # note size-in-packfile
$ git filter-repo --path artifacts/ --invert-paths
$ git count-objects -v        # should drop by ~127 MB
```

Then force-push everything (branch protection off first, back on
afterwards):

```console
$ git push --force --all origin
$ git push --force --tags origin
```

All clones (dev machine, lab VM tooling, the jump host of lab cluster A — OpenShift bare metal —) must be
re-cloned; old tags pointing at pre-purge objects should be treated as
dead.  `git fsck` in the mirror before pushing; GH support can run
`git gc` on the backend if the repo size does not shrink promptly.

## Step 2 — flip the repo and packages to public *(user)*

* GitHub: repository settings → *Change visibility* → Public.
* ghcr.io: `ghcr.io/kubusan-csi/kubesan` (historical package name —
  it followed the org rename; new pushes land as
  `ghcr.io/kubusan-csi/kubusan` matching the renamed repo, see docs/7)
  — packages settings → change visibility to public (applies to all
  versions).
  Verify anonymously: `skopeo inspect --raw docker://ghcr.io/kubusan-csi/kubesan:v0.14.0`
  or `curl -s https://ghcr.io/v2/kubusan-csi/kubesan/manifests/<tag> -H 'Authorization: Bearer $(curl -s "https://ghcr.io/token?scope=repository:kubusan-csi/kubesan:pull" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')'`
  must return the manifest, not 401/DENIED.
* Re-tag/re-push the current release images if any package version
  was private-only.
* Set the repository **social preview** (the icon GitHub shows before
  the repo name and in link unfurling): Settings → General → *Social
  preview* → upload `hack/icon.png` (Kubu). The section only appears
  once the repository is public; it cannot be set via the API.

## Step 3 — Quay bundle image *(user)*

OperatorHub pipelines build/validate bundles from Quay; create a
public application repository under a Quay org:

* *(user)* Quay org `kubusan-csi` — **exists since 2026-11-25**; still
  needed: public application repository `kubusan-operator-bundle`
  (Quay robots cannot create repos, so a human creates it once).
* Build and push:

```console
$ make bundle                                   # from the release tag
$ podman build -f bundle.Dockerfile \
    -t quay.io/kubusan-csi/kubusan-operator-bundle:v0.14.0
$ podman push quay.io/kubusan-csi/kubusan-operator-bundle:v0.14.0
```

* `operator-sdk bundle validate quay.io/... --select-all --list-validations`
  locally before pushing; `optional` failures are OK, `required` are
  not (mirrors what the OperatorHub CI runs).

## Step 4 — community-operators pull requests

Submit against the OperatorHub community repository (check
operatorhub.io "Add your Operator" for the canonical repo and current
PR template at submission time — it has moved before).

1. Directory `operators/kubusan-csi/<version>/`: copy `manifests/`,
   `metadata/` and `tests/` from this repo's `bundle/` (scorecard
   config already pins the test image by digest).
2. First version: `replaces`/`skipRange` empty, `supersedes` omitted.
3. CSV annotations: `containerImage` = the Quay bundle image,
   `categories: Storage`, capability/feature bars honest
   (`basic install`), description already carries the privileged
   node-agent rationale (docs/5-operator.md item 5).
4. `OWNERS_ALIASES` PR in the same repository adding
   `kubusan-csi-approvers`/`-reviewers` with the maintainer GitHub
   handles; CSV `maintainers`/`support` use
   `kubusan-csi@kubusan.io` (already the generator default).
5. Expect the pipeline to re-run bundle-validation and scorecard;
   budget 1–2 days of review-comment iterations.  Answer on the
   maintainer email promptly — stale maintainers get PRs closed.

## Step 5 — after the listing is live

* Docs: install instructions gain the OperatorHub tile; keep the
  kustomize path documented.
* P6: automate tag → images → bundle → PR in the Release workflow
  (`docs/3-development.md` gets the pipeline notes).
* Optional FBC catalog image (docs/5-operator.md item 4) for CI.
