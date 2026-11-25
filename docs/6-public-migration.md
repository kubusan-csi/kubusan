# 6. Public migration runbook

Everything that must happen — in order — when this repository and its
images move from private to public, and the operator is submitted to
OperatorHub.  Prepared before the switch so the day itself is
mechanical.  Owner: maintainer; steps marked *(user)* need accounts
only the maintainer controls.

## Step -1 — Kubusan rename sprint (precondition)

Run the full rename **before** any of the steps below (breaking name
layers are free only while the project is private): scope, rules and
the name story are in `docs/7-kubusan-rename.md`.  After the sprint,
every `kubesan*` identifier in this runbook reads as its `kubusan*`
counterpart (`kubesan-csi` org → `kubusan`, module/CSV/domain
`kubesan.io` → `kubusan.io`, maintainer mailbox
`kubusan-csi@kubusan.io` — already live as a forwarder).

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
$ git clone --mirror git@github.com:kubesan-csi/kubesan.git kubesan-mirror
$ cd kubesan-mirror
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

All clones (dev machine, lab VM tooling, ocp4bm jump host) must be
re-cloned; old tags pointing at pre-purge objects should be treated as
dead.  `git fsck` in the mirror before pushing; GH support can run
`git gc` on the backend if the repo size does not shrink promptly.

## Step 2 — flip the repo and packages to public *(user)*

* GitHub: repository settings → *Change visibility* → Public.
* ghcr.io: `ghcr.io/kubesan-csi/kubesan` (+ sidecar images) — packages
  settings → change visibility to public (applies to all versions).
  Verify anonymously: `skopeo inspect --raw docker://ghcr.io/kubesan-csi/kubesan:v0.14.0`
  or `curl -s https://ghcr.io/v2/kubesan-csi/kubesan/manifests/<tag> -H 'Authorization: Bearer $(curl -s "https://ghcr.io/token?scope=repository:kubesan-csi/kubesan:pull" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')'`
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

* *(user)* Quay org `kubesan-csi` (can log in with the GitHub account)
  + application repository `kubesan-operator-bundle`, public.
* Build and push:

```console
$ make bundle                                   # from the release tag
$ podman build -f bundle.Dockerfile \
    -t quay.io/kubesan-csi/kubesan-operator-bundle:v0.14.0
$ podman push quay.io/kubesan-csi/kubesan-operator-bundle:v0.14.0
```

* `operator-sdk bundle validate quay.io/... --select-all --list-validations`
  locally before pushing; `optional` failures are OK, `required` are
  not (mirrors what the OperatorHub CI runs).

## Step 4 — community-operators pull requests

Submit against the OperatorHub community repository (check
operatorhub.io "Add your Operator" for the canonical repo and current
PR template at submission time — it has moved before).

1. Directory `operators/kubesan-csi/<version>/`: copy `manifests/`,
   `metadata/` and `tests/` from this repo's `bundle/` (scorecard
   config already pins the test image by digest).
2. First version: `replaces`/`skipRange` empty, `supersedes` omitted.
3. CSV annotations: `containerImage` = the Quay bundle image,
   `categories: Storage`, capability/feature bars honest
   (`basic install`), description already carries the privileged
   node-agent rationale (docs/5-operator.md item 5).
4. `OWNERS_ALIASES` PR in the same repository adding
   `kubesan-csi-approvers`/`-reviewers` with the maintainer GitHub
   handles; CSV `maintainers`/`support` use
   `kubesan-csi@kubesan.io` (already the generator default).
5. Expect the pipeline to re-run bundle-validation and scorecard;
   budget 1–2 days of review-comment iterations.  Answer on the
   maintainer email promptly — stale maintainers get PRs closed.

## Step 5 — after the listing is live

* Docs: install instructions gain the OperatorHub tile; keep the
  kustomize path documented.
* P6: automate tag → images → bundle → PR in the Release workflow
  (`docs/3-development.md` gets the pipeline notes).
* Optional FBC catalog image (docs/5-operator.md item 4) for CI.
