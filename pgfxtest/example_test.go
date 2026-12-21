package pgfxtest_test

import (
	"testing"

	"github.com/uchaloop/pgfx/pgfxtest"
)

func ExamplePool() {
	test := func(t *testing.T) {
		pool := pgfxtest.Pool(t)
		if err := pool.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	_ = test
}
