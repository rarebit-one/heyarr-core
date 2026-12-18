# Input is the complete go list output from both modules. A package keeps
# its round-robin slot except for the named suites. Keep the four longest
# separate even when adding a package shifts line numbers.
BEGIN {
    if (n !~ /^[1-9][0-9]*$/ || idx !~ /^(0|[1-9][0-9]*)$/ || idx + 0 >= n + 0)
        exit 2
    prefix = "github.com/rarebit-one/heyarr-core/internal/"
    heavy[prefix "persistence/sqlite"] = 0
    heavy[prefix "api/resources"] = 1
    heavy[prefix "cli"] = 2
    heavy[prefix "app/heyarr/mediaworker"] = 3
}
{
    lane = ($0 in heavy) ? heavy[$0] % n : NR % n
    # Keep the two persistence suites apart. Catalog was the next
    # longest suite on the sqlite runner in both trial runs.
    if ($0 == prefix "persistence/catalog")
        lane = 3 % n
    if (lane != idx)
        next
    # Start long suites first. A late sqlite start can leave the other
    # go test workers idle while the last package finishes.
    if ($0 in heavy)
        print
    else
        rest[++count] = $0
}
END {
    for (i = 1; i <= count; i++)
        print rest[i]
}
