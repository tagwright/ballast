#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
# Copyright (C) 2026 techgaud
#
# The license texts that go into the image, and the check that they are all there.
#
#   licenses.sh notice BINARY...       the license of Go and of every module linked into
#                                      the binaries, as `go version -m` lists them
#   licenses.sh module PATH VERSION    the license of one Go module
#   licenses.sh check DIR              DIR has the image's /usr/local/bin and
#                                      /usr/share/doc/ballast. Fails when a text is missing.
#
# The Dockerfile runs the first two, so the texts always match the binaries that ship.
# test/integration/run.sh runs the check on the built image. All three need Go, and the
# first two download the modules that are not in Go's module cache.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

fail() { echo "licenses: $*" >&2; exit 1; }

# modules BINARY... prints "path version" of each module linked in. For a replaced
# module that is the one that took its place.
modules() {
  local bin info
  for bin in "$@"; do
    info="$(go version -m "$bin")" || fail "cannot read the modules of $bin"
    awk -F '\t' '
      function flush() { if (mod != "") print mod; mod = "" }
      $2 == "dep" { flush(); mod = $3 " " $4; n++ }
      $2 == "=>"  { mod = $3 " " $4 }
      END { flush(); exit n == 0 }
    ' <<<"$info" || fail "$bin lists no modules"
  done | sort -u
}

# texts MODULE@VERSION... prints every license, notice and patent file of the modules,
# each under a line "==== path version, file".
texts() {
  local json list path version dir files file
  # In an empty folder, so that no go.mod has a say in it.
  json="$(cd "$(mktemp -d)" && go mod download -json "$@")" || fail "cannot download the modules: $json"
  list="$(awk -F '"' '
    /^\t"Path"/ { path = $4 } /^\t"Version"/ { version = $4 }
    /^\t"Dir"/ { print path "\t" version "\t" $4 }
  ' <<<"$json")"
  [ "$(wc -l <<<"$list")" -eq $# ] || fail "asked for $# modules and got: $list"
  while IFS=$'\t' read -r path version dir; do
    files="$(cd "$dir" && find . -type f ! -name '*.go' | sed 's#^\./##' |
      grep -iE '(^|/)(licen[cs]e|copying|notice|patents)([._-][^/]*)?$' | sort)" || files=
    grep -qiE '^(licen[cs]e|copying)([._-][^/]*)?$' <<<"$files" || fail "$path $version has no license file"
    while IFS= read -r file; do
      printf '\n==== %s %s, %s\n\n' "$path" "$version" "$file"
      cat "$dir/$file"
      echo
    done <<<"$files"
  done <<<"$list"
}

notice() {
  local list goroot file mods=()
  list="$(modules "$@")"
  mapfile -t mods < <(tr ' ' '@' <<<"$list")
  goroot="$(go env GOROOT)"
  echo "The programs in this image are written in Go. These are the licenses of the Go"
  echo "standard library and of the Go modules that are linked into them. The source of a"
  echo "module is what \"go mod download <path>@<version>\" fetches."
  for file in LICENSE PATENTS; do
    printf '\n==== Go, %s\n\n' "$file"
    cat "$goroot/$file"
  done
  texts "${mods[@]}"
}

check() {
  local doc="$1/usr/share/doc/ballast" restic list missing mod
  restic="$(sed -n 's/^ARG RESTIC_VERSION=//p' "$REPO_ROOT/Dockerfile" | head -n 1)"
  [ -n "$restic" ] || fail "no RESTIC_VERSION in the Dockerfile"
  [ -x "$1/usr/local/bin/ballast" ] && [ -x "$1/usr/local/bin/restic" ] || fail "ballast or restic is not in $1/usr/local/bin"
  cmp "$REPO_ROOT/LICENSE" "$doc/LICENSE" || fail "LICENSE is not ballast's license"
  has "$doc/LICENSE.restic" "github.com/restic/restic v$restic" "Redistribution and use in source and binary forms" ||
    fail "LICENSE.restic is not the license of restic $restic"
  has "$doc/NOTICE" "Go" "Redistribution and use in source and binary forms" || fail "NOTICE has no license of Go"
  list="$(modules "$1"/usr/local/bin/*)"
  missing=
  while IFS= read -r mod; do
    has "$doc/NOTICE" "$mod" "" || missing="$missing"$'\n'"  $mod"
  done <<<"$list"
  [ -z "$missing" ] || fail "NOTICE has no license of:$missing"
  echo "licenses: ballast, restic $restic, Go and $(wc -l <<<"$list") modules have theirs"
}

# has FILE NAME WORDS succeeds when FILE has a license of NAME that holds WORDS. A
# heading with next to nothing under it is not one.
has() {
  [ -f "$1" ] && awk -v name="==== $2, " -v words="$3" '
    /^==== / { in_it = index($0, name) == 1 && tolower(substr($0, length(name) + 1)) ~ /^(licen[cs]e|copying)([._-][^\/]*)?$/; next }
    in_it { size += length($0); if (words == "" || index($0, words)) found = 1 }
    END { exit !(found && size > 200) }
  ' "$1"
}

case "${1:-} $#" in
  "module 3") texts "$2@$3" ;;
  "check 2") check "$2" ;;
  "notice "[2-9]*) shift; notice "$@" ;;
  *) sed -n '7,12s/^# \{0,1\}//p' "$0" >&2; exit 2 ;;
esac
