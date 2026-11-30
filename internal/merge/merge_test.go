package merge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"gotest.tools/gotestsum/testjson"
	"gotest.tools/v3/assert"
)

func stream(events ...testjson.TestEvent) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, event := range events {
		if err := enc.Encode(event); err != nil {
			panic(err)
		}
	}
	return buf.Bytes()
}

// passPkg returns events for a package where all tests pass.
func passPkg(pkg string, tests ...string) []testjson.TestEvent {
	var events []testjson.TestEvent
	for _, test := range tests {
		events = append(events,
			testjson.TestEvent{Action: testjson.ActionRun, Package: pkg, Test: test},
			testjson.TestEvent{Action: testjson.ActionOutput, Package: pkg, Test: test, Output: "=== RUN   " + test + "\n"},
			testjson.TestEvent{Action: testjson.ActionPass, Package: pkg, Test: test, Elapsed: 0.01},
		)
	}
	return append(events,
		testjson.TestEvent{Action: testjson.ActionOutput, Package: pkg, Output: "PASS\n"},
		testjson.TestEvent{Action: testjson.ActionPass, Package: pkg, Elapsed: 0.05},
	)
}

// failPkg returns events for a package with a single failing test.
func failPkg(pkg, test, output string) []testjson.TestEvent {
	return []testjson.TestEvent{
		{Action: testjson.ActionRun, Package: pkg, Test: test},
		{Action: testjson.ActionOutput, Package: pkg, Test: test, Output: output},
		{Action: testjson.ActionFail, Package: pkg, Test: test, Elapsed: 0.02},
		{Action: testjson.ActionOutput, Package: pkg, Output: "FAIL\n"},
		{Action: testjson.ActionFail, Package: pkg, Elapsed: 0.05},
	}
}

func concat(streams ...[]testjson.TestEvent) []testjson.TestEvent {
	var out []testjson.TestEvent
	for _, s := range streams {
		out = append(out, s...)
	}
	return out
}

func artifact(plan Plan, runID string, shard int, events []byte) Artifact {
	return Artifact{
		Manifest: Manifest{
			Version: PlanVersion,
			RunID:   runID,
			PlanID:  plan.ID(),
			Shard:   shard,
		},
		Events: events,
		Source: fmt.Sprintf("artifacts/shard-%d", shard),
	}
}

func twoShardPlan() Plan {
	return Plan{
		Version: PlanVersion,
		Shards: []Shard{
			{Packages: []string{"example.com/one", "example.com/two"}},
			{Packages: []string{"example.com/three", "example.com/four"}},
		},
	}
}

func fixedNow() time.Time {
	return time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
}

func TestMerge_AllShardsPass(t *testing.T) {
	plan := twoShardPlan()
	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(concat(
			passPkg("example.com/one", "TestAlpha"),
			passPkg("example.com/two", "TestBeta"),
		)...)),
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, report.OK(), "expected a green report: %+v", report.Shards)
	assert.Equal(t, report.RunID, "run-1")
	assert.Equal(t, report.PlanID, plan.ShortID())
	assert.Equal(t, report.Execution.Total(), 4)
	assert.Equal(t, len(report.Execution.Failed()), 0)
	assert.Equal(t, len(report.Execution.Errors()), 0)
	assert.Equal(t, len(report.Warnings), 0)
	for i, shard := range report.Shards {
		assert.Equal(t, shard.Status, ShardAdopted, "shard %d", i)
		assert.Equal(t, shard.Source, fmt.Sprintf("artifacts/shard-%d", i))
	}
}

