package merge

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"gotest.tools/gotestsum/testjson"
)

// Manifest identifies a single shard artifact. Every shard in a CI run writes
// a manifest next to its test2json event log, so that ci-merge can verify the
// artifacts belong to the same run, plan version, and plan before merging.
type Manifest struct {
	// Version of the shard plan format. Must match Plan.Version.
	Version int `json:"version"`
	// RunID identifies the CI build that produced the artifact, for example
	// "$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT". Only artifacts with the same
	// RunID are merged together.
	RunID string `json:"runID"`
	// PlanID must match Plan.ID().
	PlanID string `json:"planID"`
	// Shard is the index of the shard in Plan.Shards.
	Shard int `json:"shard"`
	// Events is the name of the file containing the test2json event stream,
	// relative to the manifest. Defaults to "events.log". Used by the
	// ci-merge command, ignored by Merge.
	Events string `json:"events,omitempty"`
}

func (m Manifest) validate(plan Plan) error {
	switch {
	case m.Version != plan.Version:
		return fmt.Errorf("manifest version %v does not match plan version %v", m.Version, plan.Version)
	case m.RunID == "":
		return fmt.Errorf("manifest is missing a run ID")
	case m.PlanID != plan.ID():
		return fmt.Errorf("manifest plan ID %v does not match plan ID %v", m.PlanID, plan.ShortID())
	case m.Shard < 0 || m.Shard >= len(plan.Shards):
		return fmt.Errorf("shard number %v is out of range for a plan with %v shards", m.Shard, len(plan.Shards))
	}
	return nil
}

// Artifact is a single uploaded shard result: the manifest the shard wrote,
// and the raw test2json event stream of its gotestsum run.
type Artifact struct {
	Manifest Manifest
	// Events is the raw test2json event stream of the shard.
	Events []byte
	// Source is a display name for the artifact, used in reports and errors.
	Source string
}

// Options for Merge.
type Options struct {
	// RunID selects the run to merge when the artifacts contain more than
	// one run. If empty, all artifacts must belong to the same run.
	RunID string
	// Now is used to timestamp synthetic events created for missing shards
	// and packages. Defaults to time.Now.
	Now func() time.Time
}

// ShardStatus describes the state of a single shard in the merged result.
type ShardStatus string

const (
	// ShardAdopted indicates the shard reported results for all its packages.
	ShardAdopted ShardStatus = "adopted"
	// ShardIncomplete indicates the shard reported results, but exited early:
	// at least one planned package has no results or no terminal event.
	ShardIncomplete ShardStatus = "incomplete"
	// ShardMissing indicates no artifact was uploaded for the shard.
	ShardMissing ShardStatus = "missing"
)

// ShardReport describes the merge outcome for a single shard of the plan.
type ShardReport struct {
	Status ShardStatus
	// Source is the artifact that was adopted for the shard.
	Source string
	// Duplicates lists artifacts that were ignored because they are
	// identical to the adopted one.
	Duplicates []string
	// Superseded lists artifacts that were ignored because another version
	// of the same shard was adopted.
	Superseded []string
	// Unreported lists planned packages that have no results, because the
	// shard was missing or exited early.
	Unreported []string
}

// Report is the result of merging the shards of a single run.
type Report struct {
	RunID  string
	PlanID string
	// Shards is indexed by shard number and has len(Plan.Shards) entries.
	Shards []ShardReport
	// IgnoredRuns lists run IDs that were found in the artifacts but not
	// merged, because they belong to a different build.
	IgnoredRuns []string
	// Warnings lists non-fatal problems found while merging.
	Warnings []string
	// Execution is the merged test result of all adopted shards.
	Execution *testjson.Execution
	// Events is the merged test2json event stream, including synthetic
	// events for missing shards and unreported packages.
	Events []byte
}

