package placementwire

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/peer/inventory"
)

func hashOf(first byte) string {
	return "blake3:" + strings.Repeat(string(first), 64)
}

// TestRangesPartitionTheHashSpace: every digest falls in exactly one range, so
// a cycle that walks Ranges() asks about every blob once.
func TestRangesPartitionTheHashSpace(t *testing.T) {
	t.Parallel()
	ranges := Ranges()
	if len(ranges) != 16 {
		t.Fatalf("len(Ranges()) = %d, want 16", len(ranges))
	}
	for _, c := range "0123456789abcdef" {
		h := hashOf(byte(c))
		n := 0
		for _, r := range ranges {
			if err := r.Validate(); err != nil {
				t.Fatalf("range %s: %v", r, err)
			}
			if r.Contains(h) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%s is in %d ranges, want exactly 1", h, n)
		}
	}
}

func TestRangeValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		r  Range
		ok bool
	}{
		{Range{Lo: "0", Hi: "1"}, true},
		{Range{Lo: "f"}, true},
		{Range{Lo: "", Hi: ""}, true},
		{Range{Lo: "1", Hi: "1"}, false},
		{Range{Lo: "2", Hi: "1"}, false},
		{Range{Lo: "A"}, false},
		{Range{Lo: "0", Hi: "g"}, false},
	} {
		if err := tc.r.Validate(); (err == nil) != tc.ok {
			t.Errorf("Range%+v.Validate() = %v, want ok=%v", tc.r, err, tc.ok)
		}
	}
}

func TestDigestIsOrderIndependentAndNamesTheEmptySet(t *testing.T) {
	t.Parallel()
	a := []Entry{{BlobHash: hashOf('a'), Size: 1}, {BlobHash: hashOf('b'), Size: 2}}
	b := []Entry{a[1], a[0]}
	if Digest(a) != Digest(b) {
		t.Fatal("the digest depends on order")
	}
	if Digest(nil) == "" || Digest(nil) == Digest(a) {
		t.Fatalf("the empty set's digest %q must be non-empty and distinct", Digest(nil))
	}
	c := []Entry{{BlobHash: hashOf('a'), Size: 1}, {BlobHash: hashOf('b'), Size: 3}}
	if Digest(a) == Digest(c) {
		t.Fatal("a size change does not change the digest")
	}
}

func TestAskValidateRefusesAClaimOutsideItsRange(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)
	ok := Ask{
		Range: Range{Lo: "a", Hi: "b"}, Digest: Digest(nil), ObservedAt: now, Claim: true,
		Held: []inventory.Entry{{BlobHash: hashOf('a'), State: inventory.StatePresent, BytesPresent: 1}},
	}
	if err := ok.Validate(); err != nil {
		t.Fatalf("a valid ask: %v", err)
	}
	outside := ok
	outside.Held = []inventory.Entry{{BlobHash: hashOf('c'), State: inventory.StatePresent}}
	if err := outside.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a held claim outside the range: err = %v, want ErrInvalid", err)
	}
	unclaimed := ok
	unclaimed.Claim = false
	if err := unclaimed.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("held entries without a claim: err = %v, want ErrInvalid", err)
	}
	missing := ok
	missing.Held = []inventory.Entry{{BlobHash: hashOf('a'), State: inventory.StateMissing}}
	if err := missing.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a claim listing a missing blob: err = %v, want ErrInvalid", err)
	}
	noDigest := ok
	noDigest.Digest = ""
	if err := noDigest.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an ask with no digest: err = %v, want ErrInvalid", err)
	}
}

func TestOfferValidate(t *testing.T) {
	t.Parallel()
	r := Range{Lo: "a", Hi: "b"}
	in := []Entry{{BlobHash: hashOf('a'), Size: 4}}
	for _, tc := range []struct {
		name string
		o    Offer
		ok   bool
	}{
		{"whole set", Offer{Range: r, Digest: Digest(in), Entries: in}, true},
		{"unchanged", Offer{Range: r, Digest: Digest(in), Unchanged: true}, true},
		{"unchanged with entries", Offer{Range: r, Digest: Digest(in), Unchanged: true, Entries: in}, false},
		{"another range", Offer{Range: Range{Lo: "b", Hi: "c"}, Digest: Digest(in), Entries: in}, false},
		{"outside the range", Offer{
			Range: r, Digest: Digest([]Entry{{BlobHash: hashOf('c')}}),
			Entries: []Entry{{BlobHash: hashOf('c')}},
		}, false},
		{"digest lies", Offer{Range: r, Digest: Digest(nil), Entries: in}, false},
		{"twice", Offer{Range: r, Digest: Digest(append(in, in...)), Entries: append(in, in...)}, false},
		{"not a digest", Offer{
			Range: r, Digest: Digest([]Entry{{BlobHash: "blake3:zz"}}),
			Entries: []Entry{{BlobHash: "blake3:zz"}},
		}, false},
	} {
		if err := tc.o.Validate(r); (err == nil) != tc.ok {
			t.Errorf("%s: Validate = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
