//go:build integration

package pgfx_test

import (
	"os"
	"testing"
)

func TestDocumentationExamples(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	tests := []struct {
		name string
		run  func()
	}{
		{name: "row", run: ExampleFetchRow},
		{name: "rows", run: ExampleFetchRows},
		{name: "value", run: ExampleFetchValue},
		{name: "values", run: ExampleFetchValues},
		{name: "optional row", run: ExampleFetchOptionalRow},
		{name: "page", run: ExampleFetchPage},
		{name: "cursor", run: ExampleFetchCursor},
		{name: "batch", run: ExampleQueueValues},
		{name: "transactional batch", run: ExampleQueueExecOne},
		{name: "transaction", run: ExampleBeginValue},
		{name: "savepoint", run: Example_nestedTransaction},
		{name: "metrics", run: ExampleWithQueryMetrics},
		{name: "fallback", run: ExampleReadWithFallback},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.run()
		})
	}
}
