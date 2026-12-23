#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline matrix selftest for ksan-fs-sc (issue #561) against a
# fake-kubectl stub (workload-ready_test.sh pattern -- no cluster).
#
# Background: ksan-fs-sc named its on-demand xfs fixture
# "kubusan-$fstype" -- mode-blind -- always created it with the
# hard-coded mode Thin, and validated only that a same-named class
# exists.  A Linear run therefore silently exercised Thin (possibly a
# stale fixture from an earlier Thin run).  Worse, ksan-stage progress
# and the kubectl create confirmation went to the function's stdout,
# and callers expand $(ksan-fs-sc) directly into PVC YAML heredocs --
# the first use of the fixture produced invalid PVC YAML.
#
# Case classes (per the issue's acceptance criteria):
#   a) ext4 default, both modes      -> kubusan-$mode, no create
#   b) KUBUSAN_FS_SC override        -> verbatim, no create
#   c) xfs first use, both modes     -> per-mode fixture kubusan-$mode-xfs
#                                       carrying the SUITE's mode (Thin AND
#                                       Linear), the mode class's volume
#                                       group, and a PVC heredoc rendered
#                                       from it parses as YAML with the
#                                       class as a single scalar
#   d) xfs reuse                     -> matching class reused, zero calls
#   e) conflicting pre-existing class -> replaced (delete + create), not
#                                       silently exercised in the wrong mode
#   f) wrong volume group            -> replaced as well
#   g) legacy mode-blind kubusan-xfs -> never consulted
# In every case stdout must be exactly the one-line class name.

[[ "${BASH_SOURCE[0]}" == "${0}" ]] || return 0  # inert when sourced by run.sh

set -o errexit -o pipefail -o nounset
export LC_ALL=C

if ! python3 -c 'import yaml' 2>/dev/null; then
    echo "FATAL: python3 with PyYAML is required (see the shell-selftests CI job)" >&2
    exit 1
fi

script_dir="$(dirname "$(realpath -e "$0")")"

# start_time / pause_on_stage are run.sh globals consumed by ksan-stage.
# shellcheck disable=SC2034  # ksan-stage reads both via dynamic scoping
start_time="$( date +%s%N )"
# shellcheck disable=SC2034
pause_on_stage=0
# shellcheck source=/dev/null
source "${script_dir}/logs.sh"
# shellcheck source=/dev/null
source "${script_dir}/test-utils.sh"

workdir="$(mktemp -d "${TMPDIR:-/tmp}/kubusan-fs-sc-test.XXXXXX")"
export workdir
trap 'rm -rf "${workdir}"' EXIT

# --- fake kubectl ----------------------------------------------------------
# Fixture state in ${workdir}:
#   sc.<name>     existing StorageClass: key=value lines (lvmVolumeGroup=,
#                 mode=, fstype=); absent => NotFound / empty
#   created.yaml  body of the most recent 'kubectl create -f -'
#   calls         one line per kubectl call (to count create/delete and
#                 prove legacy names are never consulted)
# 'create' answers on stdout exactly like the real kubectl does -- that
# confirmation is what used to poison $(ksan-fs-sc) (issue #561).
mkdir -p "${workdir}/bin"
cat > "${workdir}/bin/kubectl" <<'STUB'
#!/bin/bash
workdir="${workdir:?}"
printf '%s\n' "$*" >> "${workdir}/calls"
case "$1 $2" in
    'get storageclass')
        name=$3
        if [[ ! -e "${workdir}/sc.${name}" ]]; then
            if [[ "$*" == *--ignore-not-found* ]]; then
                exit 0
            fi
            echo "Error from server (NotFound): storageclasses.storage.k8s.io \"${name}\" not found" >&2
            exit 1
        fi
        if [[ "${4:-}" == -o ]]; then
            qp="${5#jsonpath=}"
            # strip surrounding braces and the .parameters prefix by
            # position (literal { } in ${} patterns invite bash's
            # parser games)
            qp="${qp:1:${#qp}-2}"
            [[ "${qp}" == .parameters* ]] || { echo "fake kubectl: unsupported jsonpath: $5" >&2; exit 64; }
            qp="${qp:11}"
            # ["key"] form (dotted parameter keys) or .key form
            if [[ "${qp}" == \[*\"\] ]]; then
                key="${qp:2:${#qp}-4}"
            else
                key="${qp:1}"
            fi
            # fixtures store the fstype parameter under its short key
            case "${key}" in
                *fstype) key=fstype ;;
            esac
            sed -n "s/^${key}=//p" "${workdir}/sc.${name}"
        else
            printf '%s  kubusan.io  Delete  Immediate  AllowVolumeExpansion  3d\n' "${name}"
        fi
        exit 0
        ;;
    'delete storageclass')
        name=$3
        if [[ ! -e "${workdir}/sc.${name}" ]] && [[ "$*" != *--ignore-not-found* ]]; then
            echo "Error from server (NotFound): storageclasses.storage.k8s.io \"${name}\" not found" >&2
            exit 1
        fi
        rm -f "${workdir}/sc.${name}"
        printf 'storageclass.storage.k8s.io "%s" deleted\n' "${name}"
        exit 0
        ;;
    'create -f')
        cat > "${workdir}/created.yaml"
        name="$( sed -n 's/^  name: //p' "${workdir}/created.yaml" | head -1 )"
        {
            printf 'lvmVolumeGroup='; sed -n 's/^  lvmVolumeGroup: //p' "${workdir}/created.yaml"
            printf 'mode='; sed -n 's/^  mode: //p' "${workdir}/created.yaml"
            printf 'fstype='; sed -n 's|^  csi\.storage\.k8s\.io/fstype: ||p' "${workdir}/created.yaml"
        } > "${workdir}/sc.${name}"
        printf 'storageclass.storage.k8s.io/%s created\n' "${name}"
        exit 0
        ;;
