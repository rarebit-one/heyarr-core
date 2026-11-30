package catalog_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
)

func TestComicReconciliationRequiresMatchingArchiveFilename(t *testing.T) {
	for _, tc := range []struct {
		name, filename string
		want           acquisition.Satisfaction
	}{
		{"wrong issue", "Blade Runner 2019 003 (2019).cbr", acquisition.SatisfactionNot},
		{"correct issue", "Blade Runner 2019 005 (2019).cbr", acquisition.SatisfactionSatisfied},
		{"ambiguous issue pack", "Blade Runner 2019 003-005 (2019).cbz", acquisition.SatisfactionNot},
		{"misleading extension", "Blade Runner 2019 005 (2019).pdf", acquisition.SatisfactionNot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			key, err := identification.ComicIssueKey(identification.ComicIssueTarget{Series: "Blade Runner 2019", Number: 5, Year: 2019})
			if err != nil {
				t.Fatal(err)
			}
			h.exec(t, `UPDATE works SET content_type='book', work_key=?, title='Blade Runner 2019 #5', year=2019, attributes='{"comic_issue":{"series":"Blade Runner 2019","number":5,"year":2019}}' WHERE id='w1'`, key)
			h.setProfile(t, gate1080)
			if _, err := h.cat.StartAcquisition(t.Context(), h.want); err != nil {
				t.Fatal(err)
			}
			h.seedSatisfying(t, "blake3:"+repeat("a", 64), 1080, "web-dl")
			h.exec(t, `UPDATE assets SET filename=?`, tc.filename)
			h.exec(t, `UPDATE works SET attributes=json_set(attributes,'$.comic_matched_blob',?) WHERE id='w1'`, "blake3:"+repeat("a", 64))
			got, err := h.cat.ReconcileDesired(t.Context(), h.want)
			if err != nil {
				t.Fatal(err)
			}
			if got.Content.Satisfaction != tc.want {
				t.Fatalf("satisfaction=%s want %s", got.Content.Satisfaction, tc.want)
			}
		})
	}
}

func TestComicReconciliationRequiresBlobEvidenceAndEmitsLoss(t *testing.T) {
	h := newHarness(t)
	target := identification.ComicIssueTarget{Series: "Blade Runner 2019", Number: 5, Year: 2019}
	key, err := identification.ComicIssueKey(target)
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE works SET content_type='book', work_key=?, title='Blade Runner 2019 #5', year=2019, attributes='{"comic_issue":{"series":"Blade Runner 2019","number":5,"year":2019}}' WHERE id='w1'`, key)
	h.setProfile(t, gate1080)
	if _, err := h.cat.StartAcquisition(t.Context(), h.want); err != nil {
		t.Fatal(err)
	}
	hash := "blake3:" + repeat("a", 64)
	h.seedSatisfying(t, hash, 1080, "web-dl")
	h.exec(t, `UPDATE assets SET filename='Blade Runner 2019 005 (2019).cbr'`)
	got, err := h.cat.ReconcileDesired(t.Context(), h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionNot {
		t.Fatal("asset without blob-bound evidence satisfied")
	}
	if err := h.cat.RecordComicFilenameMatch(t.Context(), "w1", "a-"+hash, hash); err != nil {
		t.Fatal(err)
	}
	got, err = h.cat.ReconcileDesired(t.Context(), h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionSatisfied {
		t.Fatal("verified filename did not satisfy")
	}
	h.exec(t, `UPDATE assets SET filename='Blade Runner 2019 003 (2019).cbr'`)
	before := h.eventCount(t)
	got, err = h.cat.ReconcileDesired(t.Context(), h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionNot || !got.Changed {
		t.Fatal("wrong filename did not unsatisfy")
	}
	if h.eventCount(t) <= before {
		t.Fatal("unsatisfaction did not emit an event")
	}
	evs, err := h.events.Since(context.Background(), 0, nil, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(evs[len(evs)-1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.State != got.State.Name() || payload.State != "MISSING" {
		t.Fatalf("published state %q differs from final state %q", payload.State, got.State.Name())
	}
}
