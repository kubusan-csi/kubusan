#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# vm-trio-ledger.sh — self-describing, hash-chained write ledger for
# tests/t/vm-migration-trio-integrity.sh, plus its OFFLINE proof.
#
# The ledger closes the blind spot a live-migration data-loss scenario
# leaves in a guest that never reboots and never fscks: storage serving a
# stale or bit-rotted block below a mounted filesystem is invisible to the
# guest until someone reads the bytes back. Every record therefore carries
# its own payload checksum AND the chain hash of its predecessor, and the
# scrubber re-derives everything from record 0:
#
#   record n  = one fixed 512-byte slot at byte offset n*512 (one dd per
#               record, no file growth beyond the append point):
#     KTS1|<seq %06d>|<utc>|<payload>|<hash64>\n + space padding to 512
#       payload = three %012x words derived deterministically from seq
#                 ("seed=seq": n*2654435761, n*40503, n*n+7, mod 2^48 each)
#       hash64  = sha256("KTS1|<seq>|<utc>|<payload>|<hash of record n-1>")
#                 record 0 chains from GENESIS = 64 zero characters.
#
# Record 0 is the Round-0 marker: written once before the writer starts,
# carrying a per-run random token; the writer re-reads it every 10th
# iteration so a stale early block is caught IN FLIGHT, not only at scrub
# time ("r0 ok"/"r0 ERR" lines in the writer log).
#
# The commands below are EMITTED as one-line POSIX sh strings because the
# guest side runs them through the serial-console harness (busybox ash on
# cirros) inside nohup sh -c '...' — which is why they use only double
# quotes, no single quotes, and no bash extensions (@PLACEHOLDER@ values
# are substituted by the bash wrappers in this file). The exact same
# emitted strings are the subject of ksan-trio-ledger-selftest: whatever
# passes locally under busybox ash is what runs in the guest.
#
# Selftest (offline, host only — no cluster, no privileges): the ledger
# runs on the raw-disk-image shape of the VM test (the guests drive raw
# devices; byte-offset dd semantics are what the ledger relies on; e2fsck
# accepts image files directly, so the final
# host-side-fsck step is proven against an injected image corruption
# there too). The writer appends chained records, the scrubber verifies;
# corruption injections (payload bit-flip, replayed record, hole, zeroed
# round-0) MUST each be reported by the scrubber at the exact record, and
# the writer's in-flight early-block check must log "r0 ERR".
# Usage:  bash tests/t/lib/vm-trio-ledger.sh selftest
#
# Requirements: Linux with mkfs.ext4/e2fsck; busybox if available
# (stronger ash fidelity — the guest shell), else bash-as-sh with a noted
# caveat.

KSAN_LEDGER_GENESIS=0000000000000000000000000000000000000000000000000000000000000000

# Usage: ksan-trio-gen-token
# 12 hex characters of run-unique entropy for the Round-0 marker.
ksan-trio-gen-token() {
    ( date +%s%N; cat /proc/stat 2> /dev/null || true ) | sha256sum | cut -c1-12
}

# Deterministic payload words for record <expr>, identical in writer and
# scrubber (POSIX sh arithmetic; each word stays below 2^48 so %012x
# renders a fixed 36-char payload). The wrappers substitute the loop var.
_ksan_trio_payload_e1='<expr> * 2654435761 % 281474976710656'
_ksan_trio_payload_e2='<expr> * 40503 % 281474976710656'
_ksan_trio_payload_e3='( <expr> * <expr> + 7 ) % 281474976710656'

# Usage: ksan-trio-r0-cmd <device> <utc> <token> <write-dd-flags> <hash-cmd> <dd-err-file>
# Round-0 marker writer: writes the single record 0 (chained from the
# GENESIS zeros) and echoes "R0HASH=<hash64>" of what it wrote — the
# caller captures it and feeds it to the writer loop and every scrubber.
# The hash input is built with printf (no trailing newline), exactly like
# the scrubber re-derives it.
ksan-trio-r0-cmd() {
    printf '%s\n' \
        "hh=\$( printf \"KTS1|000000|$2|R0-$3|$KSAN_LEDGER_GENESIS\" | $5 ); hh=\${hh%% *}; printf \"%s\n%408s\" \"KTS1|000000|$2|R0-$3|\$hh\" \"\" | dd of=$1 bs=512 count=1 seek=0 conv=notrunc $4 2> $6 && echo \"R0HASH=\$hh\""
}