esac
echo "fake kubectl: unexpected call: $*" >&2
exit 64
STUB
chmod +x "${workdir}/bin/kubectl"
export PATH="${workdir}/bin:${PATH}"

pass_count=0
fail_count=0
ok() { : $(( ++pass_count )); printf 'PASS: %s\n' "$1"; }
nok() { : $(( ++fail_count )); printf 'FAIL: %s\n' "$1"; }

# Fresh cluster picture: the two mode classes (distinct volume groups,
# so a mode mix-up cannot hide behind an identical vg).
seed_sc() { # <name> <mode> <fstype> <vg>
    printf 'lvmVolumeGroup=%s\nmode=%s\nfstype=%s\n' "$4" "$2" "$3" > "${workdir}/sc.$1"
}
reset_state() {
    rm -f "${workdir}"/sc.* "${workdir}/created.yaml"
    : > "${workdir}/calls"
    seed_sc kubusan-thin Thin ext4 test-vg1
    seed_sc kubusan-linear Linear ext4 test-vg2
}

# Calls to kubectl recorded since the reset, filtered by verb.
calls() { grep -c "^${1} " "${workdir}/calls" 2>/dev/null || true; }
# Field of the most recent created.yaml (two-space YAML indent).
created_field() { sed -n "s|^  ${1}: ||p" "${workdir}/created.yaml" | head -1; }

reset_state

# --- a) ext4 default: the mode's own class, both modes --------------------------
out="$( mode=thin ksan-fs-sc )"
if [[ "${out}" == "kubusan-thin" ]] && [[ "$( calls create )" == 0 ]]; then
    ok 'a1) ext4 default (thin) -> kubusan-thin, no create'
else
    nok "a1) ext4/thin: got '${out}', creates=$( calls create)"
fi
out="$( mode=linear ksan-fs-sc )"
if [[ "${out}" == "kubusan-linear" ]] && [[ "$( calls create )" == 0 ]]; then
    ok 'a2) ext4 default (linear) -> kubusan-linear, no create'
else
    nok "a2) ext4/linear: got '${out}', creates=$( calls create)"
fi

# --- b) KUBUSAN_FS_SC override ----------------------------------------------------
out="$( mode=thin KUBUSAN_FSTYPE=xfs KUBUSAN_FS_SC=my-class ksan-fs-sc )"
if [[ "${out}" == "my-class" ]] && [[ "$( calls create )" == 0 ]]; then
    ok 'b) KUBUSAN_FS_SC override wins verbatim, no create'
else
    nok "b) override: got '${out}', creates=$( calls create)"
fi

# --- c) xfs first use in each mode: per-mode fixture with the SUITE's mode --------
# The pre-fix function hard-coded mode Thin and shared one class name
# across modes; here a Linear first use must carry mode Linear and the
# volume group of kubusan-linear, and the PVC heredoc callers use must
# render valid YAML: the ksan-stage line and the kubectl create
# confirmation may not leak into storageClassName.
for want_mode in thin linear; do
    reset_state
    case "${want_mode}" in
        thin)   want_class=kubusan-thin-xfs   want_vg=test-vg1 ;;
        linear) want_class=kubusan-linear-xfs want_vg=test-vg2 ;;
    esac
    pvc="$( cat <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: test-pvc
spec:
  storageClassName: $( mode="${want_mode}" KUBUSAN_FSTYPE=xfs ksan-fs-sc )
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 512Mi
  volumeMode: Filesystem
