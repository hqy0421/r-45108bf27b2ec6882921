// Package merge combines the test results of parallel CI shards into a single
// testjson.Execution and a unified pass/fail judgement.
//
// A shard plan (produced by 'gotestsum tool ci-matrix --plan-out') describes
// how packages are partitioned into shards. Each shard uploads an artifact
// containing a manifest (run identity, plan identity, shard number) and the
// test2json event stream of its gotestsum run. Merge verifies that all
// artifacts belong to the same run, plan version, and plan ID before merging
// them, so that results from different builds or different shard plans are
// never combined.
package merge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// PlanVersion is the current version of the shard plan format. A plan and the
// shard manifests may only be merged when they all use the same version.
const PlanVersion = 1

// Plan describes how test packages are partitioned into shards. It is
// produced by 'gotestsum tool ci-matrix --plan-out' and consumed by
// 'gotestsum tool ci-merge' to verify that every shard artifact belongs to
// the same plan, and to detect shards that are missing or exited early.
type Plan struct {
	Version int     `json:"version"`
	Shards  []Shard `json:"shards"`
}

// Shard is a single partition of a Plan. The index of the shard in
// Plan.Shards is the shard ID used by the CI matrix.
type Shard struct {
	Packages []string `json:"packages"`
}

// ID returns a content hash of the plan. Two plans with the same version and
// the same shard assignments have the same ID. The ID identifies the plan, so
// that only shards produced from the same plan are merged together.
func (p Plan) ID() string {
	// json.Marshal of a struct is deterministic: fields are emitted in
	// declaration order and slices in index order, so equal plans always
	// produce equal IDs.
	raw, err := json.Marshal(p)
	if err != nil {
		panic(fmt.Sprintf("failed to marshal plan: %v", err))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ShortID returns the first 12 characters of ID, for display.
func (p Plan) ShortID() string {
	return p.ID()[:12]
}

// Validate checks that the plan is well formed: a supported version, at least
// one shard, and each package assigned to exactly one shard.
func (p Plan) Validate() error {
	if p.Version != PlanVersion {
		return fmt.Errorf("unsupported plan version %v, expected %v", p.Version, PlanVersion)
	}
	if len(p.Shards) == 0 {
		return fmt.Errorf("plan must contain at least one shard")
	}
	seen := make(map[string]int)
	for i, shard := range p.Shards {
		for _, pkg := range shard.Packages {
			if prev, ok := seen[pkg]; ok {
				return fmt.Errorf("package %v is assigned to both shard %d and shard %d", pkg, prev, i)
			}
			seen[pkg] = i
		}
	}
	return nil
}

// Owner returns the index of the shard that pkg is assigned to, or false if
// the package is not part of the plan.
func (p Plan) Owner(pkg string) (int, bool) {
	for i, shard := range p.Shards {
		for _, name := range shard.Packages {
			if name == pkg {
				return i, true
			}
		}
	}
	return 0, false
}

// Packages returns the packages assigned to shard i, or nil if i is out of
// range.
func (p Plan) Packages(i int) []string {
	if i < 0 || i >= len(p.Shards) {
		return nil
	}
	return p.Shards[i].Packages
}
