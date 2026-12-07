package catalog_test

import (
	"context"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

func seedRowlessState(t *testing.T, h *harness, phase, content, entered string) {
	t.Helper()
	_, err := h.cat.StartAcquisition(context.Background(), h.want)
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE acquisition_state SET phase=?,managed=1,content=?,placement='unknown',phase_entered_at=? WHERE desired_item_id=?`, phase, content, entered, h.want)
}

func TestRepairSatisfiedRowlessDoesNotTouchSharedTransfer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	seedRowlessState(t, h, "queued", "satisfied", "2026-07-31T23:40:00Z")
	h.exec(t, `INSERT INTO works (id,content_type,work_key,title,sort_title,attributes,created_at,updated_at) VALUES ('w2','movie','movie:other','Other','other','{}',?,?)`, stamp, stamp)
	h.exec(t, `INSERT INTO desired_items (id,scope,work_id,quality_profile_id,monitor,reason,created_at,updated_at) VALUES ('other','work','w2','q1',1,'',?,?)`, stamp, stamp)
	_, err := h.cat.RecordAcquisition(ctx, catalog.TransferToAcquisition("shared", "other", "transmission", transfer(infohash, "pack.mkv"), ""))
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, `INSERT INTO release_candidates (id,desired_item_id,search_id,provider,candidate_id,title,attributes,evaluation,accepted,score,terminal,selected,searched_at,created_at) VALUES ('cand',?,'search','indexer',?,'pack','{}','{}',1,0,0,1,?,?)`, h.want, "infohash:"+infohash, stamp, stamp)
	before := h.eventCount(t)
	n, err := h.cat.RepairSatisfiedRowlessDownloads(ctx, 5*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("repair = %d, %v", n, err)
	}
	state, err := h.cat.Acquisition(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if state.State.Phase != acquisition.PhaseIdle || !state.State.Managed || state.State.Content != acquisition.SatisfactionSatisfied {
		t.Fatalf("state = %+v", state)
	}
	if got := h.eventCount(t); got != before+1 {
		t.Fatalf("events = %d, want %d", got, before+1)
	}
	shared, err := h.cat.AcquisitionByExternal(ctx, "transmission", infohash)
	if err != nil || shared.DesiredItemID != "other" {
		t.Fatalf("shared transfer = %+v, %v", shared, err)
	}
	selected, err := h.cat.SelectedCandidate(ctx, h.want)
	if err != nil || selected.CandidateID != "infohash:"+infohash {
		t.Fatalf("selection = %+v, %v", selected, err)
	}
	n, err = h.cat.RepairSatisfiedRowlessDownloads(ctx, 5*time.Minute)
	if err != nil || n != 0 || h.eventCount(t) != before+1 {
		t.Fatalf("repeat repair = %d, %v", n, err)
	}
}

func TestRepairSatisfiedRowlessDownloading(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	seedRowlessState(t, h, "downloading", "satisfied", "2026-07-31T23:40:00Z")
	n, err := h.cat.RepairSatisfiedRowlessDownloads(context.Background(), 5*time.Minute)
	if err != nil || n != 1 {
		t.Fatalf("repair = %d, %v", n, err)
	}
	state, err := h.cat.Acquisition(context.Background(), h.want)
	if err != nil || state.State.Phase != acquisition.PhaseIdle || state.State.Content != acquisition.SatisfactionSatisfied {
		t.Fatalf("state = %+v, %v", state, err)
	}
}

func TestRepairSatisfiedRowlessHonoursGuards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, phase, content, entered, setup string }{
		{"unsatisfied", "queued", "not_satisfied", "2026-07-31T23:40:00Z", ""},
		{"recent", "queued", "satisfied", stamp, ""},
		{"idle", "idle", "satisfied", "2026-07-31T23:40:00Z", ""},
		{"pending grab without dedupe", "queued", "satisfied", "2026-07-31T23:40:00Z", "job"},
		{"leased grab without dedupe", "downloading", "satisfied", "2026-07-31T23:40:00Z", "leased"},
		{"repair hold", "queued", "satisfied", "2026-07-31T23:40:00Z", "hold"},
		{"has acquisition", "queued", "satisfied", "2026-07-31T23:40:00Z", "acq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			seedRowlessState(t, h, tc.phase, tc.content, tc.entered)
			switch tc.setup {
			case "job":
				h.exec(t, `INSERT INTO jobs (id,type,payload,state,created_at,updated_at,run_after) VALUES ('j','grab_release','{"desired_item_id":"want-1"}','pending',?,?,?)`, stamp, stamp, stamp)
			case "leased":
				h.exec(t, `INSERT INTO jobs (id,type,payload,state,lease_owner,lease_expires_at,created_at,updated_at,run_after) VALUES ('j','grab_release','{"desired_item_id":"want-1"}','leased','worker',?,?,?,?)`, stamp, stamp, stamp, stamp)
			case "hold":
				h.exec(t, `INSERT INTO acquisition_repair_holds (desired_item_id,detail,created_at) VALUES (?,'repair',?)`, h.want, stamp)
			case "acq":
				if _, err := h.cat.RecordAcquisition(ctx, catalog.TransferToAcquisition("a", h.want, "transmission", transfer(infohash, "pack"), "")); err != nil {
					t.Fatal(err)
				}
			}
			before := h.eventCount(t)
			n, err := h.cat.RepairSatisfiedRowlessDownloads(ctx, 5*time.Minute)
			if err != nil || n != 0 || h.eventCount(t) != before {
				t.Fatalf("repair = %d, %v", n, err)
			}
			got, err := h.cat.Acquisition(ctx, h.want)
			if err != nil || string(got.State.Phase) != tc.phase {
				t.Fatalf("state = %+v, %v", got, err)
			}
		})
	}
}
