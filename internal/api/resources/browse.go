package resources

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/media/thumbnail"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

// Browse is a projection over the catalog (ADR-0075).
//
// A consumer client — a phone, a television — wants the catalog the way a
// shelf presents it: a poster, the one file to play when the card is tapped,
// the newest things first. None of that is a new entity. A poster is the
// `artwork`-role asset a scan already recorded; the playable file is the
// `primary`-role asset; "recently added" is `created_at`. This file is where
// those projections are derived, once, so the list, the detail read, the
// artwork redirect and (later) search and the grouping reads pick the same
// asset for the same work.

// pick is a correlated subquery selecting ONE asset id for a work, with the
// bound values it needs. It is spliced into a LEFT JOIN so a work with no
// such asset still lists — as a card with a null poster, never as a missing
// row.
type pick struct {
	sql  string
	args []any
}

// artworkRank orders a work's artwork assets so that the front-facing image
// wins: a poster or cover, then an unnamed image, then fanart, backdrops and
// banners (decoration, not identity), and last the art that is never a card —
// an episode's `-thumb` still, a logo, disc art (catalog.ArtworkCardRankSQL, the
// one definition the enrich predicate shares). Within a tier, a cover the release
// shipped or the book file carried beats one fetched from an enrich source
// (ADR-0105): the file's own cover is the exact one, a fetched cover is a search
// result's. The id breaks remaining ties, so the answer is stable across reads
// (ADR-0017).
var artworkRank = catalog.ArtworkCardRankSQL("a2.filename") +
	", (coalesce(a2.identification_source, '') = 'fetched')"

// artworkPick selects the representative artwork asset of the work whose id
// is at workRef (a column reference, e.g. `works.id`).
//
// Only an asset that HOLDS bytes qualifies: a `linked` artwork has no blob
// (ADR-0020) and nothing serves it, and an asset gone missing from disk is
// not a poster a client can fetch. The guest boundary (ADR-0074) applies here
// exactly as it does on the asset listings — a Guest never learns a vault
// poster exists, not even as a redirect target.
func artworkPick(ctx context.Context, workRef string) pick {
	return assetPick(ctx, "e2.work_id = "+workRef, "artwork", artworkRank)
}

// backdropFilter is the artwork that counts as a backdrop: a wide scene image a
// release shipped as fanart.jpg or the enrich job fetched as backdrop.jpg
// (catalog.ArtworkIsBackdropSQL). A banner is decoration too but not a backdrop,
// and a poster is never one.
var backdropFilter = catalog.ArtworkIsBackdropSQL("a2.filename")

// backdropRank orders a work's backdrops: one the release shipped before one
// fetched from an enrich source (ADR-0105's rule, for the same reason), the id
// breaking ties.
const backdropRank = `(coalesce(a2.identification_source, '') = 'fetched')`

// backdropPick (ADR-0122) selects the work's backdrop — the wide image a detail
// screen shows behind the title — or nothing. It is a SEPARATE pick from
// artworkPick and filters to backdrop-shaped files, on purpose: artworkPick falls
// back to a backdrop when a work has no poster (a card with some image beats a
// card with none), but the reverse is never done. A client asking for a backdrop
// gets a backdrop or null, so it can decide for itself whether to show the poster
// instead — the node does not make that substitution silently.
func backdropPick(ctx context.Context, workRef string) pick {
	return assetPick(ctx, "e2.work_id = "+workRef+" AND "+backdropFilter, "artwork", backdropRank)
}