func TestMerge_MissingShardIsNotGreen(t *testing.T) {
	// A plan with 4 shards, but only 3 report results.
	plan := Plan{
		Version: PlanVersion,
		Shards: []Shard{
			{Packages: []string{"example.com/one"}},
			{Packages: []string{"example.com/two"}},
			{Packages: []string{"example.com/three"}},
			{Packages: []string{"example.com/four"}},
		},
	}
	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(passPkg("example.com/one", "TestAlpha")...)),
		artifact(plan, "run-1", 1, stream(passPkg("example.com/two", "TestBeta")...)),
		artifact(plan, "run-1", 3, stream(passPkg("example.com/four", "TestDelta")...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, !report.OK(), "run with a missing shard must not be green")
	assert.Equal(t, report.Shards[2].Status, ShardMissing)
	assert.DeepEqual(t, report.Shards[2].Unreported, []string{"example.com/three"})

	// The missing shard is visible as a failure in the merged execution.
	pkg := report.Execution.Package("example.com/three")
	assert.Assert(t, pkg != nil, "missing shard package must exist in the merged execution")
	assert.Equal(t, pkg.Result(), testjson.ActionFail)
	assert.Assert(t, pkg.TestMainFailed())
	assert.Assert(t, len(report.Execution.Failed()) > 0)
	assert.Assert(t, len(report.Execution.Errors()) > 0, "missing shard must add an execution error")

	// The confirmed results of the other shards are kept.
	assert.Equal(t, report.Execution.Package("example.com/one").Total, 1)
	assert.Equal(t, report.Execution.Package("example.com/four").Total, 1)
}

func TestMerge_RequiresSingleRunIdentity(t *testing.T) {
	plan := twoShardPlan()
	artifacts := []Artifact{
		artifact(plan, "run-1", 0, stream(passPkg("example.com/one", "TestAlpha")...)),
		artifact(plan, "run-2", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}

	_, err := Merge(plan, artifacts, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "different runs")
	assert.ErrorContains(t, err, "run-1")
	assert.ErrorContains(t, err, "run-2")

	// Selecting the run identity merges only that run's artifacts.
	report, err := Merge(plan, artifacts, Options{RunID: "run-2", Now: fixedNow})
	assert.NilError(t, err)
	assert.Equal(t, report.RunID, "run-2")
	assert.DeepEqual(t, report.IgnoredRuns, []string{"run-1"})
	assert.Equal(t, report.Shards[1].Status, ShardAdopted)
	assert.Equal(t, report.Shards[0].Status, ShardMissing)
	assert.Equal(t, report.Execution.Package("example.com/three").Total, 1)
	// run-1's artifact must not be merged into this run: example.com/one has
	// no test cases, only the synthetic failure for the missing shard 0.
	pkg := report.Execution.Package("example.com/one")
	assert.Equal(t, pkg.Total, 0)
	assert.Equal(t, pkg.Result(), testjson.ActionFail)

	_, err = Merge(plan, artifacts, Options{RunID: "run-3", Now: fixedNow})
	assert.ErrorContains(t, err, `no artifacts found for run "run-3"`)
}

func TestMerge_RejectsArtifactsFromOtherPlansAndVersions(t *testing.T) {
	plan := twoShardPlan()

	wrongVersion := artifact(plan, "run-1", 0, stream(passPkg("example.com/one", "TestAlpha")...))
	wrongVersion.Manifest.Version = 99

	wrongPlan := artifact(plan, "run-1", 1, stream(passPkg("example.com/three", "TestGamma")...))
	wrongPlan.Manifest.PlanID = "some-other-plan"

	outOfRange := artifact(plan, "run-1", 7, stream(passPkg("example.com/three", "TestGamma")...))

	noRunID := artifact(plan, "run-1", 1, stream(passPkg("example.com/three", "TestGamma")...))
	noRunID.Manifest.RunID = ""

	_, err := Merge(plan, []Artifact{wrongVersion}, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "manifest version 99 does not match plan version")

	_, err = Merge(plan, []Artifact{wrongPlan}, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "does not match plan ID")

	_, err = Merge(plan, []Artifact{outOfRange}, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "out of range")

	_, err = Merge(plan, []Artifact{noRunID}, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "missing a run ID")
}

func TestMerge_DuplicateUploadAdoptedOnce(t *testing.T) {
	plan := twoShardPlan()
	events := stream(concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta"),
	)...)

	first := artifact(plan, "run-1", 0, events)
	second := artifact(plan, "run-1", 0, events)
	second.Source = "artifacts/shard-0-retry"

	report, err := Merge(plan, []Artifact{
		first, second,
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, report.OK())
	// The duplicate upload is adopted only once: tests are not double counted.
	assert.Equal(t, report.Execution.Total(), 4)
	shard := report.Shards[0]
	assert.Equal(t, shard.Status, ShardAdopted)
	assert.DeepEqual(t, shard.Duplicates, []string{"artifacts/shard-0-retry"})
	assert.Equal(t, len(shard.Superseded), 0)
}

func TestMerge_DuplicateUploadPrefersCompleteVersion(t *testing.T) {
	plan := twoShardPlan()
	// A complete upload of shard 0, and an incomplete upload of the same
	// shard (exited before example.com/two). The complete one is confirmed
	// and adopted.
	complete := artifact(plan, "run-1", 0, stream(concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta"),
	)...))
	incomplete := artifact(plan, "run-1", 0, stream(passPkg("example.com/one", "TestAlpha")...))
	incomplete.Source = "artifacts/shard-0-early-exit"

	report, err := Merge(plan, []Artifact{
		incomplete, complete,
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, report.OK(), "complete upload should make the shard adopted")
	assert.Equal(t, report.Shards[0].Status, ShardAdopted)
	assert.Equal(t, report.Shards[0].Source, "artifacts/shard-0")
	assert.DeepEqual(t, report.Shards[0].Superseded, []string{"artifacts/shard-0-early-exit"})
	assert.Equal(t, report.Execution.Total(), 4)
}

func TestMerge_ConflictingCompleteUploadsAreAnError(t *testing.T) {
	plan := twoShardPlan()
	one := artifact(plan, "run-1", 0, stream(concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta"),
	)...))
	two := artifact(plan, "run-1", 0, stream(concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta", "TestOther"),
	)...))
	two.Source = "artifacts/shard-0-again"

	_, err := Merge(plan, []Artifact{one, two}, Options{Now: fixedNow})
	assert.ErrorContains(t, err, "shard 0 has conflicting uploads")
	assert.ErrorContains(t, err, "artifacts/shard-0")
	assert.ErrorContains(t, err, "artifacts/shard-0-again")
}

