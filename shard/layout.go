package shard

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/uchaloop/validate"
)

var _ validate.Validator = LayoutConfig{}

const (
	reservedChars = ":|>;,"
	maxBuckets    = 1 << 20
	maxShards     = 1<<16 - 1
)

// ErrLayout reports an invalid layout, a bucket outside the layout, or a
// forbidden transition between layouts.
var ErrLayout = errors.New("invalid shard layout")

// NodeSpec is the composition of one shard: its name, the pgfx connection name
// of its primary and the connection names of its replicas. Its text form is
// "shard:primary|replica-1|replica-2".
type NodeSpec struct {
	Shard    string
	Primary  string
	Replicas []string
}

// RangeSpec assigns buckets to a shard. With a Target the buckets are migrating
// from Shard to Target: writes go to both, reads come from Shard. Its text form
// is "shard:buckets" or "source>target:buckets", for example "node2>node3:512-600".
type RangeSpec struct {
	Shard   string
	Target  string
	Buckets BucketSet
}

// LayoutConfig declares SHARDS_* keys for an unnamed confmaker v3 registration.
// A layout supports up to 1,048,576 buckets and 65,535 shards.
// Ranges must cover every bucket exactly once, including during migration.
// Nodes and ranges are JSON arrays of strings decoded by [NodeSpec.UnmarshalText]
// and [RangeSpec.UnmarshalText]. For example, in a shell:
//
//	export SHARDS_VERSION=7
//	export SHARDS_BUCKETS=4
//	export SHARDS_NODES='["a:a-primary|a-replica","b:b-primary"]'
//	export SHARDS_RANGES='["a:0-1","a>b:2","b:3"]'
type LayoutConfig struct {
	// Version increases with every published layout; Router.Update refuses an
	// equal or lower version.
	Version int64 `json:"version" yaml:"version" env:"SHARDS_VERSION" envDoc:"Layout version; must grow with every published layout."`

	// Buckets is fixed at creation and must be between 1 and 1,048,576.
	Buckets int `json:"buckets" yaml:"buckets" env:"SHARDS_BUCKETS" envDoc:"Number of buckets; never changes once data is written."`

	// Nodes lists up to 65,535 shards and their connections.
	Nodes []NodeSpec `json:"nodes" yaml:"nodes" env:"SHARDS_NODES" envDoc:"JSON array of shard:primary|replica strings."`

	// Ranges assigns every bucket to a shard, or to a source and a target.
	Ranges []RangeSpec `json:"ranges" yaml:"ranges" env:"SHARDS_RANGES" envDoc:"JSON array of shard:buckets or source>target:buckets strings."`
}

type placement struct {
	source string
	target string
}

type shardID uint16

type bucketPlacement struct {
	source shardID
	target shardID
}

// Layout is an immutable, validated layout.
type Layout struct {
	version    int64
	nodes      []NodeSpec
	placements []bucketPlacement
}

