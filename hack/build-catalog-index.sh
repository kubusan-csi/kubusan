#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# One-shot rebuild of the lab catalog index image and push to the
# cluster's internal registry, for the kubusan-catalog CatalogSource
# (docs/1-getting-started.md, Step 1A).  Run it after every release
# whose bundle should be visible in the lab: the OCP-shipped
# community-operators catalog is release-pinned and deliberately lags
# the hub, so the custom catalog is OUR visibility channel there
# (docs/6-public-migration.md, Step 3 and Step 5).
#
# The five walls this script encodes — each learned the hard way on
# the lab (2026-12-17) so nobody has to rediscover them:
#
#  1. A bundle image served directly as a CatalogSource does NOT
#     work: the bundle is FROM scratch with no entrypoint, so the
#     registry pod dies with "no command specified".  The index must
#     be a runnable grpc catalog image — hence the whole
#     opm-generate + build + push dance below, no shortcut.
#  2. `opm index add` needs `--mode=semver` for our history: the
#     published v0.23.0/v0.23.1 bundle images still carry the stale
#     package annotation kubusan-csi (fixed for the catalog copies
#     only, issue #437), so plain replaces mode refuses them
#     ("must belong to exactly one package") - and the 0.23.x
#     replaces chain can never chain into 0.24.x anyway.
#  3. opm's generated index.Dockerfile FROMs a builder base that is
#     not pullable from here; rewrite the FROM line to
#     quay.io/operator-framework/opm:v1.74.0 — the runnable base,
#     kept in lockstep with the pinned opm binary (v1.74.0, see the
#     --opm default and docs/1 Step 1A).
#  4. opm scatters `bundle_tmp*`, `index_build_tmp*` and
#     `index.Dockerfile*` into the CURRENT directory; run from a
#     repository checkout and it litters git status.  Always run it
#     from a scratch dir — the temp workdir below is that dir.
#  5. Pushing to the internal registry takes three steps: `oc
#     registry login` for a token, `sudo podman login <route>
#     --tls-verify=false`, `sudo podman push --tls-verify=false`
#     (the default-route's serving cert is signed by the cluster CA,
#     which this host does not trust).  Here the token lands only in
#     a temp-file dockerconfig that the EXIT trap deletes, so no
#     credential survives on disk.
#
# Bundle refs are expected pinned by digest (@sha256:...); a
# tag-reference is warned about loudly, because a moved tag between
# index build and later verification is exactly the stale-push trap
# docs/6 Step 3 documents.
set -euo pipefail

OPM_BASE_IMAGE=quay.io/operator-framework/opm:v1.74.0

usage() {
	cat <<'EOF'
Usage: hack/build-catalog-index.sh --bundles REF[,REF...] --tag TAG [options]

  --bundles   Comma-separated bundle image refs to index.  Pin each
              one by digest (@sha256:...); refs without a digest are
              warned about hard.
  --tag       Tag for the built index image, e.g. v0.24.1.
  --registry  Internal registry route (host[:port]).  Default: the
              cluster's own registry, discovered via
              `oc get route default-route -n openshift-image-registry
               -o jsonpath='{.spec.host}'`.
  --project   Namespace owning the index image (default: kubusan-catalog).
  --image     Image name in that namespace
              (default: kubusan-catalog-index).
  --opm       Path to the opm binary (default: ~/bin/opm, v1.74.0;
              install recipe in docs/1-getting-started.md, Step 1A).

Builds and pushes <registry>/<project>/<image>:<tag>, then prints the
final ref and the `oc patch catalogsource` command that points the
lab CatalogSource at it.  Needs: logged-in `oc`, rootful `sudo
podman`, and bundle refs reachable from this host (quay.io digests
are; an internally-served bundle additionally needs opm's
--skip-tls-verify, which this script does not pass).
EOF
}

die() { echo "error: $*" >&2; exit 1; }

bundles=""
tag=""
registry=""
project="kubusan-catalog"
image="kubusan-catalog-index"
opm="${HOME}/bin/opm"

while [ $# -gt 0 ]; do
	case "$1" in
		--bundles)
			[ $# -ge 2 ] || die "--bundles needs a value"
			bundles=$2; shift 2 ;;
		--tag)
			[ $# -ge 2 ] || die "--tag needs a value"
			tag=$2; shift 2 ;;
		--registry)
			[ $# -ge 2 ] || die "--registry needs a value"
			registry=$2; shift 2 ;;
		--project)
			[ $# -ge 2 ] || die "--project needs a value"
			project=$2; shift 2 ;;
		--image)
			[ $# -ge 2 ] || die "--image needs a value"
			image=$2; shift 2 ;;
		--opm)
			[ $# -ge 2 ] || die "--opm needs a value"
			opm=$2; shift 2 ;;
		-h|--help)
			usage; exit 0 ;;
		*)
			echo "error: unknown argument: $1" >&2
			usage >&2
			exit 1 ;;
	esac