// OK returns true when the merged result is green: every shard of the plan
// reported complete results, and the merged execution has no failures and no
// errors. A missing or incomplete shard, or any test failure, makes the run
// not OK.
func (r *Report) OK() bool {
	if r == nil {
		return false
	}
	for _, shard := range r.Shards {
		if shard.Status != ShardAdopted {
			return false
		}
	}
	return len(r.Execution.Failed()) == 0 && len(r.Execution.Errors()) == 0
}

// Merge combines shard artifacts of a single CI run into one Execution and a
// unified pass/fail judgement.
//
// Artifacts are first grouped by run ID, and only the selected run is merged.
// Every artifact of the run must match the plan version and plan ID, and
// duplicate uploads of the same shard are adopted only once. Shards that are
// missing, or that exited before reporting all their packages, are recorded
// in the Report and synthesized as failures in the merged Execution, so the
// run cannot be green while any part of the plan has no results.
func Merge(plan Plan, artifacts []Artifact, opts Options) (*Report, error) {
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("invalid plan: %w", err)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	selected, runID, ignored, err := selectRun(artifacts, opts.RunID)
	if err != nil {
		return nil, err
	}
	if err := validateManifests(plan, selected); err != nil {
		return nil, err
	}

	uploads, err := parseArtifacts(selected)
	if err != nil {
		return nil, err
	}
	adopted, err := dedupeShards(plan, uploads)
	if err != nil {
		return nil, err
	}

	report := &Report{
		RunID:       runID,
		PlanID:      plan.ShortID(),
		Shards:      make([]ShardReport, len(plan.Shards)),
		IgnoredRuns: ignored,
	}
	if len(ignored) > 0 {
		report.Warnings = append(report.Warnings, fmt.Sprintf(
			"ignored artifacts from other runs: %v", strings.Join(ignored, ", ")))
	}
	events := buildMergedEvents(plan, adopted, opts.Now, report)

	exec, err := testjson.ScanTestOutput(testjson.ScanConfig{Stdout: bytes.NewReader(events)})
	if err != nil {
		return nil, fmt.Errorf("failed to build merged execution: %w", err)
	}
	report.Execution = exec
	report.Events = events
	return report, nil
}

// selectRun groups artifacts by run ID and returns the artifacts of the run
// to merge: opts.RunID if set, otherwise the only run found.
func selectRun(artifacts []Artifact, runID string) ([]Artifact, string, []string, error) {
	if len(artifacts) == 0 {
		return nil, "", nil, fmt.Errorf("no artifacts to merge")
	}
	runs := make(map[string][]Artifact)
	var order []string
	for _, a := range artifacts {
		if _, ok := runs[a.Manifest.RunID]; !ok {
			order = append(order, a.Manifest.RunID)
		}
		runs[a.Manifest.RunID] = append(runs[a.Manifest.RunID], a)
	}

	switch {
	case runID == "" && len(order) == 1:
		runID = order[0]
	case runID == "":
		sort.Strings(order)
		return nil, "", nil, fmt.Errorf(
			"artifacts belong to %v different runs (%v); use --run-id to select the run to merge",
			len(order), strings.Join(order, ", "))
	}

	selected := runs[runID]
	if len(selected) == 0 {
		return nil, "", nil, fmt.Errorf("no artifacts found for run %q", runID)
	}
	var ignored []string
	for _, id := range order {
		if id != runID {
			ignored = append(ignored, id)
		}
	}
	sort.Strings(ignored)
	return selected, runID, ignored, nil
}