func TestMerge_ShardExitedEarly(t *testing.T) {
	plan := twoShardPlan()
	// Shard 0 confirmed a failure in example.com/one, started a test that
	// never finished, and never reported example.com/two at all.
	earlyExit := concat(
		failPkg("example.com/one", "TestAlpha", "one_test.go:12: boom\n"),
		[]testjson.TestEvent{
			{Action: testjson.ActionRun, Package: "example.com/one", Test: "TestHanging"},
			{Action: testjson.ActionOutput, Package: "example.com/one", Test: "TestHanging", Output: "starting work\n"},
		},
	)

	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(earlyExit...)),
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, !report.OK(), "a shard that exited early must not be green")
	shard := report.Shards[0]
	assert.Equal(t, shard.Status, ShardIncomplete)
	assert.DeepEqual(t, shard.Unreported, []string{"example.com/two"})

	// The confirmed failure and its output are not lost.
	pkg := report.Execution.Package("example.com/one")
	failed := pkg.Failed
	var names []string
	for _, tc := range failed {
		names = append(names, tc.Test.Name())
	}
	assert.Assert(t, contains(names, "TestAlpha"), "confirmed failure must be kept: %v", names)
	assert.Assert(t, contains(names, "TestHanging"), "unfinished test must be failed: %v", names)
	for _, tc := range failed {
		if tc.Test.Name() == "TestAlpha" {
			out := strings.Join(pkg.OutputLines(tc), "")
			assert.Assert(t, strings.Contains(out, "one_test.go:12: boom"), "failure output must be kept: %q", out)
		}
	}

	// The package that was never reported is a visible failure.
	unreported := report.Execution.Package("example.com/two")
	assert.Equal(t, unreported.Result(), testjson.ActionFail)
	assert.Assert(t, unreported.TestMainFailed())

	// The early exit is visible as an execution error.
	assert.Assert(t, len(report.Execution.Errors()) > 0)
}