// MakeLayout checks size limits before allocating the placement table.
// It checks nodes in shard name order and joins failures under ErrLayout.
// Coverage checks run only when all sources exist and ranges fit the table.
// An invalid migration target does not prevent gap and overlap checks.
func MakeLayout(cfg LayoutConfig) (*Layout, error) {
	var problems []error

	if cfg.Buckets < 1 || cfg.Buckets > maxBuckets {
		return nil, fmt.Errorf(
			"%w: buckets must be positive and at most %d, got %d",
			ErrLayout,
			maxBuckets,
			cfg.Buckets,
		)
	}

	if len(cfg.Nodes) > maxShards {
		return nil, fmt.Errorf("%w: at most %d shards allowed", ErrLayout, maxShards)
	}

	nodes := slices.Clone(cfg.Nodes)
	slices.SortFunc(nodes, func(a, b NodeSpec) int { return strings.Compare(a.Shard, b.Shard) })

	ids := make(map[string]shardID, len(nodes))
	owners := make(map[string]string)

	for index, node := range nodes {
		if len(node.Shard) == 0 {
			problems = append(problems, errors.New("empty shard name"))
		}

		problems = append(problems, checkName(node.Shard))

		if _, isRepeated := ids[node.Shard]; isRepeated {
			problems = append(problems, fmt.Errorf("shard %s is repeated", node.Shard))

			continue
		}

		nodes[index].Replicas = slices.Clone(node.Replicas)
		ids[node.Shard] = shardID(index + 1)

		for i, connection := range append([]string{node.Primary}, node.Replicas...) {
			if len(connection) == 0 {
				if i == 0 {
					problems = append(problems, fmt.Errorf("shard %s has no primary", node.Shard))
				} else {
					problems = append(
						problems,
						fmt.Errorf("shard %s has an empty replica name at position %d", node.Shard, i),
					)
				}

				continue
			}

			problems = append(problems, checkName(connection))

			switch owner, isUsed := owners[connection]; {
			case !isUsed:
				owners[connection] = node.Shard
			case owner == node.Shard:
				problems = append(problems, fmt.Errorf("shard %s lists connection %s twice", node.Shard, connection))
			default:
				problems = append(problems, fmt.Errorf(
					"connection %s is used by shards %s and %s",
					connection,
					owner,
					node.Shard,
				))
			}
		}
	}

	canPlace := true
	for _, spec := range cfg.Ranges {
		issues, ok := checkRange(spec, ids, cfg.Buckets)
		problems = append(problems, issues...)
		canPlace = canPlace && ok
	}

	if !canPlace {
		return nil, fmt.Errorf("%w: %w", ErrLayout, errors.Join(problems...))
	}

	placements := make([]bucketPlacement, cfg.Buckets)
	for _, spec := range cfg.Ranges {
		entry := bucketPlacement{source: ids[spec.Shard], target: ids[spec.Target]}

		var overlaps []BucketRange

		for _, bucketRange := range spec.Buckets.ranges {
			for bucket := bucketRange.From; bucket <= bucketRange.To; bucket++ {
				if placements[bucket].source != 0 {
					overlaps = addRange(overlaps, bucket)

					continue
				}

				placements[bucket] = entry
			}
		}

		if len(overlaps) != 0 {
			problems = append(
				problems,
				fmt.Errorf(
					"range %s: buckets %s overlap another range",
					spec.description(),
					BucketSet{ranges: overlaps},
				),
			)
		}
	}

	var gaps []BucketRange

	for bucket, place := range placements {
		if place.source == 0 {
			gaps = addRange(gaps, bucket)
		}
	}

	if len(gaps) != 0 {
		problems = append(problems, fmt.Errorf("buckets %s are not assigned to a shard", BucketSet{ranges: gaps}))
	}

	if err := errors.Join(problems...); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLayout, err)
	}

	return &Layout{
		version:    cfg.Version,
		nodes:      nodes,
		placements: placements,
	}, nil
}