func validateManifests(plan Plan, artifacts []Artifact) error {
	var errs []string
	for _, a := range artifacts {
		if err := a.Manifest.validate(plan); err != nil {
			errs = append(errs, fmt.Sprintf("%v: %v", a.Source, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("artifacts do not match the plan:\n  %v", strings.Join(errs, "\n  "))
	}
	return nil
}

// upload is a parsed artifact: its events and per-package coverage.
type upload struct {
	artifact Artifact
	hash     string
	events   []testjson.TestEvent
	// packages tracks, per package name, whether the package received any
	// events and a terminal (pass/fail/skip) package event.
	packages map[string]*pkgCoverage
}

type pkgCoverage struct {
	events   int
	terminal bool
}

func (u *upload) coverage() (terminal, total int) {
	for _, c := range u.packages {
		total++
		if c.terminal {
			terminal++
		}
	}
	return terminal, total
}

func parseArtifacts(artifacts []Artifact) (map[int][]*upload, error) {
	byShard := make(map[int][]*upload)
	for _, a := range artifacts {
		events, err := parseEvents(a.Events)
		if err != nil {
			return nil, fmt.Errorf("%v: %w", a.Source, err)
		}
		u := &upload{
			artifact: a,
			hash:     contentHash(a.Events),
			events:   events,
			packages: make(map[string]*pkgCoverage),
		}
		for _, event := range events {
			cov := u.packages[event.Package]
			if cov == nil {
				cov = &pkgCoverage{}
				u.packages[event.Package] = cov
			}
			cov.events++
			if event.PackageEvent() && event.Action.IsTerminal() {
				cov.terminal = true
			}
		}
		byShard[a.Manifest.Shard] = append(byShard[a.Manifest.Shard], u)
	}
	return byShard, nil
}

func parseEvents(raw []byte) ([]testjson.TestEvent, error) {
	var events []testjson.TestEvent
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for n := 1; scanner.Scan(); n++ {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		event := testjson.TestEvent{}
		if err := json.Unmarshal(line, &event); err != nil {
			return nil, fmt.Errorf("line %d: invalid test event: %w", n, err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read events: %w", err)
	}
	return events, nil
}

func contentHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// adoptedShard is the upload selected for a shard, with the uploads that were
// not adopted.
type adoptedShard struct {
	upload     *upload
	duplicates []string
	superseded []string
	incomplete bool
}

// dedupeShards selects exactly one upload per shard. Identical re-uploads are
// adopted once. When uploads of the same shard differ, a complete upload (one
// that reported a terminal event for every planned package) is adopted over
// an incomplete one; conflicting complete uploads are an error, because there
// is no way to confirm which one is authoritative.
func dedupeShards(plan Plan, byShard map[int][]*upload) (map[int]*adoptedShard, error) {
	adopted := make(map[int]*adoptedShard)
	var errs []string

	for shard, uploads := range byShard {
		sort.Slice(uploads, func(i, j int) bool {
			return uploads[i].artifact.Source < uploads[j].artifact.Source
		})

		byHash := make(map[string][]*upload)
		for _, u := range uploads {
			byHash[u.hash] = append(byHash[u.hash], u)
		}

		// Distinct versions of the shard, ordered deterministically.
		versions := make([]*upload, 0, len(byHash))
		for _, group := range byHash {
			versions = append(versions, group[0])
		}
		sort.Slice(versions, func(i, j int) bool {
			return versions[i].artifact.Source < versions[j].artifact.Source
		})

		var complete []*upload
		for _, u := range versions {
			if isComplete(u, plan.Packages(shard)) {
				complete = append(complete, u)
			}
		}

		var keep *upload
		switch {
		case len(versions) == 1:
			keep = versions[0]
		case len(complete) == 1:
			keep = complete[0]
		case len(complete) > 1:
			sources := make([]string, 0, len(complete))
			for _, u := range complete {
				sources = append(sources, u.artifact.Source)
			}
			errs = append(errs, fmt.Sprintf(
				"shard %d has conflicting uploads with different results: %v",
				shard, strings.Join(sources, ", ")))
			continue
		default:
			// No complete upload: adopt the version that reported the most
			// packages, so that as many confirmed results as possible are kept.
			keep = versions[0]
			for _, u := range versions[1:] {
				if moreComplete(u, keep) {
					keep = u
				}
			}
		}

		a := &adoptedShard{upload: keep}
		for _, u := range uploads {
			if u == keep {
				continue
			}
			if u.hash == keep.hash {
				a.duplicates = append(a.duplicates, u.artifact.Source)
			} else {
				a.superseded = append(a.superseded, u.artifact.Source)
			}
		}
		sort.Strings(a.duplicates)
		sort.Strings(a.superseded)
		adopted[shard] = a
	}

	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, fmt.Errorf("conflicting shard uploads:\n  %v", strings.Join(errs, "\n  "))
	}
	return adopted, nil
}

// isComplete returns true if the upload reported a terminal event for every
// package the plan assigned to the shard.
func isComplete(u *upload, packages []string) bool {
	for _, pkg := range packages {
		cov := u.packages[pkg]
		if cov == nil || !cov.terminal {
			return false
		}
	}
	return true
}

// moreComplete compares two incomplete uploads to decide which one to adopt.
func moreComplete(a, b *upload) bool {
	aTerm, aTotal := a.coverage()
	bTerm, bTotal := b.coverage()
	if aTerm != bTerm {
		return aTerm > bTerm
	}
	return aTotal > bTotal
}

// buildMergedEvents writes the merged event stream: the confirmed events of
// every adopted shard, filtered by plan ownership, plus synthetic failure
// events for missing shards and unreported packages. It fills in report.
func buildMergedEvents(plan Plan, adopted map[int]*adoptedShard, now func() time.Time, report *Report) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)

	// Synthetic events are timestamped with the latest event time seen in
	// the adopted shards, so they do not stretch the elapsed time of the
	// merged execution. Falls back to now when no shard reported events.
	synthTime := time.Time{}
	for _, a := range adopted {
		for _, event := range a.upload.events {
			if event.Time.After(synthTime) {
				synthTime = event.Time
			}
		}
	}
	if synthTime.IsZero() {
		synthTime = now()
	}
	synthNow := func() time.Time { return synthTime }

	for i := range plan.Shards {
		a := adopted[i]
		if a == nil {
			report.Shards[i] = ShardReport{
				Status:     ShardMissing,
				Unreported: plan.Packages(i),
			}
			report.Warnings = append(report.Warnings,
				fmt.Sprintf("shard %d is missing: no artifact reported results", i))
			writePackageFailures(enc, synthNow, plan.Packages(i),
				fmt.Sprintf("gotestsum: package not tested: shard %d of the plan is missing", i))
			writeShardError(enc, synthNow,
				fmt.Sprintf("gotestsum: shard %d is missing from run %v", i, report.RunID))
			continue
		}

		shardReport := ShardReport{
			Status:     ShardAdopted,
			Source:     a.upload.artifact.Source,
			Duplicates: a.duplicates,
			Superseded: a.superseded,
		}
		if len(a.duplicates) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf(
				"shard %d: ignored %d identical duplicate upload(s): %v",
				i, len(a.duplicates), strings.Join(a.duplicates, ", ")))
		}
		if len(a.superseded) > 0 {
			report.Warnings = append(report.Warnings, fmt.Sprintf(
				"shard %d: ignored superseded upload(s): %v",
				i, strings.Join(a.superseded, ", ")))
		}

		writeShardEvents(enc, plan, i, a, adopted, report)

		// A shard that did not report all its planned packages exited early.
		// Its confirmed results are kept, but the shard is marked incomplete
		// and the unreported packages are synthesized as failures so the run
		// cannot be green.
		for _, pkg := range plan.Packages(i) {
			cov := a.upload.packages[pkg]
			switch {
			case cov == nil || cov.events == 0:
				a.incomplete = true
				shardReport.Unreported = append(shardReport.Unreported, pkg)
				writePackageFailures(enc, synthNow, []string{pkg},
					fmt.Sprintf("gotestsum: package not tested: shard %d exited early", i))
			case !cov.terminal:
				a.incomplete = true
			}
		}
		if a.incomplete {
			shardReport.Status = ShardIncomplete
			report.Warnings = append(report.Warnings, fmt.Sprintf(
				"shard %d exited early: results are incomplete", i))
			writeShardError(enc, synthNow,
				fmt.Sprintf("gotestsum: shard %d exited early in run %v", i, report.RunID))
		}
		report.Shards[i] = shardReport
	}
	return buf.Bytes()
}

