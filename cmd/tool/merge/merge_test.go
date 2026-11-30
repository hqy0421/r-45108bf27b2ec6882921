package merge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gotest.tools/gotestsum/cmd"
	"gotest.tools/gotestsum/internal/merge"
	"gotest.tools/gotestsum/testjson"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/fs"
)

func writeShard(t *testing.T, dir *fs.Dir, plan merge.Plan, runID string, shard int, events []testjson.TestEvent) {
	t.Helper()
	manifest := merge.Manifest{
		Version: merge.PlanVersion,
		RunID:   runID,
		PlanID:  plan.ID(),
		Shard:   shard,
	}
	raw, err := json.Marshal(manifest)
	assert.NilError(t, err)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, event := range events {
		assert.NilError(t, enc.Encode(event))
	}

	name := fmt.Sprintf("shard-%d", shard)
	assert.NilError(t, os.MkdirAll(dir.Join(name), 0o755))
	assert.NilError(t, os.WriteFile(dir.Join(name, "manifest.json"), raw, 0o644))
	assert.NilError(t, os.WriteFile(dir.Join(name, "events.log"), buf.Bytes(), 0o644))
}

func passEvents(pkg, test string) []testjson.TestEvent {
	return []testjson.TestEvent{
		{Action: testjson.ActionRun, Package: pkg, Test: test},
		{Action: testjson.ActionPass, Package: pkg, Test: test, Elapsed: 0.01},
		{Action: testjson.ActionPass, Package: pkg, Elapsed: 0.02},
	}
}

func failEvents(pkg, test string) []testjson.TestEvent {
	return []testjson.TestEvent{
		{Action: testjson.ActionRun, Package: pkg, Test: test},
		{Action: testjson.ActionOutput, Package: pkg, Test: test, Output: pkg + ": failure output\n"},
		{Action: testjson.ActionFail, Package: pkg, Test: test, Elapsed: 0.01},
		{Action: testjson.ActionFail, Package: pkg, Elapsed: 0.02},
	}
}

func testPlan(t *testing.T) merge.Plan {
	t.Helper()
	return merge.Plan{
		Version: merge.PlanVersion,
		Shards: []merge.Shard{
			{Packages: []string{"example.com/one"}},
			{Packages: []string{"example.com/two"}},
		},
	}
}

func writePlanFile(t *testing.T, dir *fs.Dir, plan merge.Plan) string {
	t.Helper()
	raw, err := json.Marshal(plan)
	assert.NilError(t, err)
	path := dir.Join("plan.json")
	assert.NilError(t, os.WriteFile(path, raw, 0o644))
	return path
}

func TestRun_AllShardsGreen(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, passEvents("example.com/one", "TestAlpha"))
	writeShard(t, dir, plan, "run-1", 1, passEvents("example.com/two", "TestBeta"))

	stdout := new(bytes.Buffer)
	err := run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: dir.Join("shard-*"),
		junitFile:     dir.Join("out", "junit.xml"),
		jsonFile:      dir.Join("out", "events.log"),
		stdout:        stdout,
	})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(stdout.String(), "Result: PASS"), stdout.String())

	junit, err := os.ReadFile(dir.Join("out", "junit.xml"))
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(junit), `name="TestAlpha"`))
	assert.Assert(t, strings.Contains(string(junit), `name="TestBeta"`))
	assert.Assert(t, strings.Contains(string(junit), `tests="2"`))

	events, err := os.ReadFile(dir.Join("out", "events.log"))
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(events), "TestAlpha"))
}