func TestMerge_SameTestNameInDifferentPackagesIsNotDeduplicated(t *testing.T) {
	plan := twoShardPlan()
	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(concat(
			passPkg("example.com/one", "TestSame"),
			passPkg("example.com/two", "TestSame"),
		)...)),
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestSame"),
			passPkg("example.com/four", "TestSame"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, report.OK())
	assert.Equal(t, report.Execution.Total(), 4)
	for _, pkg := range []string{"example.com/one", "example.com/two", "example.com/three", "example.com/four"} {
		assert.Equal(t, report.Execution.Package(pkg).Total, 1, "package %v", pkg)
	}
}

func TestMerge_PackageReportedByWrongShard(t *testing.T) {
	plan := twoShardPlan()

	t.Run("owner shard adopted: duplicate results dropped", func(t *testing.T) {
		// Shard 1 also ran example.com/one, which belongs to shard 0.
		shard1 := concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
			passPkg("example.com/one", "TestAlpha", "TestExtra"),
		)
		report, err := Merge(plan, []Artifact{
			artifact(plan, "run-1", 0, stream(concat(
				passPkg("example.com/one", "TestAlpha"),
				passPkg("example.com/two", "TestBeta"),
			)...)),
			artifact(plan, "run-1", 1, stream(shard1...)),
		}, Options{Now: fixedNow})
		assert.NilError(t, err)

		assert.Assert(t, report.OK())
		// Only the owner shard's results for example.com/one are kept.
		pkg := report.Execution.Package("example.com/one")
		assert.Equal(t, pkg.Total, 1)
		assertWarning(t, report.Warnings, "belongs to shard 0; dropping")
	})

	t.Run("owner shard missing: results kept", func(t *testing.T) {
		shard1 := concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
			failPkg("example.com/one", "TestAlpha", "one_test.go:9: failed\n"),
		)
		report, err := Merge(plan, []Artifact{
			artifact(plan, "run-1", 1, stream(shard1...)),
		}, Options{Now: fixedNow})
		assert.NilError(t, err)

		assert.Assert(t, !report.OK(), "missing shard 0 must not be green")
		// The confirmed failure reported by shard 1 for the missing shard's
		// package is not lost.
		pkg := report.Execution.Package("example.com/one")
		assert.Equal(t, len(pkg.Failed), 1)
		assert.Equal(t, pkg.Failed[0].Test.Name(), "TestAlpha")
		assertWarning(t, report.Warnings, "which did not report it; keeping")
	})

	t.Run("owner shard incomplete: unreported package results kept", func(t *testing.T) {
		// Shard 0 reported example.com/one but exited before
		// example.com/two; shard 1 has results for example.com/two.
		shard1 := concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
			failPkg("example.com/two", "TestBeta", "two_test.go:5: failed\n"),
		)
		report, err := Merge(plan, []Artifact{
			artifact(plan, "run-1", 0, stream(passPkg("example.com/one", "TestAlpha")...)),
			artifact(plan, "run-1", 1, stream(shard1...)),
		}, Options{Now: fixedNow})
		assert.NilError(t, err)

		assert.Assert(t, !report.OK(), "incomplete shard 0 must not be green")
		assert.Equal(t, report.Shards[0].Status, ShardIncomplete)
		// The confirmed failure for the package shard 0 never reported is
		// kept, not dropped.
		pkg := report.Execution.Package("example.com/two")
		assert.Equal(t, len(pkg.Failed), 1)
		assert.Equal(t, pkg.Failed[0].Test.Name(), "TestBeta")
		assertWarning(t, report.Warnings, "which did not report it; keeping")
	})
}