// primaryPick selects the one file a card tap should play (ADR-0123).
//
// For a film it is the copy a plan by work_id would choose for a client that
// declares nothing (playback.Select with an empty Fit): a probed copy with a
// picture before one that is not, SDR before HDR, then the tallest, then the
// highest bitrate, then the id. A phone tapping a card is handed the 1080p SDR
// copy rather than the 4K HDR remux; a client that can show more plans by
// work_id and says so. For every other content type it is the first
// `primary`-role asset in creation order — a series' copies span episodes,
// and ranking them by picture would pick an arbitrary episode. Either way the
// answer is stable across requests.
const recordingAssetVisible = `EXISTS (SELECT 1 FROM works musicw WHERE musicw.id=e2.work_id AND (musicw.work_key NOT LIKE 'music-recording:%' OR json_extract(musicw.attributes, '$.metadata_matched_blob')=a2.blob_hash) AND (musicw.work_key NOT LIKE 'comic-issue:%' OR json_extract(musicw.attributes, '$.comic_matched_blob')=a2.blob_hash))`

func primaryPick(ctx context.Context, workRef string) pick {
	return assetPick(ctx, "e2.work_id = "+workRef+" AND "+recordingAssetVisible, "primary", filmCopyRank)
}

// firstVideo is the first moving-picture stream of a2's probe, as JSON, or
// NULL when nothing has probed a2 or it holds no video — probe.VideoStream in
// SQL.
const firstVideo = `(SELECT j.value FROM blob_probes bp, json_each(bp.streams) j
	WHERE bp.blob_hash = a2.blob_hash AND json_extract(j.value, '$.type') = 'video'
	  AND NOT coalesce(json_extract(j.value, '$.attached_picture'), 0)
	ORDER BY CAST(j.key AS INTEGER) LIMIT 1)`

// filmCopyRank orders a film's copies as playback.Select ranks them for a
// client that declares nothing (ADR-0123), and leaves every other content
// type to the id. probe.Stream.HDR is the HDR rule, restated here; a test
// asserts the browse default and a work_id plan agree.
var filmCopyRank = func() string {
	film := `(SELECT content_type FROM works WHERE id = e2.work_id) = 'movie'`
	height := `coalesce(json_extract(` + firstVideo + `, '$.height'), 0)`
	hdr := `(lower(coalesce(json_extract(` + firstVideo + `, '$.color_transfer'), '')) IN ('smpte2084', 'arib-std-b67')
		OR json_extract(` + firstVideo + `, '$.dolby_vision') IS NOT NULL
		OR instr(lower(coalesce(json_extract(` + firstVideo + `, '$.profile'), '')), 'hdr') > 0)`
	bitrate := `coalesce((SELECT bitrate_bps FROM blob_probes WHERE blob_hash = a2.blob_hash), 0)`
	when := func(expr string) string { return `CASE WHEN ` + film + ` THEN ` + expr + ` ELSE 0 END` }
	return strings.Join([]string{
		when(`(` + height + ` <= 0)`),
		when(hdr),
		when(`-` + height),
		when(`-` + bitrate),
	}, ", ")
}()

// editionPrimaryPick is primaryPick scoped to ONE edition (editionRef is a
// column reference, e.g. `e.id`) — an episode's file, for a search hit.
func editionPrimaryPick(ctx context.Context, editionRef string) pick {
	return assetPick(ctx, "a2.edition_id = "+editionRef+" AND "+recordingAssetVisible, "primary", "")
}

// assetPick is the shared correlated subquery: scope is the literal predicate
// that ties the asset to its owner (a work through its editions, or an edition
// directly); role and rank choose and order among the candidates.
func assetPick(ctx context.Context, scope, role, rank string) pick {
	where := []string{
		scope,
		"a2.role = ?",
		"a2.blob_hash IS NOT NULL",
		"a2.missing_since IS NULL",
	}
	args := []any{role}
	if frag, fargs := guestAssetFilterCtx(ctx, "a2.source_class"); frag != "" {
		where = append(where, frag)
		args = append(args, fargs...)
	}
	order := "a2.id"
	if rank != "" {
		order = rank + ", a2.id"
	}
	return pick{
		sql: `(SELECT a2.id FROM assets a2 JOIN editions e2 ON e2.id = a2.edition_id
			WHERE ` + strings.Join(where, " AND ") + `
			ORDER BY ` + order + ` LIMIT 1)`,
		args: args,
	}
}

