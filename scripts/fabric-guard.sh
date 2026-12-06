#!/usr/bin/env bash
# fabric-guard: assert the shape of the shared fabric module (#757, ADR-0107).
#
# fabric/ is a nested Go module, github.com/rarebit-one/heyarr-core/fabric,
# holding what heyarr and Mnemosyne genuinely share. It is only worth having if
# a second repository can import it as it stands, so this script checks the
# properties that make that true and that no single diff would show breaking:
#
#   - fabric/go.mod requires nothing of heyarr-core or mnemosyne-core (the
#     module graph would be circular) and carries no replace directive (a
#     replace is ignored when another module imports fabric, so fabric would
#     build here and nowhere else);
#   - no fabric source file imports heyarr-core outside fabric/ (the module
#     system refuses that build, and fabric/.golangci.yml's depguard refuses
#     the import; this is the same rule without needing either to run);
#   - the root go.mod requires fabric and replaces it with ./fabric, so heyarr
#     is always built against the fabric in the same commit, never a
#     published one that may differ;
#   - fabric/LICENSE and fabric/COPYRIGHT are the root's, byte for byte: a
#     module is published as its own directory, so the licence must travel
#     with it, unchanged (AGPL-3.0).
#
# `scripts/fabric-guard.sh --self-test` proves each of those can fire, by
# running the guard against mutated copies and failing unless every one is
# refused.
set -euo pipefail
cd "$(dirname "$0")/.."

root=${FABRIC_GUARD_ROOT:-.}
fabric=${FABRIC_GUARD_FABRIC:-fabric}
root_module=github.com/rarebit-one/heyarr-core
fabric_module=$root_module/fabric

if [[ "${1:-}" == "--self-test" ]]; then
	scratch=$(mktemp -d)
	trap 'rm -rf "$scratch"' EXIT
	# fixture NAME: a scratch copy of the files the guard reads, at $scratch/NAME.
	fixture() {
		local dir=$scratch/$1
		mkdir -p "$dir/fabric/storagefabric/chunking"
		cp go.mod LICENSE COPYRIGHT "$dir/"
		cp fabric/go.mod fabric/LICENSE fabric/COPYRIGHT "$dir/fabric/"
		cp fabric/storagefabric/chunking/*.go "$dir/fabric/storagefabric/chunking/"
		echo "$dir"
	}
	expect_refused() { # expect_refused NAME COMMAND...: COMMAND mutates $dir
		local name=$1 dir
		shift
		dir=$(fixture "$name")
		(cd "$dir" && "$@")
		if FABRIC_GUARD_ROOT="$dir" FABRIC_GUARD_FABRIC="$dir/fabric" "$0" >/dev/null 2>&1; then
			echo "fabric-guard self-test: '$name' was accepted; the guard cannot see it" >&2
			exit 1
		fi
		echo "fabric-guard self-test: refused $name"
	}
	# An unmutated fixture must pass, or every refusal below proves nothing.
	dir=$(fixture baseline)
	if ! FABRIC_GUARD_ROOT="$dir" FABRIC_GUARD_FABRIC="$dir/fabric" "$0" >/dev/null; then
		echo "fabric-guard self-test: the unmutated fixture was refused" >&2
		exit 1
	fi
	expect_refused fabric-requires-root \
		go mod edit -modfile=fabric/go.mod -require="$root_module@v0.0.0-00010101000000-000000000000"
	expect_refused fabric-requires-mnemosyne \
		go mod edit -modfile=fabric/go.mod -require=github.com/rarebit-one/mnemosyne-core@v0.1.0
	expect_refused fabric-has-replace \
		go mod edit -modfile=fabric/go.mod -replace=golang.org/x/sys=../sys
	expect_refused fabric-imports-internal \
		sh -c 'printf "package chunking\n\nimport _ \"%s/internal/events\"\n" "$0" >fabric/storagefabric/chunking/leak.go' "$root_module"
	expect_refused root-drops-replace \
		go mod edit -dropreplace="$fabric_module"
	expect_refused root-replaces-elsewhere \
		go mod edit -replace="$fabric_module=../fabric"
	expect_refused root-drops-require \
		sh -c 'go mod edit -dropreplace="$0" && go mod edit -droprequire="$0"' "$fabric_module"
	expect_refused licence-drifts \
		sh -c 'echo "an edit" >>fabric/LICENSE'
	expect_refused copyright-drifts \
		sh -c 'echo "an edit" >>fabric/COPYRIGHT'
	"$0"
	exit 0
fi

fail=0
problem() { echo "fabric-guard: $*" >&2; fail=1; }

# fabric/go.mod: the right path, no service required, nothing replaced.
fabric_mod=$(go mod edit -json "$fabric/go.mod")
[[ $(jq -r .Module.Path <<<"$fabric_mod") == "$fabric_module" ]] ||
	problem "$fabric/go.mod declares $(jq -r .Module.Path <<<"$fabric_mod"), want $fabric_module"
while read -r req; do
	[[ -z "$req" ]] && continue
	case "$req" in
	"$root_module" | "$root_module"/* | github.com/rarebit-one/mnemosyne-core | github.com/rarebit-one/mnemosyne-core/*)
		problem "$fabric/go.mod requires $req; the fabric is shared and may depend on neither service" ;;
	esac
done < <(jq -r '.Require // [] | .[].Path' <<<"$fabric_mod")
if [[ $(jq '.Replace // [] | length' <<<"$fabric_mod") != 0 ]]; then
	problem "$fabric/go.mod has a replace directive; another module importing fabric ignores it, so fabric would build only here"
fi

# Fabric sources: no import of heyarr-core outside fabric/.
while IFS= read -r hit; do
	problem "a fabric source imports heyarr-core outside fabric/: $hit"
done < <(grep -rnE --include='*.go' "\"$root_module/" "$fabric" | grep -vE "\"$fabric_module(/|\")" || true)

# Root go.mod: requires fabric, built from ./fabric.
root_mod=$(go mod edit -json "$root/go.mod")
jq -e --arg m "$fabric_module" '.Require // [] | any(.Path == $m)' <<<"$root_mod" >/dev/null ||
	problem "$root/go.mod does not require $fabric_module"
replace=$(jq -r --arg m "$fabric_module" '.Replace // [] | map(select(.Old.Path == $m)) | first | .New.Path // empty' <<<"$root_mod")
[[ "$replace" == ./fabric ]] ||
	problem "$root/go.mod must replace $fabric_module with ./fabric (got '${replace:-no replace}'), so heyarr builds against the fabric in the same commit"

# The licence travels with the module, unchanged.
for f in LICENSE COPYRIGHT; do
	cmp -s "$root/$f" "$fabric/$f" || problem "$fabric/$f differs from $root/$f; the module carries the repository's licence unchanged"
done

if ((fail)); then
	exit 1
fi
echo "fabric-guard: ok ($fabric_module: no service dependency, no replace, built from ./fabric, licence intact)"
