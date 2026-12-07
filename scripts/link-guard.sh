#!/usr/bin/env bash
# link-guard: assert what each binary links (#757, ADR-0107).
#
# heyarr and Mnemosyne share one module and one internal/ tree until their
# repositories split (#757 2c/2d). What keeps the split honest in the meantime
# is that each binary links only its own service: cmd/heyarr nothing of
# Mnemosyne's, cmd/mnemosyne nothing of heyarr's media stack. A review cannot
# see that — the import that breaks it is usually three packages away from the
# diff — so this script asks the build. `go list -deps` is the set of packages
# the linker is handed for each binary, and scripts/link-guard.list says which
# packages are one binary's alone.
#
# It fails when:
#   - a package one binary must not link is linked by it, and is not
#     allowlisted (a new leak);
#   - an allowlisted package is no longer linked (the follow-up landed: delete
#     the entry, so the guard tightens with it);
#   - a package only one binary links is not classified as that binary's
#     (a new package: say whose it is);
#   - a classified package no longer exists, or a line is malformed.
#
# `scripts/link-guard.sh --self-test` proves each of those can fire: it runs
# the guard against mutated copies of the list and fails unless every one is
# refused (a guard that cannot fail reads as coverage and is none).
set -euo pipefail
cd "$(dirname "$0")/.."

module=$(go list -m)
list=${LINK_GUARD_LIST:-scripts/link-guard.list}

if [[ "${1:-}" == "--self-test" ]]; then
	scratch=$(mktemp -d)
	trap 'rm -rf "$scratch"' EXIT
	expect_refused() { # expect_refused NAME SED-SCRIPT
		local name=$1 mutated="$scratch/$1.list"
		sed -e "$2" scripts/link-guard.list >"$mutated"
		if cmp -s scripts/link-guard.list "$mutated"; then
			echo "link-guard self-test: '$name' changed nothing — the mutation no longer matches the list" >&2
			exit 1
		fi
		if LINK_GUARD_LIST="$mutated" "$0" >/dev/null 2>&1; then
			echo "link-guard self-test: '$name' was accepted; the guard cannot see it" >&2
			exit 1
		fi
		echo "link-guard self-test: refused $name"
	}
	# A package Mnemosyne links, classified media and not allowlisted: a leak.
	# Mnemosyne has no allow entries left (#959), so classify one it links.
	expect_refused leak-into-mnemosyne '$a\
media internal/events'
	# A personal package heyarr links, not allowlisted: a leak. heyarr has no
	# allow entries left (#957, #958), so classify one it links as personal.
	expect_refused leak-into-heyarr '$a\
personal internal/personalstate/custody'
	# An allow entry for a package the binary does not link: stale.
	expect_refused stale-allow '$a\
allow-mnemosyne internal/api/mcp'
	# A package only heyarr links, unclassified.
	expect_refused unclassified '/^media internal\/indexers$/d'
	# A classified package that does not exist.
	expect_refused missing-package '$a\
personal internal/no/such/package'
	"$0"
	exit 0
fi

deps() {
	go list -deps "./cmd/$1" | sed -n "s|^${module}/||p" | grep '^internal/' | sort -u
}
heyarr=$(deps heyarr)
mnemosyne=$(deps mnemosyne)

# matches PATTERN PKG: a pattern is a package path, or path/... for the
# package and everything under it.
matches() {
	case "$1" in
	*/...) [[ "$2" == "${1%/...}" || "$2" == "${1%/...}/"* ]] ;;
	*) [[ "$2" == "$1" ]] ;;
	esac
}
linked() { # linked PATTERN SET -> the packages of SET the pattern matches
	local pat=$1 pkg
	while read -r pkg; do
		[[ -n "$pkg" ]] && matches "$pat" "$pkg" && echo "$pkg"
	done <<<"$2"
	return 0
}

declare -a media=() personal=() allow_heyarr=() allow_mnemosyne=()
fail=0
problem() { echo "link-guard: $*" >&2; fail=1; }