// MarshalText implements encoding.TextMarshaler.
func (n NodeSpec) MarshalText() ([]byte, error) {
	return []byte(n.Shard + ":" + strings.Join(append([]string{n.Primary}, n.Replicas...), "|")), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (n *NodeSpec) UnmarshalText(text []byte) error {
	shard, members, ok := strings.Cut(string(text), ":")
	if !ok || len(shard) == 0 || len(members) == 0 {
		return fmt.Errorf("invalid shard node %q: want shard:primary|replica", text)
	}

	connections := strings.Split(members, "|")
	if len(connections[0]) == 0 {
		return fmt.Errorf("invalid shard node %q: empty primary", text)
	}

	*n = NodeSpec{Shard: shard, Primary: connections[0], Replicas: connections[1:]}

	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (r RangeSpec) MarshalText() ([]byte, error) {
	return []byte(r.description()), nil
}

func (r RangeSpec) description() string {
	owner := r.Shard
	if len(r.Target) != 0 {
		owner += ">" + r.Target
	}

	return owner + ":" + r.Buckets.String()
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (r *RangeSpec) UnmarshalText(text []byte) error {
	owner, bucketsText, ok := strings.Cut(string(text), ":")
	if !ok || len(strings.TrimSpace(bucketsText)) == 0 {
		return fmt.Errorf("invalid bucket range %q: want shard:buckets", text)
	}

	shard, target, isMigrationSpecified := strings.Cut(owner, ">")
	if len(shard) == 0 {
		return fmt.Errorf("invalid bucket range %q: empty shard", text)
	}

	if isMigrationSpecified && len(target) == 0 {
		return fmt.Errorf("invalid bucket range %q: empty migration target", text)
	}

	buckets, err := ParseBucketSet(bucketsText)
	if err != nil {
		return err
	}

	*r = RangeSpec{Shard: shard, Target: target, Buckets: buckets}

	return nil
}

// Validate runs the same checks as MakeLayout, so a loader can reject a bad
// layout together with the rest of the configuration.
func (c LayoutConfig) Validate() error {
	if _, err := MakeLayout(c); err != nil {
		return err
	}

	return nil
}

// Version returns the layout version.
func (l *Layout) Version() int64 {
	return l.version
}

// Buckets returns the number of buckets.
func (l *Layout) Buckets() int {
	return len(l.placements)
}

// Shards returns the shard names, sorted.
func (l *Layout) Shards() []string {
	names := make([]string, len(l.nodes))
	for i, node := range l.nodes {
		names[i] = node.Shard
	}

	return names
}

func (l *Layout) decode(place bucketPlacement) placement {
	var target string

	if place.target != 0 {
		target = l.nodes[place.target-1].Shard
	}

	return placement{source: l.nodes[place.source-1].Shard, target: target}
}

// ValidateTransition checks the shape of a change from current to next: the bucket
// count stays the same, and every bucket either keeps its placement, starts
// migrating from its shard (active A -> migrating A>B), finishes migrating
// (A>B -> active B) or rolls back (A>B -> active A). A direct move
// (active A -> active B) and a change of target are refused, naming the
// buckets.
//
// A retained shard must keep its primary pool name. Its replicas may change.
// It checks only the shape. A safe move also needs every writer to apply each
// version and finish operations started with the previous one before the next
// step, or a store that rejects writes made with an old version.
func ValidateTransition(current, next *Layout) error {
	if current == nil || next == nil {
		return fmt.Errorf("%w: nil layout", ErrLayout)
	}

	if current.Buckets() != next.Buckets() {
		return fmt.Errorf("%w: bucket count changes from %d to %d", ErrLayout, current.Buckets(), next.Buckets())
	}

	j := 0
	for _, old := range current.nodes {
		name := old.Shard
		for j < len(next.nodes) && next.nodes[j].Shard < name {
			j++
		}
		if j == len(next.nodes) {
			break
		}
		if node := next.nodes[j]; node.Shard == name && node.Primary != old.Primary {
			return fmt.Errorf("%w: shard %s changes primary from %s to %s", ErrLayout, name, old.Primary, node.Primary)
		}
	}

	var forbidden []BucketRange

	for bucket, before := range current.placements {
		if !isAllowedStep(current.decode(before), next.decode(next.placements[bucket])) {
			forbidden = addRange(forbidden, bucket)
		}
	}

	if len(forbidden) != 0 {
		return fmt.Errorf("%w: buckets %s change placement without migrating", ErrLayout, BucketSet{ranges: forbidden})
	}

	return nil
}

func isAllowedStep(before, after placement) bool {
	switch {
	case before == after:
		return true
	case len(before.target) == 0:
		return after.source == before.source && len(after.target) != 0
	default:
		return len(after.target) == 0 && (after.source == before.target || after.source == before.source)
	}
}

func checkName(name string) error {
	if strings.ContainsAny(name, reservedChars) {
		return fmt.Errorf("name %q contains one of the reserved characters %s", name, reservedChars)
	}

	return nil
}

func checkRange(spec RangeSpec, ids map[string]shardID, buckets int) ([]error, bool) {
	var problems []error

	canPlace := true
	if len(spec.Shard) == 0 {
		canPlace = false
		problems = append(problems, fmt.Errorf("range %s has an empty source shard", spec.description()))
	}

	for index, shard := range [2]string{spec.Shard, spec.Target} {
		if len(shard) == 0 {
			continue
		}

		problems = append(problems, checkName(shard))

		if ids[shard] == 0 {
			if index == 0 {
				canPlace = false
			}

			problems = append(problems, fmt.Errorf("range %s names unknown shard %s", spec.description(), shard))
		}
	}

	if len(spec.Target) != 0 && spec.Target == spec.Shard {
		problems = append(problems, fmt.Errorf("range %s migrates shard %s to itself", spec.description(), spec.Shard))
	}

	ranges := spec.Buckets.ranges
	if len(ranges) > 0 && ranges[len(ranges)-1].To >= buckets {
		canPlace = false
		problems = append(problems, fmt.Errorf("range %s is outside 0-%d", spec.description(), buckets-1))
	}

	return problems, canPlace
}

func addRange(ranges []BucketRange, bucket int) []BucketRange {
	if n := len(ranges); n > 0 && ranges[n-1].To+1 == bucket {
		ranges[n-1].To = bucket

		return ranges
	}

	return append(ranges, BucketRange{From: bucket, To: bucket})
}
