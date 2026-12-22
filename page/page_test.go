package page_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/page"
)

type sortTerm struct {
	field  string
	isDesc bool
}

func TestMakeBounds(t *testing.T) {
	tests := []struct {
		name   string
		number int64
		size   int64
		want   page.Bounds
	}{
		{
			name:   "first",
			number: 1,
			size:   20,
			want:   page.Bounds{Limit: 20},
		},
		{
			name:   "third",
			number: 3,
			size:   20,
			want:   page.Bounds{Limit: 20, Offset: 40},
		},
		{
			name:   "largest",
			number: math.MaxInt64/10 + 1,
			size:   10,
			want:   page.Bounds{Limit: 10, Offset: math.MaxInt64 / 10 * 10},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := page.MakeBounds(tt.number, tt.size)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMakeBoundsRejectsInput(t *testing.T) {
	tests := []struct {
		name   string
		number int64
		size   int64
	}{
		{name: "zero page", size: 20},
		{name: "zero size", number: 1},
		{name: "negative", number: -1, size: 5},
		{name: "negative size", number: 1, size: -5},
		{name: "overflow", number: math.MaxInt64/10 + 2, size: 10},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := page.MakeBounds(tt.number, tt.size)
			require.ErrorIs(t, err, page.ErrBounds)
			assert.Equal(t, (page.Bounds{}), got)
		})
	}
}

func TestBoundsOrderBy(t *testing.T) {
	fields := page.Sortable[string]{"name": "u.name"}
	first := fields.WithTie("u.id")
	fields["name"] = "a.name"
	second := fields.WithTie("a.id")
	tests := []struct {
		name   string
		bounds page.Bounds
		want   string
		err    error
	}{
		{
			name:   "fixed",
			bounds: page.Bounds{Limit: 2},
			want:   "",
			err:    nil,
		},
		{
			name:   "first snapshot",
			bounds: first.Spec(1, 0, "name", true),
			want:   "u.name DESC, u.id DESC",
			err:    nil,
		},
		{
			name:   "second snapshot",
			bounds: second.Spec(1, 0, "name", false),
			want:   "a.name ASC, a.id ASC",
			err:    nil,
		},
		{
			name:   "unknown",
			bounds: first.Spec(1, 0, "name:desc", false),
			want:   "",
			err:    page.ErrSort,
		},
		{
			name:   "case sensitive",
			bounds: first.Spec(1, 0, "Name", false),
			want:   "",
			err:    page.ErrSort,
		},
		{
			name:   "invalid bounds first",
			bounds: first.Spec(0, 0, "unknown", false),
			want:   "",
			err:    page.ErrBounds,
		},
		{
			name:   "unconfigured",
			bounds: page.Order[string]{}.Spec(1, 0, "name", false),
			want:   "",
			err:    page.ErrSort,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := tt.bounds.OrderBy()
			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOrderBy(t *testing.T) {
	sortable := page.Sortable[string]{
		"officeID": "o.id",
		"name":     "o.partner_name",
	}

	tests := []struct {
		name string
		keys []page.Key[string]
		want string
	}{
		{
			name: "duplicate",
			keys: []page.Key[string]{{Name: "name"}, {Name: "name", IsDesc: true}},
			want: "o.partner_name ASC, o.partner_name DESC, o.id DESC",
		},
		{name: "default", want: "o.id ASC"},
		{name: "ascending", keys: []page.Key[string]{{Name: "name"}}, want: "o.partner_name ASC, o.id ASC"},
		{
			name: "descending",
			keys: []page.Key[string]{{Name: "name", IsDesc: true}},
			want: "o.partner_name DESC, o.id DESC",
		},
		{name: "tie key", keys: []page.Key[string]{{Name: "officeID", IsDesc: true}}, want: "o.id DESC"},
		{
			name: "tie key first",
			keys: []page.Key[string]{{Name: "officeID", IsDesc: true}, {Name: "name"}},
			want: "o.id DESC, o.partner_name ASC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sortable.OrderBy(tt.keys, "o.id")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestOrderByRejectsKeys(t *testing.T) {
	sortable := page.Sortable[string]{"name": "o.partner_name", "blank": "  "}

	tests := []struct {
		name string
		keys []page.Key[string]
	}{
		{name: "blank expression", keys: []page.Key[string]{{Name: "blank"}}},
		{name: "unknown", keys: []page.Key[string]{{Name: "missing"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sortable.OrderBy(tt.keys, "o.id")
			require.ErrorIs(t, err, page.ErrSort)
			assert.Contains(t, err.Error(), tt.keys[len(tt.keys)-1].Name)
		})
	}
}

func TestOrderByRequiresTie(t *testing.T) {
	_, err := page.Sortable[string]{}.OrderBy(nil, "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, page.ErrSort)
}

func TestOrderByNamedKey(t *testing.T) {
	type field string

	const createdAt field = "createdAt"

	got, err := page.Sortable[field]{createdAt: "created_at"}.OrderBy(
		[]page.Key[field]{{Name: createdAt, IsDesc: true}},
		"id",
	)
	require.NoError(t, err)
	assert.Equal(t, "created_at DESC, id DESC", got)
}

func TestOrderSpec(t *testing.T) {
	type field string

	fields := page.Sortable[field]{"productID": "p.id", "price": "p.price"}
	pagination := fields.WithTie("p.id")
	fields["price"] = "changed"
	tests := []struct {
		field  field
		isDesc bool
		want   string
	}{
		{field: "price", isDesc: true, want: "p.price DESC, p.id DESC"},
		{field: "price", isDesc: false, want: "p.price ASC, p.id ASC"},
		{field: "productID", isDesc: true, want: "p.id DESC"},
		{field: "productID", isDesc: false, want: "p.id ASC"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			t.Parallel()
			spec := pagination.Spec(10, 20, tt.field, tt.isDesc)
			order, err := spec.OrderBy()
			require.NoError(t, err)
			require.EqualValues(t, 10, spec.Limit)
			require.EqualValues(t, 20, spec.Offset)
			assert.Equal(t, tt.want, order)
		})
	}
}

func TestOrderInvalidConfiguration(t *testing.T) {
	tests := []struct {
		fields page.Sortable[string]
		tie    string
	}{
		{fields: nil, tie: "id"},
		{fields: page.Sortable[string]{"id": "id"}, tie: " "},
		{fields: page.Sortable[string]{"id": " "}, tie: "id"},
	}

	for _, tt := range tests {
		func() {
			defer func() {
				assert.NotNil(t, recover())
			}()
			tt.fields.WithTie(tt.tie)
		}()
	}
}

func mapTerm(term sortTerm) (string, bool) { return term.field, term.isDesc }

func TestMakeMappedOrderInvalidConfig(t *testing.T) {
	t.Parallel()

	fields := page.Sortable[string]{"a": "p.a"}

	require.Panics(t, func() { page.MakeMappedOrder[sortTerm](fields, "p.id", nil) })
	require.Panics(t, func() { page.MakeMappedOrder(fields, " ", mapTerm) })
	require.Panics(t, func() { page.MakeMappedOrder(nil, "p.id", mapTerm) })
}

func TestSpecMany(t *testing.T) {
	fields := page.Sortable[string]{"a": "p.a", "b": "p.b"}
	order := page.MakeMappedOrder(fields, "p.id", mapTerm)
	fields["b"] = "changed"
	terms := []sortTerm{{field: "a", isDesc: false}, {field: "b", isDesc: true}}
	got, err := order.SpecMany(10, 20, terms).OrderBy()
	require.NoError(t, err)
	require.Equal(t, "p.a ASC, p.b DESC, p.id DESC", got)
	got, err = order.SpecMany(10, 20, []sortTerm{{field: "a", isDesc: false}, {field: "a", isDesc: true}}).OrderBy()
	require.NoError(t, err)
	require.Equal(t, "p.a ASC, p.a DESC, p.id DESC", got)
	for _, bad := range [][]sortTerm{
		{{field: "missing", isDesc: false}},
		{{field: "a", isDesc: false}, {field: "missing", isDesc: true}},
	} {
		_, err := order.SpecMany(10, 0, bad).OrderBy()
		assert.ErrorIs(t, err, page.ErrSort)
	}
}

func TestZeroOrder(t *testing.T) {
	var (
		order  page.Order[string]
		mapped page.MappedOrder[string, sortTerm]
	)

	for _, count := range []int{0, 1, 2} {
		keys := make([]page.Key[string], count)
		terms := make([]sortTerm, count)
		for _, bounds := range []page.Bounds{order.SpecMany(10, 0, keys), mapped.SpecMany(10, 0, terms)} {
			sql, err := bounds.OrderBy()
			require.ErrorIs(t, err, page.ErrSort)
			require.Empty(t, sql)
		}
		_, err := mapped.SpecMany(0, -1, terms).OrderBy()
		require.ErrorIs(t, err, page.ErrBounds)
	}
}

func TestMappedOrderCalls(t *testing.T) {
	fields := page.Sortable[string]{"id": "p.id", "name": "p.name"}
	tests := []struct {
		name  string
		terms []string
		want  string
		err   error
	}{
		{name: "empty", want: "p.id ASC"},
		{name: "one", terms: []string{"name"}, want: "p.name ASC, p.id ASC"},
		{name: "repeated", terms: []string{"id", "name", "name"}, want: "p.id ASC, p.name ASC, p.name ASC"},
		{name: "first", terms: []string{"missing", "name", "id"}, err: page.ErrSort},
		{name: "middle", terms: []string{"name", "missing", "id", "other", "name"}, err: page.ErrSort},
		{name: "last", terms: []string{"id", "missing"}, err: page.ErrSort},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string

			order := page.MakeMappedOrder(fields, "p.id", func(name string) (string, bool) {
				calls = append(calls, name)

				return name, false
			})
			sql, err := order.SpecMany(10, 0, tt.terms).OrderBy()
			require.ErrorIs(t, err, tt.err)
			require.Equal(t, tt.want, sql)
			require.Equal(t, tt.terms, calls)
		})
	}
}

func TestOrderFirstInvalidKey(t *testing.T) {
	fields := page.Sortable[string]{"id": "p.id", "blank": " "}
	keys := []page.Key[string]{{Name: "id"}, {Name: "blank"}, {Name: "missing"}}
	sql, err := fields.OrderBy(keys, "p.id")
	require.ErrorIs(t, err, page.ErrSort)
	require.EqualError(t, err, "invalid sort key: blank")
	require.Empty(t, sql)
}

func TestConcurrentOrder(t *testing.T) {
	expr := "coalesce(" + strings.Repeat("p.price, ", 32) + "0)"
	fields := page.Sortable[string]{"a": "p.a", "b": expr, "id": "p.id"}
	order := fields.WithTie("p.id")
	mapped := page.MakeMappedOrder(fields, "p.id", mapTerm)
	clear(fields)
	keys := []page.Key[string]{
		{Name: "a"},
		{Name: "b", IsDesc: true},
		{Name: "a"},
		{Name: "a"},
		{Name: "b", IsDesc: true},
	}
	terms := make([]sortTerm, len(keys))
	for i, k := range keys {
		terms[i] = sortTerm{field: k.Name, isDesc: k.IsDesc}
	}
	want := "p.a ASC, " + expr + " DESC, p.a ASC, p.a ASC, " + expr + " DESC, p.id DESC"
	for i := range 8 {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			for range 64 {
				sql, err := order.SpecMany(10, 20, keys).OrderBy()
				require.NoError(t, err)
				require.Equal(t, want, sql)
				sql, err = mapped.SpecMany(10, 20, terms).OrderBy()
				require.NoError(t, err)
				require.Equal(t, want, sql)
			}
		})
	}
}

func BenchmarkOrderSpec(b *testing.B) {
	pagination := page.Sortable[string]{"price": "p.price"}.WithTie("p.id")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := pagination.Spec(20, 40, "price", true).OrderBy(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSpecMany(b *testing.B) {
	fields := page.Sortable[string]{"price": "p.price", "name": "p.name", "created": "p.created_at"}
	order := fields.WithTie("p.id")
	mapped := page.MakeMappedOrder(fields, "p.id", mapTerm)
	names := []string{"price", "name", "created"}
	for _, count := range []int{0, 1, 2, 4, 5, 10} {
		keys := make([]page.Key[string], count)
		terms := make([]sortTerm, count)
		for i := range keys {
			field := names[i%len(names)]
			keys[i] = page.Key[string]{Name: field, IsDesc: i%2 == 0}
			terms[i] = sortTerm{field: field, isDesc: i%2 == 0}
		}

		tests := []struct {
			name string
			spec func() page.Bounds
		}{
			{name: "keys", spec: func() page.Bounds { return order.SpecMany(10, 20, keys) }},
			{name: "mapped", spec: func() page.Bounds { return mapped.SpecMany(10, 20, terms) }},
		}
		for _, tt := range tests {
			name := fmt.Sprintf("%s/%d", tt.name, count)
			b.Run(name+"/serial", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := tt.spec().OrderBy(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(name+"/parallel", func(b *testing.B) {
				b.ReportAllocs()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if _, err := tt.spec().OrderBy(); err != nil {
							b.Error(err)

							return
						}
					}
				})
			})
		}
	}
}
