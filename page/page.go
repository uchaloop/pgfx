package page

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
)

const maxExpressionCapacity = 24

// ErrBounds reports a nonpositive limit or page number, a negative offset,
// or overflow during conversion from a page number.
var ErrBounds = errors.New("invalid page bounds")

// ErrSort reports an unknown sort key.
var ErrSort = errors.New("invalid sort key")

// Bounds specifies LIMIT and OFFSET. For dynamic ORDER BY use [Order.Spec].
type Bounds struct {
	Limit  int64
	Offset int64

	order         string
	isSortInvalid bool
}

// Key is one requested sort key. K is usually a string or the application's
// own string-based enum type.
type Key[K comparable] struct {
	Name   K
	IsDesc bool
}

// Sortable maps request sort keys to trusted SQL expressions. Only these
// expressions reach the ORDER BY clause; request values never do.
type Sortable[K comparable] map[K]string

// Order stores the default order and both directions for each allowed key.
// It is safe to share between concurrent requests.
type Order[K comparable] struct {
	fields       Sortable[K]
	tie          string
	orders       map[Key[K]]string
	defaultOrder string
	width        int
}

// MappedOrder translates domain terms into SQL order keys.
// Construct it with [MakeMappedOrder].
type MappedOrder[K comparable, T any] struct {
	order Order[K]
	key   func(T) (K, bool)
}

// MakeBounds converts a 1-based page number and a page size into LIMIT/OFFSET
// values. It returns [ErrBounds] for nonpositive inputs or offset overflow.
// The caller supplies defaults and enforces any maximum page size.
func MakeBounds(number, limit int64) (Bounds, error) {
	if number < 1 || limit < 1 {
		return Bounds{}, ErrBounds
	}

	if number-1 > math.MaxInt64/limit {
		return Bounds{}, ErrBounds
	}

	return Bounds{Limit: limit, Offset: (number - 1) * limit}, nil
}

// OrderBy validates the bounds and returns the trusted order, or an empty
// string for queries with a fixed ORDER BY. FetchPage calls it automatically.
func (b Bounds) OrderBy() (string, error) {
	if b.Limit < 1 || b.Offset < 0 {
		return "", ErrBounds
	}

	if b.isSortInvalid {
		return "", ErrSort
	}

	return b.order, nil
}

// MakeMappedOrder prepares a stable order for domain terms. It applies the
// same rules as [Sortable.WithTie] and panics if key is nil. A shared key
// function must be safe for concurrent use.
func MakeMappedOrder[T any, K comparable](fields Sortable[K], tie string, key func(T) (K, bool)) MappedOrder[K, T] {
	o := fields.WithTie(tie)
	if key == nil {
		panic("nil sort adapter")
	}

	return MappedOrder[K, T]{order: o, key: key}
}

// OrderBy returns the expression list for ORDER BY, without the keyword, for
// example "o.partner_name DESC, o.id DESC". Keys are applied in order, including repetitions.
//
// tie must uniquely identify each result row and never be NULL. It makes
// ordering deterministic within a snapshot. The tie uses the last direction
// or ASC for an empty list. An exact match in the requested expressions
// suppresses the extra tie column.
//
// An unknown key returns an error matching ErrSort. NULL
// placement follows PostgreSQL defaults: last for ASC, first for DESC. The
// direction is appended to the mapped expression, so an expression must not
// end with NULLS FIRST or NULLS LAST. To keep NULLs last in both directions,
// map the key to "(expr IS NULL), expr". Use IS NOT NULL to keep them first.
func (s Sortable[K]) OrderBy(keys []Key[K], tie string) (string, error) {
	if len(strings.TrimSpace(tie)) == 0 {
		return "", errors.New("sort tie is empty")
	}

	order, invalid := buildOrder(s, tie, 0, keys, unpack[K])
	if invalid >= 0 {
		return "", fmt.Errorf("%w: %v", ErrSort, keys[invalid].Name)
	}

	return order, nil
}

func unpack[K comparable](k Key[K]) (K, bool) { return k.Name, k.IsDesc }