# Usage: ksan-trio-writer-cmd <device> <write-mode-file> <read-mode-file> \
#            <stop-guard-file> <r0hash> <hash-cmd> <dd-err-file> [interval]
# Continuous writer loop; launch it backgrounded (nohup), the guard file
# stops it. dd write flags are read from <write-mode-file> and read flags
# from <read-mode-file> — the same probe-and-mode-file idiom as
# tests/t/vm-migration-zero-eio.sh, so the direct-vs-fsync choice made on
# the guest is honoured by every write.
# shellcheck disable=SC2016  # $-expansions belong to the emitted guest shell script, not to this file
_ksan_trio_writer_tmpl='i=1; h=@R0@; o=$( cat @WM@ ); ro=$( cat @RM@ 2> /dev/null ); while [ ! -e @STOP@ ]; do s=$( date +%s ); q=$( printf %06d $i ); p=$( printf "%012x%012x%012x" $(( @P1@ )) $(( @P2@ )) $(( @P3@ )) ); hh=$( printf "KTS1|%s|%s|%s|%s" "$q" "$s" "$p" "$h" | @HC@ ); hh=${hh%% *}; if printf "%s\n%387s" "KTS1|$q|$s|$p|$hh" "" | dd of=@DEV@ bs=512 count=1 seek=$i conv=notrunc $o 2> @DD@; then echo "w$i ok t=$s"; else echo "w$i ERR t=$s $( cut -c1-80 @DD@ )"; fi; if [ $(( i % 10 )) -eq 0 ]; then g=$( dd if=@DEV@ bs=512 count=1 $ro 2> /dev/null | head -n 1 | cut -d"|" -f5 ); if [ "$g" = "@R0@" ]; then echo "r0 ok t=$s"; else echo "r0 ERR t=$s got=$g"; fi; fi; h=$hh; i=$(( i + 1 )); sleep @INT@; done; echo writer-exit'

