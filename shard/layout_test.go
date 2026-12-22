package shard_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/shard"
)

func makeLayout(
	t testing.TB,
	version int64,
	buckets int,
	nodes string,
	ranges string,
) *shard.Layout {
	t.Helper()

	layout, err := shard.MakeLayout(shard.LayoutConfig{
		Version: version,
		Buckets: buckets,
		Nodes:   parseNodes(t, nodes),
		Ranges:  parseRanges(t, ranges),
	})
	require.NoError(t, err)

	return layout
}

func parseNodes(t testing.TB, text string) []shard.NodeSpec {
	t.Helper()

	var nodes []shard.NodeSpec

	for item := range strings.SplitSeq(text, ";") {
		var node shard.NodeSpec

		require.NoError(t, node.UnmarshalText([]byte(item)))

		nodes = append(nodes, node)
	}

	return nodes
}

func parseRanges(t testing.TB, text string) []shard.RangeSpec {
	t.Helper()

	var ranges []shard.RangeSpec

	for item := range strings.SplitSeq(text, ";") {
		var spec shard.RangeSpec

		require.NoError(t, spec.UnmarshalText([]byte(item)))

		ranges = append(ranges, spec)
	}

	return ranges
}

func TestNodeSpecText(t *testing.T) {
	var node shard.NodeSpec

	require.NoError(t, node.UnmarshalText([]byte("node3:node3|node3-replica-1")))

	require.Equal(t, "node3", node.Shard)
	require.Equal(t, "node3", node.Primary)
	require.Equal(t, []string{"node3-replica-1"}, node.Replicas)

	text, err := node.MarshalText()
	require.NoError(t, err)
	require.Equal(t, "node3:node3|node3-replica-1", string(text))

	for _, bad := range []string{"node3:", ":x", "node3"} {
		assert.Error(t, new(shard.NodeSpec).UnmarshalText([]byte(bad)))
	}
}

func TestRangeSpecText(t *testing.T) {
	var migrating shard.RangeSpec

	require.NoError(t, migrating.UnmarshalText([]byte("node2>node3:512-600")))

	require.Equal(t, "node2", migrating.Shard)
	require.Equal(t, "node3", migrating.Target)
	require.Equal(t, "512-600", migrating.Buckets.String())

	var active shard.RangeSpec

	require.NoError(t, active.UnmarshalText([]byte("node1:0-340")))
	require.Len(t, active.Target, 0)

	text, err := migrating.MarshalText()
	require.NoError(t, err)
	require.Equal(t, "node2>node3:512-600", string(text))

	for _, bad := range []string{"node1:", ":0-3", "node1", "a>:0-3"} {
		assert.Error(t, new(shard.RangeSpec).UnmarshalText([]byte(bad)))
	}
}

func TestLayoutConfigEnvShape(t *testing.T) {
	layout := makeLayout(t, 1, 1024, "node3:node3|node3-replica-1;node1:node1", "node1:0-511;node3:512-1023")

	assert.Equal(t, []string{"node1", "node3"}, layout.Shards())
}

func TestMakeLayout(t *testing.T) {
	layout := makeLayout(t, 7, 1024, "node1:node1;node2:node2;node3:node3", "node1:0-511;node2>node3:512-1023")

	require.EqualValues(t, 7, layout.Version())
	assert.EqualValues(t, 1024, layout.Buckets())
}

func TestMakeLayoutRejectsUnnamedNode(t *testing.T) {
	layout, err := shard.MakeLayout(shard.LayoutConfig{
		Buckets: 1,
		Nodes: []shard.NodeSpec{
			{Shard: "a", Primary: "primary"},
			{Primary: "spare"},
		},
		Ranges: parseRanges(t, "a:0"),
	})
	require.ErrorIs(t, err, shard.ErrLayout)
	assert.Nil(t, layout)
}

func TestMakeLayoutErrors(t *testing.T) {
	_, err := shard.MakeLayout(shard.LayoutConfig{
		Buckets: 16,
		Nodes: append(
			parseNodes(t, "node1:node1;node2:node2;node3:node3|node3;node1:node9"),
			shard.NodeSpec{Shard: "node4"},
		),
		Ranges: parseRanges(t, "node1:0-5;node2:4-9;node2>node2:10-11;node1>node8:12-13"),
	})
	require.ErrorIs(t, err, shard.ErrLayout)

	for _, want := range []string{
		"14-15",
		"overlap",
		"node8",
		"node2 to itself",
		"node4",
		"node1 is repeated",
		"node3 twice",
	} {
		assert.Contains(t, err.Error(), want)
	}
}

func TestLayoutRejectsEmptyReplica(t *testing.T) {
	for _, node := range []string{"a:primary|", "a:primary|replica1||replica2"} {
		cfg := shard.LayoutConfig{
			Buckets: 1,
			Nodes:   parseNodes(t, node),
			Ranges:  parseRanges(t, "a:0"),
		}
		err := cfg.Validate()
		require.ErrorIs(t, err, shard.ErrLayout)
		require.ErrorContains(t, err, "empty replica")
	}
}

func TestLayoutRejectsEmptySourceBeforeOverlappingRange(t *testing.T) {
	ranges := parseRanges(t, "a:0")
	invalid := shard.RangeSpec{Target: "a", Buckets: ranges[0].Buckets}
	cfg := shard.LayoutConfig{
		Buckets: 1,
		Nodes:   parseNodes(t, "a:primary"),
		Ranges:  []shard.RangeSpec{invalid, ranges[0]},
	}
	err := cfg.Validate()
	require.ErrorIs(t, err, shard.ErrLayout)
	require.ErrorContains(t, err, "empty source shard")
}

