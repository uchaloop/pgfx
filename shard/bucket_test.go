package shard_test

import (
	"encoding/json"
	"math"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/shard"
)

func TestModuloBuckets(t *testing.T) {
	buckets := shard.MakeModuloBuckets[int64](1024)

	tests := []struct {
		key  int64
		want int
	}{
		{key: 0, want: 0},
		{key: 1025, want: 1},
		{key: -1, want: 1023},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, buckets.Bucket(tt.key))
	}

	for _, key := range []int64{math.MinInt64, math.MaxInt64} {
		got := buckets.Bucket(key)
		assert.GreaterOrEqual(t, got, 0)
		assert.Less(t, got, 1024)
	}

	assert.EqualValues(t, 1024, buckets.Count())
}

func TestModuloBucketsRejectsNarrow(t *testing.T) {
	if strconv.IntSize <= 32 {
		t.Skip("bucket count must exceed the int32 range")
	}

	count := int64(1) << 40
	require.Panics(t, func() {
		shard.MakeModuloBuckets[int32](int(count))
	})
}

func TestStringBucketsStable(t *testing.T) {
	buckets := shard.MakeStringBuckets[string](1024)

	require.EqualValues(t, 805, buckets.Bucket(""))

	assert.EqualValues(t, 482, buckets.Bucket("tenant-42"))
}

func TestParseBucketSet(t *testing.T) {
	set, err := shard.ParseBucketSet("512-600, 0-170,171-200,777")
	require.NoError(t, err)

	require.Equal(t, "0-200,512-600,777", set.String())

	require.True(t, set.Contains(200))
	require.True(t, set.Contains(777))
	require.False(t, set.Contains(201))

	empty, err := shard.ParseBucketSet("")
	require.NoError(t, err)
	assert.Len(t, empty.Ranges(), 0)
}

func TestParseBucketSetErrors(t *testing.T) {
	for _, text := range []string{"5-1", "-3", "a-b", "1-"} {
		_, err := shard.ParseBucketSet(text)
		require.Error(t, err)
	}
}

func TestBucketSetText(t *testing.T) {
	set, err := shard.ParseBucketSet("512-600,0-200,777")
	require.NoError(t, err)

	data, err := json.Marshal(struct{ S shard.BucketSet }{S: set})
	require.NoError(t, err)
	require.Equal(t, `{"S":"0-200,512-600,777"}`, string(data))

	var decoded struct{ S shard.BucketSet }

	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, set.String(), decoded.S.String())
}

func TestBucketSetMaxInt(t *testing.T) {
	set, err := shard.ParseBucketSet("0-" + strconv.Itoa(math.MaxInt) + ",1-2,3-4")
	require.NoError(t, err)
	require.Len(t, set.Ranges(), 1)
	require.True(t, set.Contains(100))
	assert.True(t, set.Contains(math.MaxInt))
}