// cardJoins are the LEFT JOINs that fetch a work's artwork and primary asset
// beside the work row, and cardColumns the columns they contribute — in the
// order scanCard reads them. Kept together so the two cannot drift.
//
// When an embed is not requested the join is replaced by NULL literals of the
// same arity: the scanner then has one shape, and a listing that asked for
// nothing extra costs nothing extra.
const (
	artworkColumns  = `art.id, art.blob_hash, art.mime`
	backdropColumns = `bd.id, bd.blob_hash, bd.mime`
	primaryColumns  = `pa.id, pa.edition_id, pa.blob_hash, COALESCE(pa.mime, pb.mime), pb.size, pp.duration_seconds, pp.bitrate_bps, pp.streams`
	nullArtwork     = `NULL, NULL, NULL`
	nullPrimary     = `NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL`
)

// cardEmbeds says which browse projections a card read should resolve. A
// struct rather than positional booleans because a third embed made the call
// sites unreadable — `cardQuery(ctx, true, false, true)` says nothing.
type cardEmbeds struct {
	artwork, backdrop, primary bool
}

// cardQuery assembles the SELECT/FROM half of a card read over `works`.
//
// The returned args are the picker bindings, which come BEFORE any WHERE
// bindings the caller appends: SQLite binds positionally in textual order,
// and the pickers live in the join clauses.
func cardQuery(ctx context.Context, with cardEmbeds) (string, []any) {
	cols := prefixed(workColumns, "works") + ", works.created_at"
	from := ` FROM works`
	var args []any
	if with.artwork {
		p := artworkPick(ctx, "works.id")
		cols += ", " + artworkColumns
		from += ` LEFT JOIN assets art ON art.id = ` + p.sql
		args = append(args, p.args...)
	} else {
		cols += ", " + nullArtwork
	}
	if with.primary {
		p := primaryPick(ctx, "works.id")
		cols += ", " + primaryColumns
		from += primaryJoins(p)
		args = append(args, p.args...)
	} else {
		cols += ", " + nullPrimary
	}
	if with.backdrop {
		p := backdropPick(ctx, "works.id")
		cols += ", " + backdropColumns
		from += ` LEFT JOIN assets bd ON bd.id = ` + p.sql
		args = append(args, p.args...)
	} else {
		cols += ", " + nullArtwork
	}
	return `SELECT ` + cols + from, args
}

// primaryJoins are the three LEFT JOINs that resolve a picked primary asset
// (alias pa) with its blob (pb) and probe (pp). Shared with the search reads.
func primaryJoins(p pick) string {
	return ` LEFT JOIN assets pa ON pa.id = ` + p.sql +
		` LEFT JOIN blobs pb ON pb.hash = pa.blob_hash` +
		` LEFT JOIN blob_probes pp ON pp.blob_hash = pa.blob_hash`
}

// scanPrimary reads the primaryColumns into a ref, or nil when the pick found
// nothing. dests are the scanner's destinations, in primaryColumns order.
type primaryScan struct {
	id, edition, blob, mime sql.NullString
	size, bitrate           sql.NullInt64
	duration                sql.NullFloat64
	streams                 sql.NullString
}

func (p *primaryScan) dests() []any {
	return []any{&p.id, &p.edition, &p.blob, &p.mime, &p.size, &p.duration, &p.bitrate, &p.streams}
}

func (p *primaryScan) ref() *PrimaryAssetRef {
	if !p.id.Valid || !p.blob.Valid {
		return nil
	}
	out := &PrimaryAssetRef{
		AssetID: p.id.String, EditionID: p.edition.String, BlobHash: p.blob.String,
		MIME: nullString(p.mime), Size: nullInt(p.size), ContentURL: blobContentURL(p.blob.String),
		PictureFacts: pictureFacts(p.bitrate, p.streams),
	}
	if p.duration.Valid {
		d := p.duration.Float64
		out.DurationSeconds = &d
	}
	return out
}