func TestMakeLayoutRejectsReservedNames(t *testing.T) {
	_, err := shard.MakeLayout(shard.LayoutConfig{
		Buckets: 1,
		Nodes:   []shard.NodeSpec{{Shard: "a,b", Primary: "m"}},
		Ranges:  []shard.RangeSpec{{Shard: "a,b"}},
	})
	require.ErrorIs(t, err, shard.ErrLayout)
	assert.Contains(t, err.Error(), "a,b")
}

func TestValidateTransition(t *testing.T) {
	const nodes = "node1:node1;node2:node2;node3:node3"

	active := makeLayout(t, 1, 4, nodes, "node1:0-3")
	migrating := makeLayout(t, 2, 4, nodes, "node1:0-1;node1>node2:2-3")
	moved := makeLayout(t, 3, 4, nodes, "node1:0-1;node2:2-3")
	jumped := makeLayout(t, 2, 4, nodes, "node1:0-1;node2:2-3")
	retargeted := makeLayout(t, 3, 4, nodes, "node1:0-1;node1>node3:2-3")
	resized := makeLayout(t, 2, 8, nodes, "node1:0-7")

	tests := []struct {
		name          string
		current, next *shard.Layout
		errContains   string
		isAllowed     bool
	}{
		{
			name:      "unchanged",
			current:   active,
			next:      active,
			isAllowed: true,
		},
		{
			name:      "start migrating",
			current:   active,
			next:      migrating,
			isAllowed: true,
		},
		{
			name:      "finish migrating",
			current:   migrating,
			next:      moved,
			isAllowed: true,
		},
		{
			name:      "roll back",
			current:   migrating,
			next:      active,
			isAllowed: true,
		},
		{name: "jump", current: active, next: jumped, errContains: "2-3"},
		{name: "retarget", current: migrating, next: retargeted},
		{name: "resize", current: active, next: resized},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := shard.ValidateTransition(tt.current, tt.next)
			if tt.isAllowed {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, shard.ErrLayout)
			if len(tt.errContains) != 0 {
				assert.ErrorContains(t, err, tt.errContains)
			}
		})
	}
}

func TestLayoutConfigValidate(t *testing.T) {
	invalid := shard.LayoutConfig{Buckets: 4, Nodes: parseNodes(t, "a:a"), Ranges: parseRanges(t, "a:0-1")}

	_, errMake := shard.MakeLayout(invalid)
	errValidate := invalid.Validate()

	require.ErrorIs(t, errMake, shard.ErrLayout)
	require.ErrorIs(t, errValidate, shard.ErrLayout)

	require.Equal(t, errMake.Error(), errValidate.Error())

	valid := shard.LayoutConfig{Buckets: 4, Nodes: parseNodes(t, "a:a"), Ranges: parseRanges(t, "a:0-3")}
	require.NoError(t, valid.Validate())

	_, err := shard.MakeLayout(valid)
	require.NoError(t, err)
}

func TestLayoutConfigJSONShape(t *testing.T) {
	var cfg shard.LayoutConfig

	require.NoError(t, json.Unmarshal([]byte(`{"version":7,"buckets":4,"nodes":["a:a"],"ranges":["a:0-3"]}`), &cfg))

	layout, err := shard.MakeLayout(cfg)
	require.NoError(t, err)
	assert.EqualValues(t, 7, layout.Version())
	assert.Equal(t, 4, layout.Buckets())
	assert.Equal(t, []string{"a"}, layout.Shards())

	router := makeRouter(t, makeDBs(t, defaultBreaker, "a"), layout)
	for _, key := range []int64{0, 3} {
		route, err := router.Route(key)
		require.NoError(t, err)
		assert.EqualValues(t, key, route.Bucket)
		assert.Equal(t, []string{"a"}, shardNames(route.Writes))
	}
}

func TestLayoutLimitsAndIdentity(t *testing.T) {
	const maxBuckets = 1 << 20

	layout := makeLayout(t, 1, maxBuckets, "b:b", "b:0-1048575")
	require.Equal(t, maxBuckets, layout.Buckets())
	_, err := shard.MakeLayout(shard.LayoutConfig{Buckets: maxBuckets + 1})
	require.ErrorIs(t, err, shard.ErrLayout)
	_, err = shard.MakeLayout(shard.LayoutConfig{Buckets: 1, Nodes: make([]shard.NodeSpec, 1<<16)})
	require.ErrorContains(t, err, "65535")

	before := makeLayout(t, 1, 1, "b:b", "b:0")
	after := makeLayout(t, 2, 1, "a:a;b:b", "b:0")
	require.NoError(t, shard.ValidateTransition(before, after))
	require.ErrorIs(t, shard.ValidateTransition(before, makeLayout(t, 2, 1, "a:a", "a:0")), shard.ErrLayout)
}

func TestLayoutInvalidCoverage(t *testing.T) {
	tests := []struct {
		name, ranges, want string
		isSingle           bool
	}{
		{name: "outside", ranges: "a:0,2,4,6,8", want: "outside", isSingle: true},
		{name: "unknown", ranges: "ghost:0;ghost:0", want: "unknown shard ghost"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layout, err := shard.MakeLayout(shard.LayoutConfig{
				Buckets: 2,
				Nodes:   parseNodes(t, "a:a"),
				Ranges:  parseRanges(t, tt.ranges),
			})
			require.Nil(t, layout)
			require.ErrorIs(t, err, shard.ErrLayout)
			require.ErrorContains(t, err, tt.want)
			require.NotContains(t, err.Error(), "not assigned")
			require.NotContains(t, err.Error(), "overlap")
			if tt.isSingle {
				require.Equal(t, 1, strings.Count(err.Error(), tt.want))
			}
		})
	}
}