// writeShardEvents writes the confirmed events of an adopted shard. Events
// for packages the plan assigns to a different shard are dropped when that
// shard was adopted (the owner is authoritative), and kept otherwise, so that
// confirmed results are never lost. Tests with the same name in different
// packages are never deduplicated against each other.
func writeShardEvents(
	enc *json.Encoder,
	plan Plan,
	shard int,
	a *adoptedShard,
	adopted map[int]*adoptedShard,
	report *Report,
) {
	dropped := make(map[string]bool)
	keptForeign := make(map[string]bool)

	for _, event := range a.upload.events {
		// Build errors carry no package ownership; always keep them.
		if event.Action == testjson.ActionBuild {
			writeEvent(enc, event)
			continue
		}
		owner, ok := plan.Owner(event.Package)
		switch {
		case ok && owner == shard:
			// The shard is authoritative for this package.
			writeEvent(enc, event)
		case !ok:
			// The package is not part of the plan; keep the results so real
			// tests are never lost.
			writeEvent(enc, event)
			if !keptForeign[event.Package] {
				keptForeign[event.Package] = true
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"shard %d reported package %v which is not in the plan; keeping its results",
					shard, event.Package))
			}
		case ownerReportedPackage(adopted, owner, event.Package):
			// Another shard owns this package and reported results for it;
			// this copy is a duplicate and is dropped.
			if !dropped[event.Package] {
				dropped[event.Package] = true
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"shard %d reported package %v which belongs to shard %d; dropping the duplicate results",
					shard, event.Package, owner))
			}
		default:
			// The owner shard is missing, or did not report this package;
			// keep the results so confirmed failures and output are not lost.
			writeEvent(enc, event)
			if !keptForeign[event.Package] {
				keptForeign[event.Package] = true
				report.Warnings = append(report.Warnings, fmt.Sprintf(
					"shard %d reported package %v which belongs to shard %d, which did not report it; keeping its results",
					shard, event.Package, owner))
			}
		}
	}
}

