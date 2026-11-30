package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/desired"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/domain/policy"
	"github.com/rarebit-one/heyarr-core/internal/events"
)

// Content and peer reconciliation (§56, §57).
//
// # This file is the EDGE, and the thinking is in the domain
//
// Everything here is a query. The two questions — "do we hold bytes the profile
// accepts" and "are those bytes everywhere they should be" — are answered by
// pure functions in internal/domain/acquisition, which is what makes their
// interesting cases testable without a library, a peer or a profile.
//
// What lives here is the mapping FROM rows TO the values those functions take,
// and that mapping is where the milestone's honest limitations show up: an
// asset's quality attributes come from a probe that may not exist, an edition
// whose type may be empty, and a blob whose size is the only thing always
// known.

// ReconcileResult is what one want's reconciliation concluded.
type ReconcileResult struct {
	DesiredItemID string
	Content       acquisition.ContentVerdict
	Placement     acquisition.PlacementVerdict
	// PlacementUnproven reports that the placement answer is true by
	// construction rather than by replication having worked: the Full Peer
	// target set is this node alone, so placement is satisfied the moment
	// content is and `converging` is unreachable (§56, ADR-0010, ADR-0027).
	//
	// It is a fact about the DEPLOYMENT rather than about this want, and it is
	// carried on the result because the API reports it per response — see
	// resources.PlacementSatisfaction.Unproven. It is computed on every pass,
	// including passes where content is unsatisfied and placement is therefore
	// unknown: the shape of the fabric is the same question either way, and a
	// field that went quiet when the answer was unknown would be a caveat that
	// disappears exactly when the reader has least to go on.
	PlacementUnproven bool
	// Changed reports whether anything actually moved. A pass over a steady
	// library must change nothing and emit nothing.
	Changed bool
	State   acquisition.State
}

// ReconcileDesired evaluates one want's two axes and records the answers.
//
// Idempotent by construction: it reads, computes and writes the conclusion. Run
// twice over an unchanged library it writes the same values the second time,
// which SetSatisfaction recognises as a no-op and does not emit for.
func (c *Catalog) ReconcileDesired(ctx context.Context, desiredItemID string) (ReconcileResult, error) {
	want, err := c.desiredForReconcile(ctx, desiredItemID)
	if err != nil {
		return ReconcileResult{}, err
	}

	profile, err := c.profileForReconcile(ctx, want.qualityProfileID)
	if err != nil {
		return ReconcileResult{}, err
	}

	assets, packages, err := c.assetsAndPackagesForWant(ctx, want)
	if err != nil {
		return ReconcileResult{}, err
	}
	content := acquisition.EvaluateContent(assets, profile)

	// The Full Peer target set is read whether or not placement is evaluated.
	// "Is this deployment one peer talking to itself?" is a question about the
	// fabric, and the answer travels back on every result so the API can say
	// so even when the placement answer itself is unknown.
	required, soleSelf, err := c.requiredPeers(ctx)
	if err != nil {
		return ReconcileResult{}, err
	}

	// Placement is a question about THE BYTES THAT SATISFY, not about every
	// asset under the work. Asking it of a 480p rip that the profile rejected
	// would report a want as fully satisfied because the wrong file is well
	// replicated.
	placement := acquisition.PlacementVerdict{Satisfaction: acquisition.SatisfactionUnknown}
	if content.Satisfaction == acquisition.SatisfactionSatisfied {
		var satisfying acquisition.AssetView
		for _, a := range assets {
			if a.ID == content.SatisfiedBy {
				satisfying = a
				break
			}
		}
		if blobs, ok := packages[satisfying.ID]; ok {
			// A verified store package is placed only when every file of it
			// is (ADR-0120): one installer part at a second site is not a
			// backup of the game.
			byBlob := make(map[string][]acquisition.PeerReplica, len(blobs))
			for _, b := range blobs {
				r, err := c.replicasOf(ctx, b)
				if err != nil {
					return ReconcileResult{}, err
				}
				byBlob[b] = r
			}
			placement = acquisition.EvaluatePackagePlacement(blobs, required,
				func(b string) []acquisition.PeerReplica { return byBlob[b] })
		} else {
			replicas, err := c.replicasOf(ctx, satisfying.BlobHash)
			if err != nil {
				return ReconcileResult{}, err
			}
			placement = acquisition.EvaluatePlacement(satisfying.BlobHash, required, replicas)
		}
	}

	after, changed, err := c.recordReconcileState(ctx, desiredItemID, len(assets) > 0, content.Satisfaction, placement.Satisfaction)
	if err != nil {
		return ReconcileResult{}, err
	}

	// A satisfied want's store fetch succeeded: its fruitless streak is over. Should
	// it later lose its bytes, the next fetch starts from the first delay, not from
	// wherever the last loss left the backoff (ADR-0120). A no-op for anything
	// that never had a store fetch.
	if content.Satisfaction == acquisition.SatisfactionSatisfied {
		if err := c.clearStoreFetchSchedule(ctx, desiredItemID); err != nil {
			return ReconcileResult{}, err
		}
	}

	return ReconcileResult{
		DesiredItemID:     desiredItemID,
		Content:           content,
		Placement:         placement,
		PlacementUnproven: soleSelf,
		Changed:           changed,
		State:             after.State,
	}, nil
}