ksan-trio-writer-cmd() {
    local cmd=${_ksan_trio_writer_tmpl//@DEV@/$1}
    cmd=${cmd//@WM@/$2}
    cmd=${cmd//@RM@/$3}
    cmd=${cmd/@STOP@/$4}
    cmd=${cmd//@R0@/$5}
    cmd=${cmd//@HC@/$6}
    cmd=${cmd//@DD@/$7}
    cmd=${cmd//@INT@/${8:-1}}
    cmd=${cmd//@P1@/${_ksan_trio_payload_e1//<expr>/i}}
    cmd=${cmd/@P2@/${_ksan_trio_payload_e2//<expr>/i}}
    cmd=${cmd//@P3@/${_ksan_trio_payload_e3//<expr>/i}}
    printf '%s\n' "${cmd}"
}

# Usage: ksan-trio-scrub-cmd <device> <last-stable-seq> <r0hash> <token> \
#            <hash-cmd> [read-mode-file]
# Full-ledger scrubber: verifies records 0..<n> (inclusive) — tag, slot
# position vs seq field ("lückenfrei"), numeric utc, payload recomputed
# from the slot index, and the chain hash; record 0 additionally against
# the Round-0 token and the captured hash. Prints "SCRUB seq=<n> OK", or
# "SCRUB FAIL seq=<n> <reason>" with exit 1 on the first mismatch (so a
# stale tail can neither mask an earlier break nor be masked by one).
# shellcheck disable=SC2016  # $-expansions belong to the emitted guest shell script, not to this file
_ksan_trio_scrub_tmpl='ro=$( cat @RM@ 2> /dev/null ); prev=@GEN@; n=0; while [ $n -le @UPTO@ ]; do rec=$( dd if=@DEV@ bs=512 skip=$n count=1 $ro 2> /dev/null | head -n 1 ); tag=${rec%%|*}; rest=${rec#*|}; q=${rest%%|*}; rest=${rest#*|}; t=${rest%%|*}; rest=${rest#*|}; p=${rest%%|*}; g=${rest##*|}; if [ "$tag" != KTS1 ]; then echo "SCRUB FAIL seq=$n tag=${tag:-<empty>}"; exit 1; fi; case $q in ""|*[!0-9]*) echo "SCRUB FAIL seq=$n malformed"; exit 1;; esac; eq=$( printf %06d $n ); if [ "$q" != "$eq" ]; then echo "SCRUB FAIL seq=$n seq-field=$q order"; exit 1; fi; case $t in ""|*[!0-9]*) echo "SCRUB FAIL seq=$n utc=$t"; exit 1;; esac; if [ $n -eq 0 ]; then if [ "$p" != "R0-@TOKEN@" ]; then echo "SCRUB FAIL seq=0 token=$p"; exit 1; fi; if [ "$g" != "@R0@" ]; then echo "SCRUB FAIL seq=0 r0hash=$g"; exit 1; fi; else ep=$( printf "%012x%012x%012x" $(( @P1@ )) $(( @P2@ )) $(( @P3@ )) ); if [ "$p" != "$ep" ]; then echo "SCRUB FAIL seq=$n payload=$p expected=$ep"; exit 1; fi; fi; w=$( printf "KTS1|%s|%s|%s|%s" "$q" "$t" "$p" "$prev" | @HC@ ); w=${w%% *}; if [ "$g" != "$w" ]; then echo "SCRUB FAIL seq=$n chain=$g want=$w"; exit 1; fi; prev=$g; n=$(( n + 1 )); done; echo "SCRUB seq=@UPTO@ OK"'

ksan-trio-scrub-cmd() {
    local cmd=${_ksan_trio_scrub_tmpl//@DEV@/$1}
    cmd=${cmd//@UPTO@/$2}
    cmd=${cmd//@TOKEN@/$4}
    cmd=${cmd/@R0@/$3}
    cmd=${cmd//@HC@/$5}
    cmd=${cmd//@GEN@/"${KSAN_LEDGER_GENESIS}"}
    cmd=${cmd//@RM@/${6:-/dev/null}}
    cmd=${cmd//@P1@/${_ksan_trio_payload_e1//<expr>/n}}
    cmd=${cmd//@P2@/${_ksan_trio_payload_e2//<expr>/n}}
    cmd=${cmd/@P3@/${_ksan_trio_payload_e3//<expr>/n}}
    printf '%s\n' "${cmd}"
}

# ---------------------------------------------------------------------------
# Offline selftest (host only; unprivileged)
# ---------------------------------------------------------------------------

# Globals for the proofs (set by ksan-trio-ledger-selftest).
KSAN_ST_WORK=""
KSAN_ST_LOG=""
KSAN_ST_LEDGER=""

# Usage: _ksan_st_report <name> <ok|fail> <detail>
_ksan_st_report() {
    if [[ $2 == ok ]]; then
        printf 'PROOF %-26s PASS  %s\n' "$1" "$3" >> "${KSAN_ST_LOG}"
    else
        printf 'PROOF %-26s FAIL  %s\n' "$1" "$3" >> "${KSAN_ST_LOG}"
        return 1
    fi
}

# Usage: _ksan_st_scrub <shell> <ledger> <seq> <r0> <token> <hash-cmd>
# Happy-path scrub into the shared scrub.out, with up to three retries
# (1 s apart) for a run that failed on "tag=<empty>": on the CI runner
# kernel (7.0.0-1018-aws) a direct read of a freshly written slot can
# transiently return an empty block although the file provably holds
# the record (issue #191 - the failure report's own od of the same
# slot shows KTS1). The original single retry proved insufficient: on
# 2026-12-07 two consecutive runs (CI runs 47922252346, 47926662507)
# came back empty twice in a row, so the budget went to four attempts -
# and on 2026-12-08 (run 48110250208, both attempts) even that budget
# exhausted, showing the empties are persistent on such stacks rather
# than transient.  The functional read probe above is the actual cure
# (such hosts now scrub buffered); the budget stays as insurance for
# genuinely transient variants.
# Injected corruption is permanent state - a hole, a flip or a replay
# fails identically when re-read - so tolerating exactly the empty-tag
# symptom cannot weaken the negative proofs; only the environment race
# can turn a later attempt green.
_ksan_st_scrub() {
    local sh=$1 ledger=$2 seq=$3 r0=$4 token=$5 hc=$6 attempt rc
    for attempt in 1 2 3 4; do
        ${sh} -c "$( ksan-trio-scrub-cmd "${ledger}" "${seq}" "${r0}" "${token}" "${hc}" "${KSAN_ST_WORK}/rmode" )" \
            > "${KSAN_ST_WORK}/scrub.out" 2>&1
        rc=$?
        if (( rc == 0 )); then
            return 0
        fi
        if (( attempt < 4 )) &&
            grep -q 'tag=<empty>' "${KSAN_ST_WORK}/scrub.out" 2> /dev/null; then
            sleep 1
            continue
        fi
        return "${rc}"
    done
}

# Usage: _ksan_st_proofs <shell> <hash-cmd> <tag>
# Runs the full proof set with the given shell/hash-command pair against
# the mounted ledger device: the exact emitted strings the guest executes.
_ksan_st_proofs() {
    local sh=$1 hc=$2 tag=$3
    local ledger="${KSAN_ST_LEDGER}"
    local token utc r0 seq wpid

    fresh() { # reset ledger + guard, new run token; echoes nothing
        : > "${ledger}"
        rm -f "${KSAN_ST_WORK}/w.stop"
    }

    # -- happy path: R0 + writer + complete scrub -------------------------
    fresh
    token="$( ksan-trio-gen-token )"
    utc="$( date +%s )"
    r0="$( ${sh} -c "$( ksan-trio-r0-cmd "${ledger}" "${utc}" "${token}" "conv=fsync" "${hc}" "${KSAN_ST_WORK}/dd.err" )" | grep -o 'R0HASH=[0-9a-f]*' )"
    r0=${r0#R0HASH=}
    [[ "${r0}" =~ ^[0-9a-f]{64}$ ]] ||
        { _ksan_st_report "round0-written[${tag}]" fail "no hash echoed" || return 1; return 1; }
    # The echoed hash is computed from the printf string, not read back: a
    # dd whose pipe delivered nothing still exits 0 ("0+0 records"), so
    # demand that the bytes are actually on disk before calling this pass.
    if (( $( wc -c < "${ledger}" ) < 512 )); then
        _ksan_st_report "round0-written[${tag}]" fail "echoed hash but ledger is $( wc -c < "${ledger}" ) bytes (write lost); dderr=$( tail -c 160 "${KSAN_ST_WORK}/dd.err" 2> /dev/null | tr '\n' ';' )" || return 1
        return 1
    fi
    _ksan_st_report "round0-written[${tag}]" ok "token=${token} r0=${r0:0:16}..." || return 1

    # The launch redirect only truncates inside the forked child, so the
    # stale previous-round log (which contains w7!) must be removed first:
    # otherwise the poll below can exit before the writer even started
    # and touch the guard file into its very first iteration check.
    rm -f "${KSAN_ST_WORK}/writer.log"
    ${sh} -c "$( ksan-trio-writer-cmd "${ledger}" "${KSAN_ST_WORK}/wmode" "${KSAN_ST_WORK}/rmode" "${KSAN_ST_WORK}/w.stop" "${r0}" "${hc}" "${KSAN_ST_WORK}/dd.err" "0.1" )" > "${KSAN_ST_WORK}/writer.log" 2>&1 &
    wpid=$!
    # Poll for w7, NOT w6 (issue #414): the guard-file handshake stops the
    # writer on its NEXT iteration check, and the writer sleeps only 0.1 s
    # between records while this poller ticks every ~0.25 s — a tick that
    # lands inside the sleep window right after the waited-for record stops
    # the writer at exactly that seq.  Every negative proof below injects
    # into a slot and then scrubs the range 0..seq, so the waited-for
    # record must be the DEEPEST injected slot (7 = replay-slot7): waiting
    # for w6 made replay-slot7 a scheduler-phase lottery.  Both CI failures
    # of 2026-12-14 (run 49355130676, attempts 2 and 3) logged exactly
    # "happy-scrub-ok ... 6 chained records" immediately before "replay-
    # slot7 FAIL — scrubber passed the corrupted ledger": slot 7 held the
    # replay but sat outside the scrubbed range, so the scrubber was right
    # to pass and the harness was wrong.  Replaying into a slot beyond the
    # append point is correct-by-design territory the scrubber never
    # claims, so demanding seq >= 7 keeps the proof honest instead of
    # accidentally testing the gap past the end.
    local n=0
    while (( n < 80 )) && ! grep -q '^w7 ok' "${KSAN_ST_WORK}/writer.log" 2> /dev/null; do sleep 0.25; : $(( n++ )); done
    touch "${KSAN_ST_WORK}/w.stop"
    wait "${wpid}" 2> /dev/null || true
    seq="$( grep '^w[0-9]' "${KSAN_ST_WORK}/writer.log" | tail -n 1 | cut -d' ' -f1 )"
    seq=${seq#w}
    if grep -q '^w7 ok' "${KSAN_ST_WORK}/writer.log" && [[ "${seq}" =~ ^[0-9]+$ ]] && (( seq >= 7 )) &&
        ! grep -q ' ERR ' "${KSAN_ST_WORK}/writer.log" &&
        _ksan_st_scrub "${sh}" "${ledger}" "${seq}" "${r0}" "${token}" "${hc}" &&
        grep -q "SCRUB seq=${seq} OK" "${KSAN_ST_WORK}/scrub.out"; then
        _ksan_st_report "happy-scrub-ok[${tag}]" ok "${seq} chained records verify, no ERR lines; writer saw $( grep -c '^r0 ok' "${KSAN_ST_WORK}/writer.log" ) early-block checks" || return 1
    else
        # slot0/dderr/printfbytes: locate the loss - a zeroed slot with an
        # empty dd stderr plus a wrong printf width (the probe must emit
        # 410 bytes: A + newline + 408 spaces) names the shell's builtin,
        # not the filesystem.
        _ksan_st_report "happy-scrub-ok[${tag}]" fail "writer: $( tail -n 2 "${KSAN_ST_WORK}/writer.log" | tr '\n' ';' ) scrub: $( cat "${KSAN_ST_WORK}/scrub.out" 2> /dev/null ) slot0=$( od -An -tx1 -N 24 "${ledger}" 2> /dev/null | tr -s ' \n' ' ' ) dderr=$( tail -c 160 "${KSAN_ST_WORK}/dd.err" 2> /dev/null | tr '\n' ';' ) printfbytes=$( ${sh} -c 'printf "%s\n%408s" A "" | wc -c' 2>&1 )" || return 1
        return 1
    fi
    cp "${ledger}" "${ledger}.good"

    # inject <label> <expect-seq> <dd args...>: restore the clean copy,
    # corrupt one slot, demand "SCRUB FAIL seq=<expect>" at exactly that
    # record.  The scrub verifies 0..seq, so the injected slot must be
    # inside that range; the guard below makes the #414 assumption explicit
    # — a future injection targeting a slot past the writer's stop point
    # must fail LOUD here, never silently "pass" the corrupted ledger.
    inject() {
        local label=$1 expect=$2
        shift 2
        if (( expect > seq )); then
            _ksan_st_report "${label}[${tag}]" fail "writer stopped at seq=${seq}, injection targets slot ${expect} outside the scrubbed range" || return 1
            return 1
        fi
        cp "${ledger}.good" "${ledger}"
        dd "$@" 2> /dev/null
        # flush restore+corruption: on a stack whose direct reads miss
        # dirty page-cache data (#191), an unsynced injection could make
        # the scrubber read the pre-injection state - the sync keeps the
        # demanded FAIL about the injected record, not the cache.
        sync
        if ${sh} -c "$( ksan-trio-scrub-cmd "${ledger}" "${seq}" "${r0}" "${token}" "${hc}" "${KSAN_ST_WORK}/rmode" )" > "${KSAN_ST_WORK}/scrub.out" 2>&1; then
            _ksan_st_report "${label}[${tag}]" fail "scrubber passed the corrupted ledger" || return 1
        elif grep -q "SCRUB FAIL seq=${expect} " "${KSAN_ST_WORK}/scrub.out"; then
            _ksan_st_report "${label}[${tag}]" ok "$( cat "${KSAN_ST_WORK}/scrub.out" )" || return 1
        else
            _ksan_st_report "${label}[${tag}]" fail "wrong report: $( cat "${KSAN_ST_WORK}/scrub.out" )" || return 1
            return 1
        fi
        cp "${ledger}.good" "${ledger}"
    }

    # payload field occupies slot bytes 23..58; flip one byte of record 3
    inject bitflip-payload 3 of="${ledger}" bs=1 seek=$(( 3 * 512 + 30 )) count=1 conv=notrunc <<< $'\001' || return 1
    # intact earlier record replayed at a wrong slot (stale read shape)
    inject replay-slot7 7 of="${ledger}" if="${ledger}.good" bs=512 skip=2 seek=7 count=1 conv=notrunc || return 1
    # lost write: zeroed hole at record 5 must not be skippable
    inject hole5 5 of="${ledger}" bs=512 seek=5 count=1 conv=notrunc if=/dev/zero || return 1

    # -- in-flight stale detection: zero the round-0 block under the
    # running writer; its early-block check must log "r0 ERR" while
    # writes continue, and the next scrub must FAIL at seq 0.
    fresh
    token="$( ksan-trio-gen-token )"
    utc="$( date +%s )"
    r0="$( ${sh} -c "$( ksan-trio-r0-cmd "${ledger}" "${utc}" "${token}" "conv=fsync" "${hc}" "${KSAN_ST_WORK}/dd.err" )" | grep -o 'R0HASH=[0-9a-f]*' )"
    r0=${r0#R0HASH=}
    rm -f "${KSAN_ST_WORK}/writer2.log"
    ${sh} -c "$( ksan-trio-writer-cmd "${ledger}" "${KSAN_ST_WORK}/wmode" "${KSAN_ST_WORK}/rmode" "${KSAN_ST_WORK}/w.stop" "${r0}" "${hc}" "${KSAN_ST_WORK}/dd.err" "0.1" )" > "${KSAN_ST_WORK}/writer2.log" 2>&1 &
    wpid=$!
    sleep 1.5
    dd if=/dev/zero of="${ledger}" bs=512 seek=0 count=1 conv=notrunc 2> /dev/null
    sync
    sleep 2.5
    touch "${KSAN_ST_WORK}/w.stop"
    wait "${wpid}" 2> /dev/null || true
    if grep -q '^r0 ERR' "${KSAN_ST_WORK}/writer2.log" && grep -q '^w2[0-9] ok' "${KSAN_ST_WORK}/writer2.log"; then
        _ksan_st_report "inflight-r0-err[${tag}]" ok "$( grep -m1 '^r0 ERR' "${KSAN_ST_WORK}/writer2.log" )" || return 1
    else
        _ksan_st_report "inflight-r0-err[${tag}]" fail "writer log tail: $( tail -n 3 "${KSAN_ST_WORK}/writer2.log" | tr '\n' ';' )" || return 1
    fi
    if ${sh} -c "$( ksan-trio-scrub-cmd "${ledger}" 20 "${r0}" "${token}" "${hc}" "${KSAN_ST_WORK}/rmode" )" > "${KSAN_ST_WORK}/scrub.out" 2>&1; then
        _ksan_st_report "zeroed-r0-scrub[${tag}]" fail "scrubber passed a zeroed round-0" || return 1
    elif grep -q 'SCRUB FAIL seq=0 ' "${KSAN_ST_WORK}/scrub.out"; then
        _ksan_st_report "zeroed-r0-scrub[${tag}]" ok "$( cat "${KSAN_ST_WORK}/scrub.out" )" || return 1
    else
        _ksan_st_report "zeroed-r0-scrub[${tag}]" fail "wrong report: $( cat "${KSAN_ST_WORK}/scrub.out" )" || return 1
    fi
    return 0
}

# Usage: _ksan_st_fsck_proof
# Offline proof of the FINAL hardening step of the VM test: e2fsck -fn on
# the detached volume device must pass on a clean filesystem and must
# REPORT (not repair, -n) an injected corruption. Runs against an ext4
# image file built here — e2fsck takes image files as-is, which keeps
# the proof unprivileged.
_ksan_st_fsck_proof() {
    local img="${KSAN_ST_WORK}/fsck.img" rc
    truncate -s 32M "${img}"
    if ! mkfs.ext4 -q -F "${img}" >> "${KSAN_ST_LOG}" 2>&1; then
        printf 'PROOF %-26s FAIL  mkfs.ext4 on image file\n' "fsck-clean-r0" >> "${KSAN_ST_LOG}"
        return 1
    fi
    e2fsck -fn "${img}" >> "${KSAN_ST_LOG}" 2>&1; rc=$?
    if (( rc == 0 )); then
        printf 'PROOF %-26s PASS  e2fsck -fn exit 0 on clean 32M ext4 image\n' "fsck-clean-r0" >> "${KSAN_ST_LOG}"
    else
        printf 'PROOF %-26s FAIL  e2fsck -fn exit %d on clean image\n' "fsck-clean-r0" "${rc}" >> "${KSAN_ST_LOG}"
        return 1
    fi
    # corrupt one group descriptor of group 0 (offset 4096 + 8): with the
    # default metadata_csum feature this must surface as corruption
    printf '\xde\xad' | dd of="${img}" bs=1 seek=4104 count=2 conv=notrunc 2> /dev/null
    e2fsck -fn "${img}" > "${KSAN_ST_WORK}/fsck-flip.out" 2>&1; rc=$?
    if (( ( rc & 4 ) != 0 )) && grep -qiE 'corrupt|invalid|inconsistent|illegal|error' "${KSAN_ST_WORK}/fsck-flip.out"; then
        printf 'PROOF %-26s PASS  e2fsck -fn exit %d + "%s" after injected flip\n' \
            "fsck-detects-flip" "${rc}" "$( grep -m1 -iE 'corrupt|invalid|inconsistent|illegal|error' "${KSAN_ST_WORK}/fsck-flip.out" )" >> "${KSAN_ST_LOG}"
    else
        printf 'PROOF %-26s FAIL  rc=%d out=%s\n' "fsck-detects-flip" "${rc}" \
            "$( head -n 3 "${KSAN_ST_WORK}/fsck-flip.out" | tr '\n' ';' )" >> "${KSAN_ST_LOG}"
        return 1
    fi
}

# Usage: ksan-trio-ledger-selftest [work-dir] [log-file]
ksan-trio-ledger-selftest() {
    local work=${1:-/tmp/opencode/trio-selftest}
    KSAN_ST_WORK="${work}"
    KSAN_ST_LOG=${2:-/tmp/opencode/trio-ledger-selftest.log}
    local shells=("sh") hashcmds=(sha256sum)
    local sh hc proofs_ok=1

    rm -rf "${work}"
    mkdir -p "${work}" || return 1
    : > "${KSAN_ST_LOG}" || return 1

    command -v busybox > /dev/null 2>&1 && shells=("busybox sh" "sh")

    {
        echo "=== vm-trio ledger selftest $( date -Is ) on $( uname -sr ) ==="
        echo "guest-shell candidates: ${shells[*]}; hash cmd: ${hashcmds[*]}"
    } >> "${KSAN_ST_LOG}"

    # Device under test: a raw 64M image file, the exact virtual-disk
    # shape of the VM test.  An earlier variant preferred mounting the
    # image ext4-on-loop when the host allowed it; hosted runners proved
    # that shape unreliable: with the loop mount live, an O_DIRECT read
    # through the loop device returned empty bytes for a block whose
    # buffered write had fsynced and whose bytes od read back correctly
    # (nested page-cache artifact of that runner's kernel stack).  The
    # ledger assertions are byte-offset dd semantics - identical on the
    # raw file, which is also what the guests drive - and the journaled-
    # FS integrity claim is covered by the e2fsck proof below and by the
    # live VM tests, so no privileged mount is needed here at all.
    truncate -s 64M "${work}/disk.img"
    KSAN_ST_LEDGER="${work}/disk.img"
    echo "backing: raw 64M image file (VM-canonical offset semantics)" >> "${KSAN_ST_LOG}"

    # dd flag probe for THIS platform, in the exact shape the writer uses
    # (printf-piped dd; guest-side the same probe runs per VM).
    # Both probes are FUNCTIONAL: not "does O_DIRECT open?" but "does a
    # read after a write return the bytes?".  Issue #191 proved the
    # mechanical read probe insufficient twice over: on runner kernel
    # 7.0.0-1018-aws it passed while direct reads of freshly written
    # slots returned empty bytes - deterministically enough to exhaust
    # the scrub retry budget in two consecutive attempts on 2026-12-08
    # (run 48110250208), while od through the page cache always read the
    # records back.  The read probe writes its marker exactly the way
    # Round-0 is written (buffered + fsync, the observed failure shape);
    # the write probe demands the direct write be visible to a plain
    # read (the scrubber's fallback).  A broken stack falls back to
    # buffered mode and every ledger assertion still holds - byte-offset
    # dd semantics are mode-independent, and the guests' own
    # direct-vs-fsync choice is probed per-VM against the real device
    # (vm-migration-trio-integrity.sh), untouched by this harness.
    if printf probe | dd of="${KSAN_ST_LEDGER}" bs=512 count=1 seek=64 conv=notrunc oflag=direct 2> /dev/null &&
        [ "$( dd if="${KSAN_ST_LEDGER}" bs=512 count=1 skip=64 2> /dev/null | head -c 5 )" = probe ]; then
        printf 'oflag=direct' > "${work}/wmode"
    else
        printf 'conv=fsync' > "${work}/wmode"
    fi
    if printf 'KTS1|PROBE' | dd of="${KSAN_ST_LEDGER}" bs=512 count=1 seek=65 conv=notrunc,fsync 2> /dev/null &&
        [ "$( dd if="${KSAN_ST_LEDGER}" bs=512 count=1 skip=65 iflag=direct 2> /dev/null | head -c 10 )" = 'KTS1|PROBE' ]; then
        printf 'iflag=direct' > "${work}/rmode"
    else
        : > "${work}/rmode"
    fi
    printf 'local dd modes: write=%s read=%s\n' \
        "$( cat "${work}/wmode" )" "$( cat "${work}/rmode" )" >> "${KSAN_ST_LOG}"
    : > "${KSAN_ST_LEDGER}"

    for sh in "${shells[@]}"; do
        for hc in "${hashcmds[@]}"; do
            printf '\n--- proofs: shell="%s" hash="%s" ---\n' "${sh}" "${hc}" >> "${KSAN_ST_LOG}"
            _ksan_st_proofs "${sh}" "${hc}" "${sh}+${hc##*/}" || proofs_ok=0
        done
    done

    # Final hardening proof (host-side e2fsck of the detached volume):
    # clean run + injected-corruption detection.
    _ksan_st_fsck_proof || proofs_ok=0

    if (( proofs_ok )); then
        echo "SELFTEST PASS ($( date -Is ))" >> "${KSAN_ST_LOG}"
        return 0
    fi
    echo "SELFTEST FAIL ($( date -Is ))" >> "${KSAN_ST_LOG}"
    return 1
}

export -f ksan-trio-gen-token ksan-trio-r0-cmd ksan-trio-writer-cmd ksan-trio-scrub-cmd

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    case "${1:-selftest}" in
    selftest) ksan-trio-ledger-selftest "${2:-}" "${3:-}" ;;
    *) echo "usage: $0 selftest [work-dir] [log-file]" >&2; exit 2 ;;
    esac
fi