EOF
    )"
    if printf '%s\n' "${pvc}" | python3 -c "
import sys, yaml
d = yaml.safe_load(sys.stdin)
assert d['kind'] == 'PersistentVolumeClaim', d
assert d['spec']['storageClassName'] == '${want_class}', d['spec']
"; then
        ok "c-${want_mode}) PVC heredoc renders valid YAML with storageClassName=${want_class}"
    else
        nok "c-${want_mode}) rendered PVC YAML invalid or wrong class:
${pvc}"
    fi
    if [[ "$( created_field name )" == "${want_class}" ]] &&
            [[ "$( created_field mode )" == "${want_mode^}" ]] &&
            [[ "$( created_field 'csi.storage.k8s.io/fstype' )" == xfs ]] &&
            [[ "$( created_field lvmVolumeGroup )" == "${want_vg}" ]]; then
        ok "c-${want_mode}) fixture created as ${want_class} (mode=${want_mode^}, xfs, vg=${want_vg})"
    else
        nok "c-${want_mode}) wrong fixture content:
$( cat "${workdir}/created.yaml" )"
    fi
done

# --- d) reuse: matching class is used untouched ------------------------------------
reset_state
seed_sc kubusan-thin-xfs Thin xfs test-vg1
out="$( mode=thin KUBUSAN_FSTYPE=xfs ksan-fs-sc )"
if [[ "${out}" == "kubusan-thin-xfs" ]] && [[ "$( calls create )" == 0 ]] &&
        [[ "$( calls delete )" == 0 ]]; then
    ok 'd) matching pre-existing fixture reused untouched (single-line stdout)'
else
    nok "d) reuse: got '${out}', creates=$( calls create) deletes=$( calls delete)"
fi

# --- e) conflicting pre-existing class (the #561 stale-Fixture case) ----------------
# A linear run finds the class under the NEW name but with the wrong
# mode (e.g. created by a pre-fix or hand-made Thin class): it must be
# replaced, not silently exercised.
reset_state
seed_sc kubusan-linear-xfs Thin xfs test-vg2
out="$( mode=linear KUBUSAN_FSTYPE=xfs ksan-fs-sc )"
if [[ "${out}" == "kubusan-linear-xfs" ]] && [[ "$( calls delete )" == 1 ]] &&
        [[ "$( calls create )" == 1 ]] && [[ "$( created_field mode )" == Linear ]]; then
    ok 'e) conflicting class (wrong mode) deleted and recreated with mode=Linear'
else
    nok "e) conflict: got '${out}', creates=$( calls create) deletes=$( calls delete) mode=$( created_field mode)"
fi

# --- f) right mode, wrong volume group -> also replaced ----------------------------
reset_state
seed_sc kubusan-thin-xfs Thin xfs some-other-vg
out="$( mode=thin KUBUSAN_FSTYPE=xfs ksan-fs-sc )"
if [[ "${out}" == "kubusan-thin-xfs" ]] && [[ "$( calls delete )" == 1 ]] &&
        [[ "$( created_field lvmVolumeGroup )" == test-vg1 ]]; then
    ok 'f) class with wrong volume group deleted and recreated'
else
    nok "f) vg conflict: got '${out}', creates=$( calls create) deletes=$( calls delete)"
fi

# --- g) legacy mode-blind kubusan-xfs is never consulted ---------------------------
reset_state
seed_sc kubusan-xfs Thin xfs test-vg1
out="$( mode=thin KUBUSAN_FSTYPE=xfs ksan-fs-sc )"
if [[ "${out}" == "kubusan-thin-xfs" ]] && ! grep -q 'kubusan-xfs' "${workdir}/calls"; then
    ok 'g) legacy kubusan-xfs fixture neither reused nor touched'
else
    nok "g) legacy name consulted: got '${out}':
$( cat "${workdir}/calls" )"
fi

# --- h) stdout purity across the create branch --------------------------------------
# Direct call (no heredoc): stdout must be exactly the class name even
# on first use, where ksan-stage and the create confirmation fire.
reset_state
out="$( mode=thin KUBUSAN_FSTYPE=xfs ksan-fs-sc )"
if [[ "${out}" == "kubusan-thin-xfs" ]] && [[ "${out}" != *$'\n'* ]]; then
    ok 'h) first-use stdout is exactly the one-line class name'
else
    nok "h) stdout leaked progress: [${out}]"
fi

# --- summary -------------------------------------------------------------------------
printf '\n%d passed, %d failed\n' "${pass_count}" "${fail_count}"
(( fail_count == 0 ))