func TestRun_MissingShardExitsOne(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, passEvents("example.com/one", "TestAlpha"))

	stdout := new(bytes.Buffer)
	err := run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: dir.Join("shard-*"),
		junitFile:     dir.Join("junit.xml"),
		stdout:        stdout,
	})
	assert.Assert(t, cmd.IsExitCoder(err), "expected an exit code error, got: %v", err)
	assert.Equal(t, cmd.ExitCodeWithDefault(err), 1)
	assert.Assert(t, strings.Contains(stdout.String(), "shard 1: missing"), stdout.String())
	assert.Assert(t, strings.Contains(stdout.String(), "Result: FAIL"), stdout.String())

	// The missing shard is visible in the merged JUnit report.
	junit, err := os.ReadFile(dir.Join("junit.xml"))
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(junit), "example.com/two"))
	assert.Assert(t, strings.Contains(string(junit), "shard 1 of the plan is missing"))
}

func TestRun_FailedShardExitsOne(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, failEvents("example.com/one", "TestAlpha"))
	writeShard(t, dir, plan, "run-1", 1, passEvents("example.com/two", "TestBeta"))

	stdout := new(bytes.Buffer)
	err := run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: dir.Join("shard-*"),
		junitFile:     dir.Join("junit.xml"),
		stdout:        stdout,
	})
	assert.Assert(t, cmd.IsExitCoder(err))
	assert.Equal(t, cmd.ExitCodeWithDefault(err), 1)
	assert.Assert(t, strings.Contains(stdout.String(), "1 failed"), stdout.String())

	// The confirmed failure output is kept in the merged JUnit report.
	junit, err := os.ReadFile(dir.Join("junit.xml"))
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(junit), "example.com/one: failure output"))
}

func TestRun_MultipleRunsRequireRunID(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, passEvents("example.com/one", "TestAlpha"))
	writeShard(t, dir, plan, "run-2", 1, passEvents("example.com/two", "TestBeta"))

	err := run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: dir.Join("shard-*"),
		stdout:        new(bytes.Buffer),
	})
	assert.ErrorContains(t, err, "different runs")

	stdout := new(bytes.Buffer)
	err = run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: dir.Join("shard-*"),
		runID:         "run-2",
		stdout:        stdout,
	})
	assert.Assert(t, cmd.IsExitCoder(err), "run-2 is missing shard 0: %v", err)
	assert.Equal(t, cmd.ExitCodeWithDefault(err), 1)
	assert.Assert(t, strings.Contains(stdout.String(), "Run run-2"), stdout.String())
}

func TestRun_MismatchedPlanIsAnError(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, passEvents("example.com/one", "TestAlpha"))

	// A different plan than the artifacts were produced from.
	otherPlan := merge.Plan{
		Version: merge.PlanVersion,
		Shards:  []merge.Shard{{Packages: []string{"example.com/other"}}},
	}
	err := run(options{
		planFile:      writePlanFile(t, dir, otherPlan),
		artifactsGlob: dir.Join("shard-*"),
		stdout:        new(bytes.Buffer),
	})
	assert.ErrorContains(t, err, "does not match plan ID")
}

func TestRun_RequiresFlags(t *testing.T) {
	err := run(options{stdout: new(bytes.Buffer)})
	assert.ErrorContains(t, err, "--plan is required")

	dir := fs.NewDir(t, "ci-merge")
	err = run(options{
		planFile:      writePlanFile(t, dir, testPlan(t)),
		artifactsGlob: dir.Join("nothing-*"),
		stdout:        new(bytes.Buffer),
	})
	assert.ErrorContains(t, err, "matched no files")
}

func TestRun_ArtifactInSubdirectory(t *testing.T) {
	plan := testPlan(t)
	dir := fs.NewDir(t, "ci-merge")
	writeShard(t, dir, plan, "run-1", 0, passEvents("example.com/one", "TestAlpha"))
	writeShard(t, dir, plan, "run-1", 1, passEvents("example.com/two", "TestBeta"))

	// The glob also matches manifest files directly.
	stdout := new(bytes.Buffer)
	err := run(options{
		planFile:      writePlanFile(t, dir, plan),
		artifactsGlob: filepath.Join(dir.Path(), "shard-*", "manifest.json"),
		stdout:        stdout,
	})
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(stdout.String(), "Result: PASS"), stdout.String())
}
