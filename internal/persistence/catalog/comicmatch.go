package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/events"
)

// RecordComicFilenameMatch records filename evidence bound to the current blob.
// It is not verification of the archive's contents or embedded metadata.
func (c *Catalog) RecordComicFilenameMatch(ctx context.Context, workID, assetID, hash string) error {
	var pending []events.Event
	err := c.db.InTx(ctx, func(tx *sql.Tx) error {
		var attrs, name, workKey string
		var previous sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT w.attributes,coalesce(a.filename,''),json_extract(w.attributes,'$.comic_matched_blob'),w.work_key
		FROM works w JOIN editions e ON e.work_id=w.id JOIN assets a ON a.edition_id=e.id
		WHERE w.id=? AND w.work_key LIKE 'comic-issue:%' AND a.id=? AND a.blob_hash=? AND a.role='primary'`, workID, assetID, hash).Scan(&attrs, &name, &previous, &workKey)
		if err != nil {
			return fmt.Errorf("catalog: comic match does not name current asset bytes: %w", err)
		}
		target, marked, err := identification.ParseComicIssueTarget(attrs)
		if err != nil || !marked || !identification.ComicIssueMatchesFile(target, name) {
			return fmt.Errorf("catalog: comic file does not identify the target")
		}
		key, keyErr := identification.ComicIssueKey(target)
		if keyErr != nil || key != workKey {
			return fmt.Errorf("catalog: comic identity is inconsistent")
		}
		if previous.Valid && previous.String == hash {
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE works SET attributes=json_set(attributes,'$.comic_matched_blob',?,'$.comic_match_method','filename'), updated_at=? WHERE id=?`, hash, c.clock.Now().UTC().Format(timestampFormat), workID)
		if err != nil {
			return err
		}
		e, err := c.events.EmitTx(ctx, tx, events.TypeWorkUpdated, "work", workID, map[string]any{"work_id": workID, "fields": []string{"comic_matched_blob", "comic_match_method"}, "comic_match_method": "filename"})
		if err != nil {
			return err
		}
		pending = append(pending, e)
		return nil
	})
	if err != nil {
		return err
	}
	c.events.Publish(pending...)
	return nil
}
