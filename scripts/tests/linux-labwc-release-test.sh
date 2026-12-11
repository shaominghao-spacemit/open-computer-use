#!/usr/bin/env bash
# Exercise staging, refusal and rollback without touching installed programs.
set -euo pipefail
umask 077

root=$(mktemp -d /tmp/ocu-release-test.XXXXXXXX)
[[ "$root" == /tmp/ocu-release-test.* && -d "$root" && ! -L "$root" ]]
trap '[[ "$root" == /tmp/ocu-release-test.* && -d "$root" && ! -L "$root" ]] && rm -rf -- "$root"' EXIT
selector=$(realpath -- "$(dirname -- "${BASH_SOURCE[0]}")/../linux-labwc-select-release.py")

for name in baseline candidate; do
    mkdir -p -- "$root/releases/$name"
    cp -- /usr/bin/true "$root/releases/$name/labwc"
    cp -- /usr/bin/false "$root/releases/$name/open-computer-use"
done
labwc=$(sha256sum "$root/releases/baseline/labwc" | cut -d' ' -f1)
ocu=$(sha256sum "$root/releases/baseline/open-computer-use" | cut -d' ' -f1)

select_release() {
    python3 "$selector" --root "$root" --expect "$1" --release "$2" \
        --labwc-sha256 "$labwc" --ocu-sha256 "${3:-$ocu}"
}

must_refuse() {
    local message=$1
    shift
    local output
    if output=$(select_release "$@" 2>&1); then
        printf 'Unexpected selection: %s\n' "$output" >&2
        exit 1
    fi
    [[ "$output" == *"$message"* ]]
}

select_release none baseline
must_refuse 'expected current release' none candidate
must_refuse 'SHA-256 mismatch' baseline candidate "$labwc"
[[ $(readlink -- "$root/current") == releases/baseline ]]

ln -s -- baseline "$root/releases/alias"
must_refuse 'expected type' baseline alias
chmod g+w "$root/releases/candidate"
must_refuse 'not be writable by others' baseline candidate
chmod g-w "$root/releases/candidate"
select_release baseline candidate
select_release candidate baseline
[[ $(readlink -- "$root/current") == releases/baseline ]]
printf 'PASS: guarded release selection and rollback\n'