lineno=0
while IFS= read -r line || [[ -n "$line" ]]; do
	lineno=$((lineno + 1))
	line=${line%%#*}
	read -r kind pkg rest <<<"$line" || true
	[[ -z "${kind:-}" ]] && continue
	if [[ -z "${pkg:-}" || -n "${rest:-}" ]]; then
		problem "$list:$lineno: want '<kind> <package>', got: $line"
		continue
	fi
	case "$kind" in
	media) media+=("$pkg") ;;
	personal) personal+=("$pkg") ;;
	allow-heyarr) allow_heyarr+=("$pkg") ;;
	allow-mnemosyne) allow_mnemosyne+=("$pkg") ;;
	*) problem "$list:$lineno: unknown kind '$kind'" ;;
	esac
done <"$list"

in_list() { # in_list PKG PATTERN... -> whether any pattern matches
	local pkg=$1 pat
	shift
	for pat in "$@"; do matches "$pat" "$pkg" && return 0; done
	return 1
}

# check BINARY FORBIDDEN_KIND SET ALLOW...: every package of the other
# binary's that SET links must be allowlisted.
check() {
	local bin=$1 other=$2 set=$3
	shift 3
	local -a forbidden allow
	# An allowlist can be empty (heyarr's is, since #958); the ${a[@]+...}
	# form keeps `set -u` quiet about that on bash 3.2.
	eval "forbidden=(\"\${${other}[@]}\")"
	eval "allow=(\${allow_${bin}[@]+\"\${allow_${bin}[@]}\"})"
	local pat pkg
	for pat in "${forbidden[@]}"; do
		for pkg in $(linked "$pat" "$set"); do
			if ! in_list "$pkg" ${allow[@]+"${allow[@]}"}; then
				problem "cmd/$bin links $pkg, which is $other-only ($list). Find the import that pulls it in with: go list -deps -f '{{.ImportPath}}: {{join .Imports \" \"}}' ./cmd/$bin | grep $pkg"
			fi
		done
	done
	for pat in ${allow[@]+"${allow[@]}"}; do
		if [[ -z "$(linked "$pat" "$set")" ]]; then
			problem "allow-$bin $pat: cmd/$bin does not link it (any more) — delete the entry so the guard tightens"
		fi
		if ! in_list "$pat" "${forbidden[@]}"; then
			problem "allow-$bin $pat: not classified $other-only, so there is nothing to allow"
		fi
	done
}
check heyarr personal "$heyarr"
check mnemosyne media "$mnemosyne"

# Every package exactly one binary links is classified as that binary's, so a
# new one-sided package is a decision someone makes rather than a default.
while read -r pkg; do
	[[ -z "$pkg" ]] && continue
	in_list "$pkg" "${media[@]}" || problem "$pkg is linked by cmd/heyarr alone and is not classified: add 'media $pkg' to $list (or share it)"
done < <(comm -23 <(echo "$heyarr") <(echo "$mnemosyne"))
while read -r pkg; do
	[[ -z "$pkg" ]] && continue
	in_list "$pkg" "${personal[@]}" || problem "$pkg is linked by cmd/mnemosyne alone and is not classified: add 'personal $pkg' to $list (or share it)"
done < <(comm -13 <(echo "$heyarr") <(echo "$mnemosyne"))

# Every classified pattern names something that exists.
all=$(go list ./internal/... | sed -n "s|^${module}/||p")
for pat in "${media[@]}" "${personal[@]}"; do
	[[ -n "$(linked "$pat" "$all")" ]] || problem "$pat is classified in $list but no such package exists"
done

if [[ $fail -ne 0 ]]; then
	exit 1
fi
echo "link-guard: ok — cmd/heyarr links $(wc -l <<<"$heyarr") internal packages, cmd/mnemosyne $(wc -l <<<"$mnemosyne"); ${#allow_heyarr[@]} + ${#allow_mnemosyne[@]} allowlisted"
