package resources

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/rarebit-one/heyarr-core/internal/api/paging"
)

// Pagination is keyset, never OFFSET, with an opaque cursor; internal/api/paging
// holds the codec, the limits and the envelope, shared with the collections
// served outside this package (the peer list, internal/api/trust). The
// wrappers below keep this package's call sites as they were.

// encodeCursor renders a position in a collection; see paging.EncodeCursor.
func encodeCursor(collection string, key ...string) string {
	return paging.EncodeCursor(collection, key...)
}

// maxLimit is the largest page a collection serves; see paging.MaxLimit.
const maxLimit = paging.MaxLimit

// query holds the parsed collection parameters.
type query struct {
	limit  int
	cursor []string
}

// parseQuery reads limit and cursor. Unknown filter values are a 400 rather
// than being ignored (see oneOf).
func parseQuery(r *http.Request, collection string, cursorArity int) (query, error) {
	return parseQueryWithMax(r, collection, cursorArity, maxLimit)
}

func parseQueryWithMax(r *http.Request, collection string, cursorArity, pageMax int) (query, error) {
	q, err := paging.Parse(r, collection, cursorArity, pageMax)
	return query{limit: q.Limit, cursor: q.Cursor}, err
}

// oneOf validates a filter against a closed set; see paging.OneOf.
func oneOf(r *http.Request, name string, allowed ...string) (string, error) {
	return paging.OneOf(r, name, allowed...)
}

// parseIntFilter reads an optional integer filter. Absent is nil; present and
// not an integer is a 400, for the reason oneOf gives — a client that asked
// for year=2O16 believes the unfiltered answer it would otherwise get.
func parseIntFilter(r *http.Request, name string) (*int64, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return nil, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%s must be an integer, not %q", name, v)
	}
	return &n, nil
}

// page is the envelope every collection returns; see paging.Page.
type page[T any] = paging.Page[T]

// newPage trims the sentinel row and derives the cursor; see paging.NewPage.
func newPage[T any](rows []T, limit int, key func(T) []string, collection string) page[T] {
	return paging.NewPage(rows, limit, key, collection)
}

// likePattern turns a user substring into a LIKE pattern, escaping the
// wildcards so that a search for "100%" is a search for "100%" rather than for
// everything.
func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

// marshal renders a response body; see paging.Marshal.
func marshal(v any) ([]byte, error) {
	return paging.Marshal(v)
}