// artworkScan is scanPrimary's sibling for artworkColumns.
type artworkScan struct{ id, blob, mime sql.NullString }

func (a *artworkScan) dests() []any { return []any{&a.id, &a.blob, &a.mime} }

func (a *artworkScan) ref() *ArtworkRef {
	if !a.id.Valid || !a.blob.Valid {
		return nil
	}
	return &ArtworkRef{AssetID: a.id.String, BlobHash: a.blob.String, MIME: nullString(a.mime), ContentURL: blobContentURL(a.blob.String)}
}

// cardRow is one scanned card: the work, the raw created_at the recent-first
// cursor keys on (re-rendering a parsed time can differ from the stored text,
// and a keyset boundary must be the stored text), and the three embeds.
type cardRow struct {
	Work
	createdRaw string
	artwork    *ArtworkRef
	backdrop   *ArtworkRef
	primary    *PrimaryAssetRef
}

func scanCard(rows interface{ Scan(...any) error }) (cardRow, error) {
	var c cardRow
	var artID, artBlob, artMIME sql.NullString
	var bdID, bdBlob, bdMIME sql.NullString
	var pa primaryScan
	extra := []any{&c.createdRaw, &artID, &artBlob, &artMIME}
	extra = append(extra, pa.dests()...)
	extra = append(extra, &bdID, &bdBlob, &bdMIME)
	work, err := scanWork(appendedScan{rows: rows, extra: extra})
	if err != nil {
		return cardRow{}, err
	}
	c.Work = work
	if artID.Valid && artBlob.Valid {
		c.artwork = &ArtworkRef{
			AssetID:    artID.String,
			BlobHash:   artBlob.String,
			MIME:       nullString(artMIME),
			ContentURL: blobContentURL(artBlob.String),
			Sizes:      artworkSizesURL(work.ID, artBlob.String, "artwork"),
		}
	}
	if bdID.Valid && bdBlob.Valid {
		c.backdrop = &ArtworkRef{
			AssetID:    bdID.String,
			BlobHash:   bdBlob.String,
			MIME:       nullString(bdMIME),
			ContentURL: blobContentURL(bdBlob.String),
			Sizes:      artworkSizesURL(work.ID, bdBlob.String, "backdrop"),
		}
	}
	c.primary = pa.ref()
	return c, nil
}

// blobContentURL is the ordinary byte route for a blob (ADR-0013) — the same
// URL StartPlaybackResponse.ContentURL hands out, so a client has one way to
// fetch bytes whatever read pointed it at them.
func blobContentURL(hash string) string {
	return httpapi.APIPrefix + "/blobs/" + hash + "/content"
}

// BrowseWorksRequest is the intent behind GET /works (ADR-0075): a filtered,
// sorted, paged listing of the catalog, with the browse embeds a caller asked
// for. Its fields are already parsed and validated — the HTTP door reads them
// off the query string, the MCP door off the tool arguments — so this is the
// ONE place the card query is assembled and neither door reimplements the
// filters, the sort or the keyset.
type BrowseWorksRequest struct {
	ContentType string
	LibraryID   string
	// Query is a substring matched against the normalised sort_title.
	Query string
	// Artist and Author are the ADR-0075 grouping facets — an exact match on the
	// attribute the scanner wrote, which the grouping reads hand back as the key.
	Artist string
	Author string
	Year   *int64
	// YearFrom and YearTo bound an inclusive range.
	YearFrom *int64
	YearTo   *int64
	// Recent switches the sort to (created_at DESC, id DESC); the default is
	// (sort_title, id). The two keyset orders live under different cursor
	// collections, so a cursor from one is refused on the other.
	Recent bool
	// Cursor is the decoded keyset position (arity 2), nil for the first page.
	Cursor []string
	Limit  int
	// IncludeArtwork, IncludeBackdrop and IncludePrimary add the poster, the
	// backdrop and the playable file to each card (ADR-0075, ADR-0122). No embed
	// set renders plain Work rows.
	IncludeArtwork  bool
	IncludeBackdrop bool
	IncludePrimary  bool
}

