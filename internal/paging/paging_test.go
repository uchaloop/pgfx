package paging

import (
	"context"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/page"
)

type queryRecorder struct {
	values [][]any
}

func (q *queryRecorder) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	_, values, err := args[0].(pgx.QueryRewriter).RewriteQuery(ctx, nil, sql, nil)
	if err != nil {
		return nil, err
	}
	q.values = append(q.values, append([]any(nil), values...))

	return nil, io.EOF
}

func TestLazyPreparation(t *testing.T) {
	const query = "SELECT id FROM items WHERE tenant = @tenant"

	args := pgx.NamedArgs{"tenant": 1}
	fetchPage := LazyPage[int](query, args, page.Bounds{Limit: 2, Offset: 3})
	fetchCursor := LazyCursor(query, args, 2, func(id int) int { return id })
	recorder := new(queryRecorder)
	for _, tenant := range []int{7, 8} {
		args["tenant"] = tenant
		_, _, err := fetchPage(t.Context(), recorder)
		require.ErrorIs(t, err, io.EOF)
		_, _, _, err = fetchCursor(t.Context(), recorder)
		require.ErrorIs(t, err, io.EOF)
	}
	wantPage := []any{7, int64(2), int64(3)}
	wantCursor := []any{7, int64(3)}
	require.Equal(t, [][]any{wantPage, wantCursor, wantPage, wantCursor}, recorder.values)
}