done

[ -n "$bundles" ] || { usage >&2; die "--bundles is required"; }
[ -n "$tag" ] || { usage >&2; die "--tag is required"; }

# --- preflight ----------------------------------------------------------

[ -x "$opm" ] || die "no executable opm at '$opm' — install it (docs/1 Step 1A) or pass --opm; expected version v1.74.0, matching $OPM_BASE_IMAGE"
command -v oc >/dev/null 2>&1 || die "'oc' not found — installing a catalog index needs a logged-in oc client"
command -v podman >/dev/null 2>&1 || die "'podman' not found — the index image is built and pushed with (rootful) podman"

# Digest pinning: not fatal, but warn hard (a tag can move under us;
# docs/6 Step 3's stale-push trap is exactly that).
IFS=',' read -r -a refs <<< "$bundles"
unpinned=""
for ref in "${refs[@]}"; do
	case "$ref" in
		'') die "--bundles contains an empty entry" ;;
		*@sha256:*) ;;
		*) unpinned="${unpinned:+$unpinned,}$ref" ;;
	esac
done
if [ -n "$unpinned" ]; then
	echo "WARNING: bundle ref(s) NOT pinned by digest: $unpinned" >&2
	echo "WARNING: a tag can be re-pushed under the index later (docs/6 Step" >&2
	echo "WARNING: 3 stale-push trap).  Resolve to @sha256:... before trusting" >&2
	echo "WARNING: this index:  podman inspect <ref> --format '{{.Digest}}'" >&2
fi

if [ -z "$registry" ]; then
	registry=$(oc get route default-route -n openshift-image-registry \
		-o jsonpath='{.spec.host}' 2>/dev/null || true)
	[ -n "$registry" ] || die "no --registry given and the default-route of openshift-image-registry could not be read — is 'oc login' valid against this cluster?"
fi

final_ref="${registry}/${project}/${image}:${tag}"

echo "bundles:  $bundles"
echo "registry: $registry"
echo "index:    $final_ref"
echo "opm:      $opm"

# --- temp workspace (wall 4: opm dumps bundle_tmp*/index_build_tmp*/
# index.Dockerfile* into the CWD; the registry token lives here too, so
# the trap also guarantees no credential outlives the run) --------------

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# --- wall 5: registry credentials, token only in the temp dockerconfig --

oc registry login --to "${work}/dockerconfig.json" ||
	die "'oc registry login' failed — log in with 'oc login' first"
chmod 600 "${work}/dockerconfig.json"
# </dev/null: podman login re-validates the authfile's credentials for
# this registry; if it cannot, fail fast instead of hanging on a prompt.
sudo podman login --authfile "${work}/dockerconfig.json" \
	--tls-verify=false "$registry" < /dev/null ||
	die "rootful podman could not authenticate to '$registry' with the freshly issued oc token"

# --- walls 1-3: runnable index, semver mode, pinned FROM base -----------

cd "$work"
"$opm" index add --bundles "$bundles" --mode=semver --generate
[ -f index.Dockerfile ] || die "opm --generate did not write index.Dockerfile in $work"
sed -i "s|^FROM .*|FROM ${OPM_BASE_IMAGE}|" index.Dockerfile

# --network=host: the Dockerfile's RUN steps resolve bundles during the
# build, and rootful podman on the lab host only has working networking
# with the host network namespace.
sudo podman build --network=host -t "$final_ref" -f index.Dockerfile .
sudo podman push --authfile "${work}/dockerconfig.json" \
	--tls-verify=false "$final_ref"

echo
echo "index image pushed:  $final_ref"
echo "point the lab CatalogSource at it (namespace is load-bearing):"
echo "  oc -n openshift-marketplace patch catalogsource kubusan-catalog --type=merge -p '{\"spec\":{\"image\":\"${final_ref}\"}}'"
echo "then wait for it to resolve:"
echo "  oc -n openshift-marketplace wait catalogsource/kubusan-catalog --for=jsonpath='{.status.connectionState.lastObservedState}'=READY --timeout=180s"
