package page_test

import (
	"fmt"

	"github.com/uchaloop/pgfx/page"
)

func ExampleSortable_OrderBy() {
	type sortField string

	const (
		sortName  sortField = "name"
		sortPrice sortField = "price"
	)

	sortable := page.Sortable[sortField]{
		sortName:  "p.name",
		sortPrice: "p.price",
	}

	order, err := sortable.OrderBy(
		[]page.Key[sortField]{{Name: sortName, IsDesc: true}},
		"p.id",
	)
	if err != nil {
		panic(err)
	}

	fmt.Println(order)
	// Output: p.name DESC, p.id DESC
}

func ExampleMakeBounds() {
	bounds, err := page.MakeBounds(3, 20)
	if err != nil {
		panic(err)
	}

	fmt.Println(bounds.Limit, bounds.Offset)
	// Output: 20 40
}

func ExampleMakeMappedOrder() {
	type term struct {
		Field  string
		IsDesc bool
	}

	fields := page.Sortable[string]{"price": "p.price", "name": "p.name"}
	mapped := page.MakeMappedOrder(fields, "p.id", func(t term) (string, bool) {
		return t.Field, t.IsDesc
	})
	bounds := mapped.SpecMany(
		20,
		0,
		[]term{
			{Field: "price", IsDesc: true},
			{Field: "name"},
		},
	)
	order, err := bounds.OrderBy()
	if err != nil {
		panic(err)
	}

	fmt.Println(order)
	// Output: p.price DESC, p.name ASC, p.id ASC
}
