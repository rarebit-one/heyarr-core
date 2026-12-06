package resources

import (
	"database/sql"
	"net/http"
	"strings"

	httpapi "github.com/rarebit-one/heyarr-core/internal/api/http"
	"github.com/rarebit-one/heyarr-core/internal/api/problem"
)

// ---------------------------------------------------------------------------
// Replicas
// ---------------------------------------------------------------------------

const replicaColumns = `blob_hash, peer_id, state, bytes_present, verified_at, reported_at, updated_at`

func scanReplica(row interface{ Scan(...any) error }) (Replica, error) {
	var rep Replica
	var verified, reported sql.NullString
	var updated string
	if err := row.Scan(&rep.BlobHash, &rep.PeerID, &rep.State, &rep.BytesPresent,
		&verified, &reported, &updated); err != nil {
		return Replica{}, err
	}
	rep.VerifiedAt = parseNullTime(verified)
	rep.ReportedAt = parseNullTime(reported)
	rep.UpdatedAt = parseTime(updated)
	return rep, nil
}

// listReplicas pages by the table's own primary key, (blob_hash, peer_id),
// which is unique by construction.
func (a *API) listReplicas(w http.ResponseWriter, r *http.Request) {
	q, err := parseQuery(r, "replicas", 2)
	if err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}
	state, err := oneOf(r, "state", "present", "pending", "corrupt", "missing")
	if err != nil {
		httpapi.Fail(w, r, problem.BadRequest(err.Error()))
		return
	}

	where := []string{"1 = 1"}
	args := []any{}
	if state != "" {
		where = append(where, "state = ?")
		args = append(args, state)
	}
	if peer := r.URL.Query().Get("peer_id"); peer != "" {
		where = append(where, "peer_id = ?")
		args = append(args, peer)
	}
	if hash := r.URL.Query().Get("blob_hash"); hash != "" {
		where = append(where, "blob_hash = ?")
		args = append(args, hash)
	}
	if q.cursor != nil {
		where = append(where, "(blob_hash, peer_id) > (?, ?)")
		args = append(args, q.cursor[0], q.cursor[1])
	}
	args = append(args, q.limit+1)

	//nolint:gosec // the query is assembled only from the literal fragments above; every value is bound
	stmt := `SELECT ` + replicaColumns + ` FROM replicas WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY blob_hash ASC, peer_id ASC LIMIT ?`

	rows, err := a.reader.QueryContext(r.Context(), stmt, args...)
	if err != nil {
		a.fail(w, r, "replica", err)
		return
	}
	defer func() { _ = rows.Close() }()

	var replicas []Replica
	for rows.Next() {
		rep, err := scanReplica(rows)
		if err != nil {
			a.fail(w, r, "replica", err)
			return
		}
		replicas = append(replicas, rep)
	}
	if err := rows.Err(); err != nil {
		a.fail(w, r, "replica", err)
		return
	}
	a.write(w, r, http.StatusOK, newPage(replicas, q.limit,
		func(x Replica) []string { return []string{x.BlobHash, x.PeerID} }, "replicas"))
}