// BrowseWorksResult is one page of the catalog: the cards, each carrying the
// embeds the caller asked for, and the opaque cursor for the next page (empty
// on the last). A caller that asked for no embed reads Cards[i].Work.
type BrowseWorksResult struct {
	Cards      []WorkCard
	NextCursor string
}

// BrowseWorks runs the catalog listing behind GET /works and the MCP
// browse_library tool (ADR-0075), so the two doors cannot drift. The guest
// boundary rides the context: a Guest's cards carry no vault poster and no
// vault file, because the artwork and primary picks filter on source_class.
func (a *API) BrowseWorks(ctx context.Context, req BrowseWorksRequest) (BrowseWorksResult, error) {
	head, args := cardQuery(ctx, cardEmbeds{artwork: req.IncludeArtwork, backdrop: req.IncludeBackdrop, primary: req.IncludePrimary})
	where := []string{"1 = 1"}
	if req.ContentType != "" {
		where = append(where, "works.content_type = ?")
		args = append(args, req.ContentType)
	}
	if req.LibraryID != "" {
		// "Works with something of theirs in this library". Expressed as EXISTS
		// rather than a join so that a work with twenty assets in the library is
		// one row, not twenty.
		where = append(where, `EXISTS (SELECT 1 FROM editions e
			JOIN assets a ON a.edition_id = e.id
			WHERE e.work_id = works.id AND a.library_id = ?)`)
		args = append(args, req.LibraryID)
	}
	if req.Query != "" {
		where = append(where, `works.sort_title LIKE ? ESCAPE '\'`)
		args = append(args, likePattern(req.Query))
	}
	if req.Year != nil {
		where = append(where, "works.year = ?")
		args = append(args, *req.Year)
	}
	if req.YearFrom != nil {
		where = append(where, "works.year >= ?")
		args = append(args, *req.YearFrom)
	}
	if req.YearTo != nil {
		where = append(where, "works.year <= ?")
		args = append(args, *req.YearTo)
	}
	if req.Artist != "" {
		where = append(where, "json_extract(works.attributes, '$.artist') = ?")
		args = append(args, req.Artist)
	}
	if req.Author != "" {
		where = append(where, "json_extract(works.attributes, '$.author') = ?")
		args = append(args, req.Author)
	}
	collection := "works"
	order := ` ORDER BY works.sort_title ASC, works.id ASC`
	if req.Recent {
		collection = "works-recent"
		order = ` ORDER BY works.created_at DESC, works.id DESC`
		if req.Cursor != nil {
			where = append(where, "(works.created_at, works.id) < (?, ?)")
			args = append(args, req.Cursor[0], req.Cursor[1])
		}
	} else if req.Cursor != nil {
		where = append(where, "(works.sort_title, works.id) > (?, ?)")
		args = append(args, req.Cursor[0], req.Cursor[1])
	}
	args = append(args, req.Limit+1)

	//nolint:gosec // the query is assembled only from the literal fragments above; every value is bound
	stmt := head + ` WHERE ` + strings.Join(where, " AND ") + order + ` LIMIT ?`

	//nolint:gosec // see above: literal fragments only, every value bound
	rows, err := a.reader.QueryContext(ctx, stmt, args...)
	if err != nil {
		return BrowseWorksResult{}, err
	}
	defer func() { _ = rows.Close() }()

	var cards []cardRow
	for rows.Next() {
		card, err := scanCard(rows)
		if err != nil {
			return BrowseWorksResult{}, err
		}
		cards = append(cards, card)
	}
	if err := rows.Err(); err != nil {
		return BrowseWorksResult{}, err
	}

	// The cursor is derived from the cards: the recent order keys on the stored
	// created_at text, which only the card row carries (re-rendering a parsed
	// time can differ from the stored text, and a keyset boundary must be the
	// stored text).
	next := ""
	if len(cards) > req.Limit {
		cards = cards[:req.Limit]
		last := cards[len(cards)-1]
		if req.Recent {
			next = encodeCursor(collection, last.createdRaw, last.ID)
		} else {
			next = encodeCursor(collection, last.SortTitle, last.ID)
		}
	}
	out := make([]WorkCard, 0, len(cards))
	for _, c := range cards {
		out = append(out, WorkCard{
			Work:         c.Work,
			Artwork:      embed[ArtworkRef]{included: req.IncludeArtwork, value: c.artwork},
			Backdrop:     embed[ArtworkRef]{included: req.IncludeBackdrop, value: c.backdrop},
			PrimaryAsset: embed[PrimaryAssetRef]{included: req.IncludePrimary, value: c.primary},
		})
	}
	return BrowseWorksResult{Cards: out, NextCursor: next}, nil
}