// recordReconcileState updates managed and both axes together and publishes
// exactly the durable event describing the final visible state.
func (c *Catalog) recordReconcileState(ctx context.Context, desiredItemID string, managed bool, content, placement acquisition.Satisfaction) (AcquisitionRecord, bool, error) {
	now := c.clock.Now().Format(timestampFormat)
	var rec AcquisitionRecord
	var ev events.Event
	changed := false
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		before, err := acquisitionInTx(ctx, tx, desiredItemID)
		if err != nil {
			return err
		}
		after := before.State
		after.Managed, after.Content, after.Placement = managed, content, placement
		if err := after.Validate(); err != nil {
			return err
		}
		rec = AcquisitionRecord{DesiredItemID: desiredItemID, State: after, Detail: before.Detail}
		if after == before.State {
			return nil
		}
		if err := writeAcquisition(ctx, tx, desiredItemID, after, before.Detail, now, false); err != nil {
			return err
		}
		ev, err = c.events.EmitTx(ctx, tx, events.TypeAcquisitionSatisfaction, "desired_item", desiredItemID, map[string]any{
			"desired_item_id": desiredItemID, "content": string(after.Content), "placement": string(after.Placement), "state": after.Name(), "was": before.State.Name(),
		})
		if err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return AcquisitionRecord{}, false, err
	}
	if changed {
		c.events.Publish(ev)
	}
	return rec, changed, nil
}

// desiredWant is the slice of a DesiredItem reconciliation needs.
type desiredWant struct {
	id               string
	scope            string
	workID           string
	workKey          string
	workAttrs        string
	editionID        string
	itemID           string
	aspect           string
	language         string
	qualityProfileID string
}

func (c *Catalog) desiredForReconcile(ctx context.Context, id string) (desiredWant, error) {
	var w desiredWant
	var edition, item sql.NullString
	err := c.db.Reader().QueryRowContext(ctx, `
		SELECT d.id, d.scope, d.work_id, d.edition_id, d.item_id, d.aspect, d.language, d.quality_profile_id, w.work_key, w.attributes
		FROM desired_items d JOIN works w ON w.id = d.work_id WHERE d.id = ?`, id).
		Scan(&w.id, &w.scope, &w.workID, &edition, &item, &w.aspect, &w.language, &w.qualityProfileID, &w.workKey, &w.workAttrs)
	if errors.Is(err, sql.ErrNoRows) {
		return desiredWant{}, fmt.Errorf("catalog: no desired item %s: %w", id, err)
	}
	if edition.Valid {
		w.editionID = edition.String
	}
	if item.Valid {
		w.itemID = item.String
	}
	return w, err
}