func TestMerge_PackageNotInPlanIsKept(t *testing.T) {
	plan := twoShardPlan()
	shard0 := concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta"),
		passPkg("example.com/surprise", "TestNew"),
	)
	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(shard0...)),
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, report.OK())
	assert.Equal(t, report.Execution.Package("example.com/surprise").Total, 1)
	assertWarning(t, report.Warnings, "not in the plan; keeping")
}

func TestMerge_InvalidPlan(t *testing.T) {
	_, err := Merge(Plan{Version: 99, Shards: []Shard{{}}}, nil, Options{})
	assert.ErrorContains(t, err, "unsupported plan version 99")

	_, err = Merge(Plan{Version: PlanVersion}, nil, Options{})
	assert.ErrorContains(t, err, "at least one shard")

	dup := Plan{
		Version: PlanVersion,
		Shards: []Shard{
			{Packages: []string{"example.com/one"}},
			{Packages: []string{"example.com/one"}},
		},
	}
	_, err = Merge(dup, nil, Options{})
	assert.ErrorContains(t, err, "assigned to both shard 0 and shard 1")
}

func TestMerge_NoArtifacts(t *testing.T) {
	_, err := Merge(twoShardPlan(), nil, Options{})
	assert.ErrorContains(t, err, "no artifacts to merge")
}

func TestMerge_InvalidEventStream(t *testing.T) {
	plan := twoShardPlan()
	a := artifact(plan, "run-1", 0, []byte("this is not json\n"))
	_, err := Merge(plan, []Artifact{a}, Options{})
	assert.ErrorContains(t, err, "artifacts/shard-0")
	assert.ErrorContains(t, err, "invalid test event")
}

func TestMerge_BuildErrorsAreKept(t *testing.T) {
	plan := twoShardPlan()
	shard0 := concat(
		passPkg("example.com/one", "TestAlpha"),
		passPkg("example.com/two", "TestBeta"),
		[]testjson.TestEvent{
			{Action: testjson.ActionBuild, Package: "example.com/broken", Output: "undefined: foo\n"},
		},
	)
	report, err := Merge(plan, []Artifact{
		artifact(plan, "run-1", 0, stream(shard0...)),
		artifact(plan, "run-1", 1, stream(concat(
			passPkg("example.com/three", "TestGamma"),
			passPkg("example.com/four", "TestDelta"),
		)...)),
	}, Options{Now: fixedNow})
	assert.NilError(t, err)

	assert.Assert(t, !report.OK(), "build errors must make the run not green")
	assert.DeepEqual(t, report.Execution.Errors(), []string{"undefined: foo\n"})
}

func TestPlan_IDChangesWithContent(t *testing.T) {
	plan := twoShardPlan()
	assert.Equal(t, plan.ID(), plan.ID(), "ID must be deterministic")
	assert.Equal(t, len(plan.ID()), 64)
	assert.Equal(t, plan.ShortID(), plan.ID()[:12])

	other := twoShardPlan()
	other.Shards[0].Packages[0] = "example.com/one!"
	assert.Assert(t, plan.ID() != other.ID())

	other = twoShardPlan()
	other.Version = 2
	assert.Assert(t, plan.ID() != other.ID())
}

func contains(list []string, item string) bool {
	for _, v := range list {
		if v == item {
			return true
		}
	}
	return false
}

func assertWarning(t *testing.T, warnings []string, substr string) {
	t.Helper()
	for _, w := range warnings {
		if strings.Contains(w, substr) {
			return
		}
	}
	t.Fatalf("expected a warning containing %q, got: %v", substr, warnings)
}
