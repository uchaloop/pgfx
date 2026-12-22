//go:build ignore

package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCheckFile(t *testing.T) {
	const (
		ref      = "# TestRead\n"
		plain    = ref + "Scenario: read\n"
		steps    = "Given data\nWhen read\nThen done\n"
		outline  = ref + "Scenario Outline: read <key>\nGiven <key>\nWhen read\nThen <second result>\n"
		examples = outline + "Examples:\n"
		header   = examples + "| second result | key |\n"
		valid    = header + "| | value |\n"
	)

	tests := []struct {
		name string
		data string
		want string
	}{
		{name: "plain", data: plain + steps},
		{name: "multiple pairs", data: plain + steps + "And saved\nWhen read again\nAnd checked\nThen done"},
		{name: "outline", data: strings.ReplaceAll(valid, "\n", "\r\n")},
		{name: "comparisons", data: strings.Replace(valid, "Given", "Given x < 10 and y <= 3 and z <> 1\nAnd", 1)},
		{name: "early result", data: plain + "Then early\n" + steps, want: "3: expected When"},
		{name: "no When", data: plain + "Given data\nThen early\nWhen read\nThen done", want: "4: expected When"},
		{name: "unfinished", data: plain + steps + "When again", want: "6: incomplete"},
		{name: "boundary", data: plain + "Given data\n" + plain + steps, want: "3: incomplete"},
		{name: "repeated result", data: plain + steps + "Then again", want: "6: expected When"},
		{name: "repeated setup", data: plain + steps + "Given again", want: "6: unexpected Given"},
		{name: "leading and", data: plain + "And first\n" + steps, want: "3: expected Given"},
		{name: "unknown step", data: plain + steps + "Wen again", want: "6: unknown step"},
		{name: "plain examples", data: plain + steps + "Examples:", want: "6: unexpected Examples"},
		{name: "no examples", data: outline, want: "2: missing Examples"},
		{name: "no header", data: examples, want: "6: missing Examples header"},
		{name: "no data", data: header, want: "6: missing Examples data"},
		{name: "short row", data: header + "|1|", want: "8: expected 2 columns, got 1"},
		{name: "long row", data: header + "|1|2|3|", want: "8: expected 2 columns, got 3"},
		{name: "open row", data: header + "|1|2", want: "8: expected an Examples table row"},
		{name: "second table", data: valid + "Examples:", want: "9: expected an Examples table row"},
		{name: "duplicate", data: examples + "|key|key|", want: "7: unknown or duplicate"},
		{name: "blank", data: examples + "|key| |", want: "7: unknown or duplicate"},
		{name: "case", data: examples + "|Key|second result|", want: "7: unknown or duplicate"},
		{name: "missing", data: examples + "|key|", want: "7: missing columns: second result"},
		{name: "extra", data: examples + "|key|second result|other|", want: "7: unknown or duplicate"},
		{name: "open placeholder", data: strings.Replace(valid, "<key>", "<key", 1), want: "2: invalid placeholder"},
		{name: "extra bracket", data: strings.Replace(valid, "<key>", "<key>>", 1), want: "2: invalid placeholder"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			covered := make(map[string]bool)
			count, err := checkFile(tt.data, map[string]string{"TestRead": "test"}, covered)
			if len(tt.want) != 0 {
				require.ErrorContains(t, err, tt.want)

				return
			}

			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.True(t, covered["TestRead"])
		})
	}
}
