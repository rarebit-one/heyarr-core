#!/usr/bin/env bash
# Exercise the workflow's partition without downloading Go dependencies.
set -euo pipefail
cd "$(dirname "$0")"
root=github.com/rarebit-one/heyarr-core
heavy=("$root/internal/persistence/sqlite" "$root/internal/api/resources"
       "$root/internal/cli" "$root/internal/app/heyarr/mediaworker")
shard() {
  awk -v n="$1" -v idx="$2" -f race-shard.awk
}
for count in 1 2 3 4 5 8; do
  for extra in 0 1 2 3; do
    packages=("$root" "$root/fabric/storagefabric/cas")
    for ((i=0; i<extra; i++)); do packages+=("$root/new$i"); done
    packages+=("$root/internal/persistence/catalog" "${heavy[@]}")
    input=$(printf '%s\n' "${packages[@]}")
    # Compare the multiset so omissions and duplicate assignments both fail.
    actual=$(for ((i=0; i<count; i++)); do shard "$count" "$i" <<<"$input"; done)
    diff -u <(sort <<<"$input") <(sort <<<"$actual")
  done
done
for i in 0 1 2 3; do
  result=$(printf '%s\n' "${heavy[@]}" | shard 4 "$i")
  [[ $result == "${heavy[i]}" ]]
  result=$(printf '%s\n' "$root"/{one,two,three,four} "${heavy[@]}" | shard 4 "$i")
  [[ ${result%%$'\n'*} == "${heavy[i]}" ]]
done
catalog=$root/internal/persistence/catalog
[[ $(shard 4 3 <<<"$catalog") == "$catalog" ]]
[[ -z $(shard 4 3 </dev/null) ]]
if shard 4 4 </dev/null || shard 0 0 </dev/null; then exit 1; fi