// ownerReportedPackage returns true if the shard that owns pkg was adopted and
// its upload contains events for pkg.
func ownerReportedPackage(adopted map[int]*adoptedShard, owner int, pkg string) bool {
	a := adopted[owner]
	if a == nil {
		return false
	}
	cov := a.upload.packages[pkg]
	return cov != nil && cov.events > 0
}

// writePackageFailures writes a synthetic package failure for each package,
// so that packages with no results are visible as failures in the merged
// execution and any report generated from it.
func writePackageFailures(enc *json.Encoder, now func() time.Time, packages []string, msg string) {
	for _, pkg := range packages {
		writeEvent(enc, testjson.TestEvent{
			Time:    now(),
			Action:  testjson.ActionOutput,
			Package: pkg,
			Output:  msg + "\n",
		})
		writeEvent(enc, testjson.TestEvent{
			Time:    now(),
			Action:  testjson.ActionFail,
			Package: pkg,
		})
	}
}

// writeShardError writes a synthetic build-output event, which is recorded as
// an execution error, so that a missing or incomplete shard is visible in the
// merged execution errors.
func writeShardError(enc *json.Encoder, now func() time.Time, msg string) {
	writeEvent(enc, testjson.TestEvent{
		Time:   now(),
		Action: testjson.ActionBuild,
		Output: msg + "\n",
	})
}

func writeEvent(enc *json.Encoder, event testjson.TestEvent) {
	// TestEvent is always marshalable; the buffer is always writable.
	if err := enc.Encode(event); err != nil {
		panic(fmt.Sprintf("failed to encode event: %v", err))
	}
}
