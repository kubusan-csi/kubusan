#!/bin/bash
# SPDX-License-Identifier: Apache-2.0

# private definitions

# Usage: __elapsed
# Always emits a DOT decimal (integer printf only -- locale-safe).
__elapsed() {
    local delta
    delta=$(( $( date +%s%N ) - start_time ))
    printf '%d.%09d' $(( delta / 10**9 )) $(( delta % 10**9 ))
}

# The '%6.1f' conversions below take __elapsed's dot-decimal string, but
# bash parses float arguments per the active numeric locale: on a
# comma-decimal machine ("0.001..." invalid number) printf returns 1 and
# the stamp degrades to "0,0".  Under the runner's `set -o errexit` that
# turned every failure, cancel and release verdict into an abort with
# rc 1 -- the issue #562 verdict codes (78/80/130) and the crash-guard
# infra verdict (3) could never fire (issue #580).  Pin the locale of
# exactly these printf calls with LC_ALL (not LC_NUMERIC, which an
# exported LC_ALL -- the common desktop export -- would override).

# Usage: __big_log <color> <format> <args...>
__big_log() {
    local text term_cols sep_len
    text="$( printf "${@:2}" )"
    term_cols="$( tput cols 2> /dev/null )" || term_cols=80
    sep_len="$(( term_cols - ${#text} - 16 ))"
    LC_ALL=C printf "\033[%sm--- [%6.1f] %s " "$1" "$( __elapsed )" "${text}"
    printf '%*s\033[0m\n' "$(( sep_len < 0 ? 0 : sep_len ))" '' | tr ' ' -
}

# Usage: __log <color> <format> <args...>
__log() {
    # shellcheck disable=SC2059
    LC_ALL=C printf "\033[%sm--- [%6.1f] %s\033[0m\n" \
        "$1" "$( __elapsed )" "$( printf "${@:2}" )"
}

# Usage: __log_red <format> <args...>
__log_red() {
    __log 31 "$@"
}

# Usage: __log_green <format> <args...>
__log_green() {
    __log 32 "$@"
}

# Usage: __log_yellow <format> <args...>
__log_yellow() {
    __log 33 "$@"
}

# Usage: __log_cyan <format> <args...>
__log_cyan() {
    __log 36 "$@"
}

# Usage: __failure <format> <args...>
__failure() {
    __log_red "$@"

    if (( pause_on_failure )); then
        __shell 31 false
    fi
}

# Usage: __canceled <format> <args...>
__canceled() {
    __log_yellow "$@"

    if (( pause_on_failure )); then
        __shell 33 false
    fi
}