// WithTie freezes the mapping and prepares the default and single-key orders.
// Supply trusted expressions and a unique, non-null tie column as in [Sortable.OrderBy].
// Later changes to s have no effect. WithTie panics for an empty map,
// a blank tie column or a blank expression.
func (s Sortable[K]) WithTie(tie string) Order[K] {
	if len(s) == 0 || len(strings.TrimSpace(tie)) == 0 {
		panic("WithTie requires sort fields and a unique tie column")
	}

	orders := make(map[Key[K]]string, 2*len(s))
	width := 0
	for name, expr := range s {
		width = max(width, len(expr))
		if len(strings.TrimSpace(expr)) == 0 {
			panic("empty sort expression")
		}

		for _, isDesc := range [...]bool{false, true} {
			key := Key[K]{Name: name, IsDesc: isDesc}
			direction := " ASC"
			if isDesc {
				direction = " DESC"
			}

			if expr == tie {
				orders[key] = expr + direction
			} else {
				orders[key] = expr + direction + ", " + tie + direction
			}
		}
	}

	return Order[K]{
		fields:       maps.Clone(s),
		orders:       orders,
		tie:          tie,
		defaultOrder: tie + " ASC",
		width:        min(width, maxExpressionCapacity),
	}
}

// Spec selects an exact key without parsing or normalizing it. It returns
// [Bounds] even for an unknown key. [Bounds.OrderBy] reports [ErrSort]
// for that key when limit and offset are valid. FetchPage checks before SQL.
// The caller chooses the default field and enforces any maximum page size.
func (o Order[K]) Spec(limit, offset int64, field K, isDesc bool) Bounds {
	order, ok := o.orders[Key[K]{Name: field, IsDesc: isDesc}]

	return Bounds{
		Limit:         limit,
		Offset:        offset,
		order:         order,
		isSortInvalid: !ok,
	}
}

// SpecMany resolves multiple keys in priority order. Empty keys select the
// unique tie column ascending. A single key reuses its prepared order.
func (o Order[K]) SpecMany(limit, offset int64, keys []Key[K]) Bounds {
	if len(keys) == 1 {
		return o.Spec(limit, offset, keys[0].Name, keys[0].IsDesc)
	}
	if len(keys) == 0 {
		return Bounds{Limit: limit, Offset: offset, order: o.defaultOrder, isSortInvalid: o.fields == nil}
	}

	return specMany(o, limit, offset, keys, unpack[K])
}

// SpecMany maps each domain term exactly once in request order, including
// terms after an unknown field. Empty terms select the ascending tie column.
// For a zero MappedOrder, [Bounds.OrderBy] returns [ErrSort] for valid bounds.
func (m MappedOrder[K, T]) SpecMany(limit, offset int64, terms []T) Bounds {
	if m.key == nil {
		return Bounds{Limit: limit, Offset: offset, isSortInvalid: true}
	}
	if len(terms) == 1 {
		field, isDesc := m.key(terms[0])

		return m.order.Spec(limit, offset, field, isDesc)
	}
	if len(terms) == 0 {
		return m.order.SpecMany(limit, offset, nil)
	}

	return specMany(m.order, limit, offset, terms, m.key)
}

func specMany[K comparable, T any](o Order[K], limit, offset int64, terms []T, key func(T) (K, bool)) Bounds {
	order, invalid := buildOrder(o.fields, o.tie, o.width, terms, key)

	return Bounds{Limit: limit, Offset: offset, order: order, isSortInvalid: invalid >= 0}
}

func buildOrder[K comparable, T any](
	fields Sortable[K],
	tie string,
	width int,
	terms []T,
	key func(T) (K, bool),
) (string, int) {
	var b strings.Builder

	isTieIncluded := false
	direction := " ASC"
	invalid := -1
	for i, t := range terms {
		field, isDesc := key(t)
		if invalid >= 0 {
			continue
		}

		expr, ok := fields[field]
		if !ok || (width == 0 && len(strings.TrimSpace(expr)) == 0) {
			invalid = i

			continue
		}

		if i == 0 {
			b.Grow(len(tie) + len(" DESC") + len(terms)*(width+len(" DESC, ")))
		} else {
			b.WriteString(", ")
		}

		isTieIncluded = isTieIncluded || expr == tie
		direction = " ASC"
		if isDesc {
			direction = " DESC"
		}

		b.WriteString(expr)
		b.WriteString(direction)
	}

	if invalid >= 0 {
		return "", invalid
	}
	if !isTieIncluded {
		if len(terms) > 0 {
			b.WriteString(", ")
		}

		b.WriteString(tie)
		b.WriteString(direction)
	}

	return b.String(), -1
}