func (c *Catalog) profileForReconcile(ctx context.Context, id string) (policy.Profile, error) {
	var p policy.Profile
	var accept, prefer, terminal string
	err := c.db.Reader().QueryRowContext(ctx, `
		SELECT id, name, description, accept, prefer, terminal
		FROM quality_profiles WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Description, &accept, &prefer, &terminal)
	if err != nil {
		return policy.Profile{}, fmt.Errorf("catalog: reading the quality profile: %w", err)
	}
	for _, pair := range []struct {
		raw  string
		dest *[]policy.Rule
	}{{accept, &p.Accept}, {prefer, &p.Prefer}, {terminal, &p.Terminal}} {
		if err := json.Unmarshal([]byte(pair.raw), pair.dest); err != nil {
			return policy.Profile{}, fmt.Errorf("catalog: decoding profile rules: %w", err)
		}
	}
	return p, nil
}

// assetsForWant gathers the assets under a want's target, with the attributes
// the evaluator scores.
//
// # Where the attributes come from, and what is missing
//
// resolution, video_codec, audio_codec, audio_channels and hdr come from the
// PROBE, which may not exist — a node with no ffprobe leaves probes pending by
// design (ADR-0023). size_bytes comes from the blob and is always known.
// source and language come from the edition, and are empty when identification
// could not tell. store, drm_free and platform come from the EDITION's
// attributes, which only a store fetch that verified the whole package writes
// (ADR-0118). Never from the asset: a scanned filename's store facts describe
// one file, and a lone installer part must not satisfy a game want as if the
// package were held. Every other content type leaves them absent.
//
// Anything unknown is LEFT OUT rather than defaulted, so §63 reports
// "undetermined" instead of confidently reporting a zero. That is what makes a
// node with no toolchain report "I cannot tell whether this satisfies you"
// rather than "this does not satisfy you", which are different problems.
func (c *Catalog) assetsForWant(ctx context.Context, w desiredWant) ([]acquisition.AssetView, error) {
	assets, _, err := c.assetsAndPackagesForWant(ctx, w)
	return assets, err
}

// assetsAndPackagesForWant is assetsForWant, also reporting the verified store
// package (ADR-0120) each asset belongs to, keyed by asset id: the blobs the
// store vouched for as one unit.
//
// A package's store facts count only while EVERY blob of it is held here. A
// store vouched for the whole set, never for one file: a base installer whose
// data part went missing, or a DLC installer held without its game, is not a
// copy of the game, so its assets lose the store facts and §63 reports them
// undetermined rather than letting one fragment satisfy the want.
func (c *Catalog) assetsAndPackagesForWant(
	ctx context.Context, w desiredWant,
) ([]acquisition.AssetView, map[string][]string, error) {
	if w.aspect == string(desired.AspectSubtitle) {
		assets, err := c.subtitleAssetsForWant(ctx, w)
		return assets, nil, err
	}
	var issue *identification.ComicIssueMatcher
	if strings.HasPrefix(w.workKey, "comic-issue:") {
		target, marked, err := identification.ParseComicIssueTarget(w.workAttrs)
		if err != nil {
			return nil, nil, fmt.Errorf("catalog: invalid comic issue target: %w", err)
		}
		key, keyErr := identification.ComicIssueKey(target)
		if !marked || keyErr != nil || key != w.workKey {
			return nil, nil, fmt.Errorf("catalog: comic issue identity is missing or inconsistent")
		}
		issue, err = identification.NewComicIssueMatcher(target)
		if err != nil {
			return nil, nil, fmt.Errorf("catalog: invalid comic issue matcher: %w", err)
		}
	}

	// The scope of the want decides which assets can satisfy it. An item-scoped
	// want (a series episode, ADR-0086) is satisfied ONLY by an asset linked to
	// its item — NOT by any asset of the work. Without this case an item want
	// falls through to work scope and one episode's file satisfies every
	// episode of the series, which is both wrong (the other episodes hold no
	// bytes) and self-defeating (acquisition stops for a series after one file).
	// A season pack still satisfies many episodes: its ingest links one asset
	// per episode file to that episode's item (§66), so each episode want finds
	// its own. A multi-episode file is linked to its further episodes too
	// (asset_items, #939), so the E09 of an "S03E08E09" file satisfies E09.
	where := "e.work_id = ?"
	args := []any{w.workID}
	switch w.scope {
	case "edition":
		where = "a.edition_id = ?"
		args = []any{w.editionID}
	case "item":
		where = "(a.item_id = ? OR a.id IN (SELECT asset_id FROM asset_items WHERE item_id = ?))"
		args = []any{w.itemID, w.itemID}
	}

	//nolint:gosec // assembled only from the literal fragments above; every value is bound
	stmt := `
		SELECT a.id, a.source_class, a.blob_hash,
		       b.size,
		       e.edition_type, e.language, e.attributes,
		       p.container, p.bitrate_bps, p.streams,
		       a.role, a.source_path, wk.content_type, a.filename
		FROM assets a
		JOIN editions e ON e.id = a.edition_id
		JOIN works wk ON wk.id = e.work_id
		LEFT JOIN blobs b ON b.hash = a.blob_hash
		LEFT JOIN blob_probes p ON p.blob_hash = a.blob_hash
		WHERE ` + where + `
		  AND a.missing_since IS NULL
          AND (wk.work_key NOT LIKE 'music-recording:%' OR json_extract(wk.attributes, '$.metadata_matched_blob') = a.blob_hash)
		  AND (wk.work_key NOT LIKE 'comic-issue:%' OR json_extract(wk.attributes, '$.comic_matched_blob') = a.blob_hash)
		ORDER BY a.id`

	rows, err := c.db.Reader().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("catalog: reading the assets for %s: %w", w.id, err)
	}
	defer func() { _ = rows.Close() }()

	var out []acquisition.AssetView
	packages := map[string][]string{}
	for rows.Next() {
		var (
			id, sourceClass        string
			blobHash               sql.NullString
			size, bitrate          sql.NullInt64
			editionType, language  sql.NullString
			editionAttrs           sql.NullString
			container, streamsJSON sql.NullString
			role, sourcePath       sql.NullString
			filename               sql.NullString
			workContentType        string
		)
		if err := rows.Scan(&id, &sourceClass, &blobHash, &size,
			&editionType, &language, &editionAttrs, &container, &bitrate, &streamsJSON,
			&role, &sourcePath, &workContentType, &filename); err != nil {
			return nil, nil, err
		}
		if issue != nil {
			name := filename.String
			if strings.TrimSpace(name) == "" {
				name = sourcePath.String
			}
			if !issue.MatchesFile(name) {
				continue
			}
		}
		// A ROM want is satisfied by a dump, never by the cover art or a cue
		// sheet beside it (ADR-0121): `rom-indexed` judges size alone, and any
		// nonempty companion would otherwise end the want with nothing playable.
		if workContentType == identification.ROM && !identification.IsROMDump(role.String, sourcePath.String) {
			continue
		}

		view := acquisition.AssetView{
			ID: id, SourceClass: sourceClass,
			Attributes: acquisition.Attributes{},
		}
		if blobHash.Valid {
			view.BlobHash = blobHash.String
		}
		if size.Valid {
			view.Attributes[policy.AttrSizeBytes] = policy.Num(size.Int64)
		}
		if editionType.Valid && strings.TrimSpace(editionType.String) != "" {
			view.Attributes[policy.AttrSource] = policy.Text(editionType.String)
		}
		if language.Valid && strings.TrimSpace(language.String) != "" {
			// A set of one: language is set-valued on a candidate (#888), and
			// the held copy is compared against the same rules.
			view.Attributes[policy.AttrLanguage] = policy.Texts(language.String)
		}
		if editionAttrs.Valid {
			if blobs := applyEditionAttributes(view.Attributes, editionAttrs.String); len(blobs) > 0 {
				packages[id] = blobs
			}
			if workContentType == identification.ROM {
				applyROMRegion(view.Attributes, editionAttrs.String)
			}
		}
		if streamsJSON.Valid {
			applyProbeAttributes(view.Attributes, streamsJSON.String)
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	if len(packages) == 0 {
		return out, packages, nil
	}
	// A package spans editions (the base game and its DLC), so whether it is whole
	// is a question about the Work, not about the assets this want's scope lets
	// satisfy it: an edition-scoped want must not lose its store facts because
	// the DLC edition sits outside its scope.
	held, err := c.heldBlobsOfWork(ctx, w.workID)
	if err != nil {
		return nil, nil, err
	}
	for i, a := range out {
		blobs, ok := packages[a.ID]
		if !ok {
			continue
		}
		for _, b := range blobs {
			if !held[b] {
				delete(out[i].Attributes, policy.AttrStore)
				delete(out[i].Attributes, policy.AttrDRMFree)
				delete(packages, a.ID)
				break
			}
		}
	}
	return out, packages, nil
}

// subtitleAssetsForWant gathers the subtitle assets that could satisfy a
// subtitle-aspect want (ADR-0085/0086): a role='subtitle' asset of the want's
// language, on the target it points at.
//
// The target is precise: an item-scoped want (a series episode) matches by the
// asset's item_id (ADR-0086), so one episode's caption does not satisfy another
// on the same season edition; an edition-scoped want (a film) matches by
// edition. Language is read from the canonical attributes.language an extracted
// (ADR-0084) or fetched subtitle carries, with the sidecar filename convention
// "<stem>.<lang>." as a fallback for a shipped .srt whose language never reached
// the attributes. A subtitle whose language is encoded some other way is not
// matched and would prompt a redundant fetch — a duplicate caption, the same
// simplification ADR-0084 already carries, not a wrong one.
//
// The evaluator scores these against the want's `subtitle` profile, which
// accepts on the one attribute a subtitle has — its size — so only `size` is
// read; a subtitle carries none of the video vocabulary a quality profile ranks.
func (c *Catalog) subtitleAssetsForWant(ctx context.Context, w desiredWant) ([]acquisition.AssetView, error) {
	where := "a.item_id = ?"
	args := []any{w.itemID}
	if w.scope == "edition" {
		where = "a.edition_id = ?"
		args = []any{w.editionID}
	}
	// The want's language is already lower-cased (desired.Item.Validate). Match
	// the canonical attribute, or the sidecar filename convention.
	args = append(args, w.language, "%."+w.language+".%")

	//nolint:gosec // assembled only from the literal fragments above; every value is bound
	stmt := `
		SELECT a.id, a.source_class, a.blob_hash, b.size
		FROM assets a
		LEFT JOIN blobs b ON b.hash = a.blob_hash
		WHERE ` + where + `
		  AND a.role = 'subtitle'
		  AND a.missing_since IS NULL
		  AND (
		        lower(coalesce(json_extract(a.attributes, '$.language'), '')) = ?
		     OR lower(coalesce(a.filename, '')) LIKE ?
		  )
		ORDER BY a.id`

	rows, err := c.db.Reader().QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the subtitle assets for %s: %w", w.id, err)
	}
	defer func() { _ = rows.Close() }()

	var out []acquisition.AssetView
	for rows.Next() {
		var (
			id, sourceClass string
			blobHash        sql.NullString
			size            sql.NullInt64
		)
		if err := rows.Scan(&id, &sourceClass, &blobHash, &size); err != nil {
			return nil, err
		}
		view := acquisition.AssetView{
			ID: id, SourceClass: sourceClass,
			Attributes: acquisition.Attributes{},
		}
		if blobHash.Valid {
			view.BlobHash = blobHash.String
		}
		if size.Valid {
			view.Attributes[policy.AttrSizeBytes] = policy.Num(size.Int64)
		}
		out = append(out, view)
	}
	return out, rows.Err()
}

// heldBlobsOfWork is every blob a Work holds through an asset that is not missing.
func (c *Catalog) heldBlobsOfWork(ctx context.Context, workID string) (map[string]bool, error) {
	rows, err := c.db.Reader().QueryContext(ctx, `
		SELECT DISTINCT a.blob_hash
		FROM assets a JOIN editions e ON e.id = a.edition_id
		WHERE e.work_id = ? AND a.blob_hash IS NOT NULL AND a.missing_since IS NULL`, workID)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the blobs work %s holds: %w", workID, err)
	}
	defer func() { _ = rows.Close() }()
	held := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		held[h] = true
	}
	return held, rows.Err()
}

// applyEditionAttributes copies the edition facts a quality profile can judge
// out of editions.attributes, and returns the verified package's blobs. Only the
// store facts are read (ADR-0118); a value of the wrong JSON type is left out,
// so §63 says "undetermined" rather than scoring a malformed row as a definite
// answer. Store facts with no package list are not a verified package and are
// not applied: they are a claim nobody can check is still whole.
func applyEditionAttributes(attrs acquisition.Attributes, raw string) []string {
	var ed struct {
		Store        any      `json:"store"`
		DRMFree      any      `json:"drm_free"`
		Platform     any      `json:"platform"`
		PackageBlobs []string `json:"package_blobs"`
	}
	if err := json.Unmarshal([]byte(raw), &ed); err != nil || len(ed.PackageBlobs) == 0 {
		return nil
	}
	if s, ok := ed.Store.(string); ok && strings.TrimSpace(s) != "" {
		attrs[policy.AttrStore] = policy.Text(s)
	}
	if b, ok := ed.DRMFree.(bool); ok {
		attrs[policy.AttrDRMFree] = policy.Flag(b)
	}
	if s, ok := ed.Platform.(string); ok && strings.TrimSpace(s) != "" {
		attrs[policy.AttrPlatform] = policy.Text(s)
	}
	return ed.PackageBlobs
}

// applyROMRegion gives a held dump the regions its edition read off the file
// name, as the search gives a candidate the regions in its release name
// (ADR-0121 §5). Without them a held USA dump would score below any USA
// candidate, and a profile with region preferences and no terminal rule would
// "upgrade" to an equivalent release on every search.
func applyROMRegion(attrs acquisition.Attributes, raw string) {
	var ed struct {
		Region string `json:"region"`
	}
	if err := json.Unmarshal([]byte(raw), &ed); err != nil {
		return
	}
	if regions := identification.ROMRegions(ed.Region); len(regions) > 0 {
		attrs[policy.AttrRegion] = policy.Texts(regions...).AsDerived()
	}
}

// probeStream is the fragment of a probe result the quality attributes come
// from. Declared here rather than imported from the API layer so persistence
// does not depend on the HTTP package for a shape.
type probeStream struct {
	Type     string `json:"type"`
	Codec    string `json:"codec"`
	Width    int64  `json:"width"`
	Height   int64  `json:"height"`
	Channels int64  `json:"channels"`
	Profile  string `json:"profile"`
}

// applyProbeAttributes fills in what the probe knows.
//
// A stream the probe did not describe leaves its attribute ABSENT, which §63
// reports as undetermined. That is the difference between "this file is not
// HDR" and "nobody looked", and the whole reason an attribute map is sparse
// rather than a struct of zero values.
func applyProbeAttributes(attrs acquisition.Attributes, streamsJSON string) {
	var streams []probeStream
	if err := json.Unmarshal([]byte(streamsJSON), &streams); err != nil {
		// A malformed probe row tells us nothing, which is exactly what an
		// absent attribute means. Not an error: one bad row must not stop a
		// library-wide reconciliation.
		return
	}
	for _, s := range streams {
		switch s.Type {
		case "video":
			if _, seen := attrs[policy.AttrVideoCodec]; seen {
				continue
			}
			if s.Codec != "" {
				attrs[policy.AttrVideoCodec] = policy.Text(s.Codec)
			}
			// The class, not the frame's pixel height: a 2.35:1 1080p
			// master is 1920x816, and taking the height rejected it as
			// sub-1080 (#231). policy.ResolutionClass explains the ladder.
			if class, ok := policy.ResolutionClass(s.Width, s.Height); ok {
				attrs[policy.AttrResolution] = policy.Num(class)
			}
			// HDR is a substring match on the stream profile, and it is a
			// KNOWN WEAKNESS carried over from Milestone 2 rather than a
			// finding. It is applied only when the profile string is present
			// at all: with no profile the attribute stays absent, so a profile
			// preferring HDR reports "could not determine" rather than
			// confidently reporting false.
			if s.Profile != "" {
				attrs[policy.AttrHDR] = policy.Flag(
					strings.Contains(strings.ToLower(s.Profile), "hdr"))
			}
		case "audio":
			if _, seen := attrs[policy.AttrAudioCodec]; seen {
				continue
			}
			if s.Codec != "" {
				attrs[policy.AttrAudioCodec] = policy.Text(s.Codec)
			}
			if s.Channels > 0 {
				attrs[policy.AttrAudioChannels] = policy.Num(s.Channels)
			}
		}
	}
}

// requiredPeers is §56's Full Peer target set, and whether that set is this
// node alone.
//
// Every peer in `full` mode, which is the whole of placement policy until
// §34's placement policies land. Until then "every full peer holds everything"
// is the §19 full-replica default, and saying so here is more honest than
// inventing a policy table nothing writes.
//
// ## The single-peer answer, and why it is read here
//
// This returned exactly one peer in every deployment that existed before
// Milestone 4, and it still does in most of them: a Heyarr on one machine is a
// supported, permanent configuration, not a stage on the way to something. In
// that deployment placement is satisfied the moment content is and `converging`
// is unreachable — not because replication worked, but because there is nowhere
// for bytes to converge to.
//
// `soleSelf` is that condition, and it is the value the API's `unproven` field
// is computed from (ADR-0027, M4-11). It is read from the same row set as the
// target set, in the same query, because the two answers have to be about the
// same fabric: computing them from separate reads would let a peer enrolled
// between them make the pair disagree.
func (c *Catalog) requiredPeers(ctx context.Context) (peers []string, soleSelf bool, err error) {
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT id, is_self FROM peers WHERE mode = 'full' ORDER BY id`)
	if err != nil {
		return nil, false, fmt.Errorf("catalog: reading the full peers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	var selves int
	for rows.Next() {
		var id string
		var isSelf int
		if err := rows.Scan(&id, &isSelf); err != nil {
			return nil, false, err
		}
		out = append(out, id)
		selves += isSelf
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	// One member, and it is this node. Both halves matter: a target set of one
	// peer that is NOT this node is a real replication question with a real
	// answer, and calling that unproven would be the same lie in the other
	// direction.
	return out, len(out) == 1 && selves == 1, nil
}

// replicasOf reports which peers hold verified bytes for a blob.
//
// `present` only. A pending or corrupt replica is not a replica for placement
// purposes: §56 asks whether the content is replicated, and bytes that failed
// verification are not replicated, they are quarantined (ADR-0018).
func (c *Catalog) replicasOf(ctx context.Context, blobHash string) ([]acquisition.PeerReplica, error) {
	if blobHash == "" {
		return nil, nil
	}
	rows, err := c.db.Reader().QueryContext(ctx,
		`SELECT peer_id, state FROM replicas WHERE blob_hash = ? ORDER BY peer_id`, blobHash)
	if err != nil {
		return nil, fmt.Errorf("catalog: reading the replicas of %s: %w", blobHash, err)
	}
	defer func() { _ = rows.Close() }()

	var out []acquisition.PeerReplica
	for rows.Next() {
		var peerID, state string
		if err := rows.Scan(&peerID, &state); err != nil {
			return nil, err
		}
		out = append(out, acquisition.PeerReplica{PeerID: peerID, Present: state == "present"})
	}
	return out, rows.Err()
}

// SweepCursor is where a paged sweep over desired_items stands: the
// (created_at, id) of the last want a page returned (#942). The zero value
// starts at the oldest want. A sweep walks pages in that order until a page
// comes back short, so a library larger than one page is covered on every pass
// instead of having its oldest page re-read forever.
type SweepCursor struct{ CreatedAt, ID string }

// DesiredItemsToReconcile lists one page of wants after the cursor, oldest
// first, and the cursor that continues after it.
//
// The whole library is swept on every pass, page by page. A DesiredItem's
// satisfaction can change without the want being touched — a profile edit, a
// deleted asset, a peer going away (§57) — so a sweep that only looked at
// recently-changed wants would miss exactly the cases reconciliation exists for.
func (c *Catalog) DesiredItemsToReconcile(ctx context.Context, after SweepCursor, limit int) ([]string, SweepCursor, error) {
	rows, err := c.db.Reader().QueryContext(ctx, `
		SELECT id, created_at FROM desired_items
		WHERE (created_at, id) > (?, ?)
		ORDER BY created_at, id LIMIT ?`, after.CreatedAt, after.ID, limit)
	if err != nil {
		return nil, after, fmt.Errorf("catalog: listing desired items: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []string
	next := after
	for rows.Next() {
		if err := rows.Scan(&next.ID, &next.CreatedAt); err != nil {
			return nil, after, err
		}
		out = append(out, next.ID)
	}
	return out, next, rows.Err()
}