// artworkSizesURL returns the thumbnail redirect URLs for all supported bucket
// sizes for a given work (ADR-0109). Each value is the redirect URL for that
// work's face (route is "artwork" or "backdrop") with ?size=N&v=<blobHash>
// appended; the client follows the 307 to receive either the derived thumbnail
// or the original while derivation is pending. The `v` parameter carries the
// source blob hash so Android image caches treat a changed poster as a new URL;
// the server accepts and ignores it.
func artworkSizesURL(workID, blobHash, route string) map[string]string {
	base := httpapi.APIPrefix + "/works/" + workID + "/" + route
	out := make(map[string]string, len(thumbnail.Buckets))
	for _, b := range thumbnail.Buckets {
		s := strconv.Itoa(b)
		out[s] = base + "?size=" + s + "&v=" + blobHash
	}
	return out
}

// getWorkArtwork answers a work's poster by REDIRECTING to its blob.
//
// It is a redirect and not a second byte route on purpose. The blob route is
// the one contract for bytes (ADR-0013), and its cache headers — immutable, a
// year — are correct only because the URL is the hash. A work's poster can
// change (a rescan finds a better one), so a URL keyed by the work must not
// carry those headers; a short private max-age here and the immutable ones on
// the target give a client both. 307 rather than 302 so a HEAD stays a HEAD.
//
// When ?size=N is present the node acts as a thumbnail cache (ADR-0109): if
// the derived thumbnail is ready it redirects to the thumb blob; if the source
// is undecodable it falls back to the original; otherwise it enqueues a
// derivation job and redirects to the original with Cache-Control: no-store so
// the client retries. Only the buckets 256, 512 and 1024 are valid; anything
// else is a 400.
//
// The guest boundary (ADR-0074) is enforced by artworkPick, which filters vault
// assets from its result — the blob is NULL for a Guest on a vault work, and
// the !blob.Valid check returns 404 before thumbnail logic runs.
func (a *API) getWorkArtwork(w http.ResponseWriter, r *http.Request) {
	a.redirectToFace(w, r, artworkPick(r.Context(), "works.id"), "the work has no artwork")
}

// getWorkBackdrop is getWorkArtwork for the work's backdrop (ADR-0122): the same
// redirect, the same `?size=` thumbnail cache, over backdropPick — so a work with
// a poster and no backdrop answers 404 here while /artwork still answers 307.
// The two faces are two routes because a client must be able to ask for one
// without being handed the other.
func (a *API) getWorkBackdrop(w http.ResponseWriter, r *http.Request) {
	a.redirectToFace(w, r, backdropPick(r.Context(), "works.id"), "the work has no backdrop")
}

// redirectToFace is the shared body of the artwork and backdrop redirects: it
// resolves the pick for the work in the path and 307s to the blob (or its
// thumbnail), or answers 404 with `missing` as the detail when the pick finds
// nothing.
func (a *API) redirectToFace(w http.ResponseWriter, r *http.Request, p pick, missing string) {
	id := chi.URLParam(r, "id")
	args := append(p.args, id)
	var blob sql.NullString
	//nolint:gosec // the query is assembled only from the literal fragments above; every value is bound
	err := a.reader.QueryRowContext(r.Context(),
		`SELECT art.blob_hash FROM works LEFT JOIN assets art ON art.id = `+p.sql+
			` WHERE works.id = ?`, args...).Scan(&blob)
	if err != nil {
		a.fail(w, r, "work", err)
		return
	}
	if !blob.Valid {
		// Distinct from the unknown-work 404 in its detail: "add a poster"
		// and "you asked for the wrong thing" are different answers.
		httpapi.Fail(w, r, problem.NotFound(missing))
		return
	}

	// Thumbnail redirect (ADR-0109): only runs when ?size= is present.
	if sizeStr := r.URL.Query().Get("size"); sizeStr != "" {
		size, convErr := strconv.Atoi(sizeStr)
		if convErr != nil || !thumbnail.ValidBucket(size) {
			httpapi.Fail(w, r, problem.BadRequest(
				fmt.Sprintf("size must be one of 256, 512, 1024; got %q", sizeStr)))
			return
		}
		status, thumbHash, statusErr := a.catalog.ThumbnailStatus(r.Context(), blob.String, size, thumbnail.Recipe)
		if statusErr != nil {
			a.fail(w, r, "thumbnail", statusErr)
			return
		}
		switch status {
		case catalog.ThumbnailStatusReady:
			// Derived thumbnail exists: redirect to the thumb blob.
			w.Header().Set("Cache-Control", "private, max-age=300")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.Redirect(w, r, blobContentURL(thumbHash), http.StatusTemporaryRedirect)
			return
		case catalog.ThumbnailStatusUndecodable:
			// Source cannot be thumbnailed: fall back to the original blob.
			w.Header().Set("Cache-Control", "private, max-age=300")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.Redirect(w, r, blobContentURL(blob.String), http.StatusTemporaryRedirect)
			return
		default:
			// Not yet derived: enqueue the derivation job idempotently, then
			// redirect to the original so the client has something to render
			// while the worker catches up. no-store prevents the client from
			// caching this response and missing the ready redirect later.
			if _, enqErr := a.jobs.Enqueue(r.Context(), jobs.EnqueueOptions{
				Type:      thumbnail.JobType,
				Payload:   thumbnail.Payload{SourceHash: blob.String, Bucket: size},
				DedupeKey: thumbnail.DedupeKey(blob.String, size),
			}); enqErr != nil {
				a.fail(w, r, "thumbnail", enqErr)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			http.Redirect(w, r, blobContentURL(blob.String), http.StatusTemporaryRedirect)
			return
		}
	}

	w.Header().Set("Cache-Control", "private, max-age=300")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.Redirect(w, r, blobContentURL(blob.String), http.StatusTemporaryRedirect)
}

// parseInclude reads a comma-separated `include` list against a closed set.
// An unknown name is a 400 for the same reason an unknown filter value is:
// silently ignoring `include=artwrok` hands a client a page with no posters
// and no explanation.
func parseInclude(r *http.Request, allowed ...string) (map[string]bool, error) {
	out := map[string]bool{}
	raw := strings.TrimSpace(r.URL.Query().Get("include"))
	if raw == "" {
		return out, nil
	}
	for _, name := range strings.Split(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		ok := false
		for _, a := range allowed {
			if name == a {
				ok = true
				break
			}
		}
		if !ok {
			return nil, fmt.Errorf("include must name only %s, not %q", strings.Join(allowed, ", "), name)
		}
		out[name] = true
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Groupings: artists, authors (ADR-0075)
// ---------------------------------------------------------------------------

// GroupSummary is one artist (or author): a grouping over works keyed by the
// name the identifier wrote into `attributes`, not an entity. The albums (or
// books) are `GET /works?content_type=…&artist=<name>` (or `author=`).
type GroupSummary struct {
	Name      string `json:"name"`
	WorkCount int64  `json:"work_count"`
	// Artwork is the poster of the group's first work (by year, then title) —
	// an album cover standing in for the artist, a book cover for the author —
	// or null when none of them has one the caller may see.
	Artwork *ArtworkRef `json:"artwork"`
}

// ListGroupedRequest is a parsed grouping query: a substring filter on the
// name, a decoded keyset cursor (arity 1, on the lower-cased name), and a
// limit. Both doors fill it — the HTTP door from the query string, MCP from
// the tool arguments.
type ListGroupedRequest struct {
	Query  string
	Cursor []string
	Limit  int
}

// ListGrouped pages the distinct non-empty values of one attribute across the
// works of one content type, with a count and a representative poster — the
// intent behind GET /artists and GET /authors and the MCP list_artists /
// list_authors tools (ADR-0075), so the two doors cannot drift. attr and
// contentType are package-chosen (artist/music, author/book); collection names
// the cursor scope so a works cursor is refused. The grouping is a CTE so the
// representative-artwork pick runs once per GROUP, not once per work.
func (a *API) ListGrouped(ctx context.Context, attr, contentType, collection string, req ListGroupedRequest) ([]GroupSummary, string, error) {
	// The representative work: the group's first by year then title, whose
	// poster stands in for the group. Its id feeds the ordinary artwork pick.
	rep := `(SELECT w2.id FROM works w2 WHERE w2.content_type = ?
		AND json_extract(w2.attributes, '$.` + attr + `') = g.name
		ORDER BY w2.year, w2.sort_title, w2.id LIMIT 1)`
	art := artworkPick(ctx, rep)

	where := []string{"w.content_type = ?", "name IS NOT NULL", "trim(name) <> ''"}
	args := []any{contentType}
	if req.Query != "" {
		where = append(where, `lower(name) LIKE ? ESCAPE '\'`)
		args = append(args, strings.ToLower(likePattern(req.Query)))
	}
	having := "1 = 1"
	if req.Cursor != nil {
		having = "lower(name) > ?"
		args = append(args, req.Cursor[0])
	}
	// Bind order follows textual order: the CTE's WHERE/HAVING, then the
	// representative subquery's content type, then the artwork pick.
	args = append(args, contentType)
	args = append(args, art.args...)
	args = append(args, req.Limit+1)

	//nolint:gosec // attr is one of two package literals; every value is bound
	stmt := `WITH g AS (
			SELECT json_extract(w.attributes, '$.` + attr + `') AS name, COUNT(*) AS n
			FROM works w
			WHERE ` + strings.Join(where, " AND ") + `
			GROUP BY name HAVING ` + having + `
		)
		SELECT g.name, g.n, ` + artworkColumns + `
		FROM g LEFT JOIN assets art ON art.id = ` + art.sql + `
		ORDER BY lower(g.name), g.name LIMIT ?`

	rows, err := a.reader.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()

	var groups []GroupSummary
	for rows.Next() {
		var g GroupSummary
		var as artworkScan
		if err := rows.Scan(append([]any{&g.Name, &g.WorkCount}, as.dests()...)...); err != nil {
			return nil, "", err
		}
		g.Artwork = as.ref()
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	p := newPage(groups, req.Limit,
		func(g GroupSummary) []string { return []string{strings.ToLower(g.Name)} }, collection)
	return p.Items, p.NextCursor, nil
}

// listGrouped is the HTTP shell over ListGrouped for GET /artists and /authors.
func (a *API) listGrouped(attr, contentType, collection string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, err := parseQuery(r, collection, 1)
		if err != nil {
			httpapi.Fail(w, r, problem.BadRequest(err.Error()))
			return
		}
		items, next, err := a.ListGrouped(r.Context(), attr, contentType, collection, ListGroupedRequest{
			Query: r.URL.Query().Get("q"), Cursor: q.cursor, Limit: q.limit,
		})
		if err != nil {
			a.fail(w, r, collection, err)
			return
		}
		a.write(w, r, http.StatusOK, page[GroupSummary]{Items: items, NextCursor: next})
	}
}
