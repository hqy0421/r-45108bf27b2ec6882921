// Package merge implements the 'gotestsum tool ci-merge' command.
package merge

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dnephin/pflag"
	"gotest.tools/gotestsum/internal/junitxml"
	"gotest.tools/gotestsum/internal/log"
	"gotest.tools/gotestsum/internal/merge"
)

// Run the ci-merge command.
func Run(name string, args []string) error {
	flags, opts := setupFlags(name)
	switch err := flags.Parse(args); {
	case err == pflag.ErrHelp:
		return nil
	case err != nil:
		usage(os.Stderr, name, flags)
		return err
	}
	opts.stdout = os.Stdout
	return run(*opts)
}

type options struct {
	planFile       string
	artifactsGlob  string
	runID          string
	junitFile      string
	jsonFile       string
	junitSuiteName string
	debug          bool

	// shims for testing
	stdout io.Writer
}

func setupFlags(name string) (*pflag.FlagSet, *options) {
	opts := &options{}
	flags := pflag.NewFlagSet(name, pflag.ContinueOnError)
	flags.SetInterspersed(false)
	flags.Usage = func() {
		usage(os.Stdout, name, flags)
	}
	flags.StringVar(&opts.planFile, "plan", "",
		"path to the shard plan file written by ci-matrix --plan-out")
	flags.StringVar(&opts.artifactsGlob, "artifacts", "",
		"glob pattern matching shard artifact directories or manifest files, ex: './results/*'")
	flags.StringVar(&opts.runID, "run-id", "",
		"merge only artifacts from this run; required when the artifacts contain multiple runs")
	flags.StringVar(&opts.junitFile, "junitfile", "",
		"write a merged JUnit XML report to this file")
	flags.StringVar(&opts.jsonFile, "jsonfile", "",
		"write the merged test2json event stream to this file")
	flags.StringVar(&opts.junitSuiteName, "junit-project-name", "",
		"name of the project used in the JUnit XML report")
	flags.BoolVar(&opts.debug, "debug", false,
		"enable debug logging")
	return flags, opts
}

func usage(out io.Writer, name string, flags *pflag.FlagSet) {
	fmt.Fprintf(out, `Usage:
    %[1]s --plan plan.json --artifacts './results/*' [flags]

Merge the test results of parallel CI shards into a single result and print a
unified pass/fail judgement for the run. Each shard artifact is a directory
containing a manifest.json and the test2json event stream of the shard:

    {
        "version": 1,
        "runID": "${{ github.run_id }}-${{ github.run_attempt }}",
        "planID": "${{ matrix.plan }}",
        "shard": ${{ matrix.id }}
    }

Only artifacts that belong to the same run, plan version, and plan are
merged. A run is not green unless every shard of the plan reported complete
results and no test failed: missing shards and shards that exited early are
reported as failures.

The command exits 0 when the merged run is green, 1 when it is not, and 3
when the artifacts cannot be merged.

Flags:
`, name)
	flags.SetOutput(out)
	flags.PrintDefaults()
}

func run(opts options) error {
	log.SetLevel(log.InfoLevel)
	if opts.debug {
		log.SetLevel(log.DebugLevel)
	}
	switch {
	case opts.planFile == "":
		return fmt.Errorf("--plan is required")
	case opts.artifactsGlob == "":
		return fmt.Errorf("--artifacts is required")
	}

	plan, err := readPlan(opts.planFile)
	if err != nil {
		return err
	}
	artifacts, err := readArtifacts(opts.artifactsGlob)
	if err != nil {
		return err
	}

	report, err := merge.Merge(plan, artifacts, merge.Options{RunID: opts.runID})
	if err != nil {
		return err
	}

	if opts.jsonFile != "" {
		if err := writeFile(opts.jsonFile, report.Events); err != nil {
			return err
		}
	}
	if opts.junitFile != "" {
		if err := writeJUnit(opts.junitFile, report, opts.junitSuiteName); err != nil {
			return err
		}
	}

	printReport(opts.stdout, report)
	if !report.OK() {
		return exitError(1)
	}
	return nil
}

func readPlan(path string) (merge.Plan, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return merge.Plan{}, fmt.Errorf("failed to read plan file: %v", err)
	}
	plan := merge.Plan{}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return merge.Plan{}, fmt.Errorf("failed to parse plan file %v: %v", path, err)
	}
	return plan, nil
}

func readArtifacts(glob string) ([]merge.Artifact, error) {
	matches, err := filepath.Glob(glob)
	if err != nil {
		return nil, fmt.Errorf("invalid --artifacts pattern: %v", err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("--artifacts pattern %q matched no files", glob)
	}

	var artifacts []merge.Artifact
	for _, match := range matches {
		manifestPath := match
		if info, err := os.Stat(match); err == nil && info.IsDir() {
			manifestPath = filepath.Join(match, "manifest.json")
		}

		manifest := merge.Manifest{}
		raw, err := os.ReadFile(manifestPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read shard manifest: %v", err)
		}
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return nil, fmt.Errorf("failed to parse shard manifest %v: %v", manifestPath, err)
		}

		eventsFile := manifest.Events
		if eventsFile == "" {
			eventsFile = "events.log"
		}
		events, err := os.ReadFile(filepath.Join(filepath.Dir(manifestPath), eventsFile))
		if err != nil {
			return nil, fmt.Errorf("failed to read shard events: %v", err)
		}

		log.Debugf("found artifact for shard %v of run %v at %v", manifest.Shard, manifest.RunID, match)
		artifacts = append(artifacts, merge.Artifact{
			Manifest: manifest,
			Events:   events,
			Source:   match,
		})
	}
	return artifacts, nil
}

func writeFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("failed to create directory for %v: %v", path, err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return fmt.Errorf("failed to write %v: %v", path, err)
	}
	return nil
}

func writeJUnit(path string, report *merge.Report, projectName string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("failed to create directory for %v: %v", path, err)
	}
	fh, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create JUnit file: %v", err)
	}
	defer func() {
		if err := fh.Close(); err != nil {
			log.Errorf("Failed to close JUnit file: %v", err)
		}
	}()
	return junitxml.Write(fh, report.Execution, junitxml.Config{ProjectName: projectName})
}

func printReport(out io.Writer, report *merge.Report) {
	fmt.Fprintf(out, "Run %v (plan %v): %d shards\n", report.RunID, report.PlanID, len(report.Shards))
	for i, shard := range report.Shards {
		switch shard.Status {
		case merge.ShardAdopted:
			fmt.Fprintf(out, "  shard %d: %v (%v)\n", i, shard.Status, shard.Source)
		case merge.ShardMissing:
			fmt.Fprintf(out, "  shard %d: %v (%d packages not tested)\n", i, shard.Status, len(shard.Unreported))
		default:
			fmt.Fprintf(out, "  shard %d: %v (%v, %d packages not tested)\n",
				i, shard.Status, shard.Source, len(shard.Unreported))
		}
	}
	for _, warning := range report.Warnings {
		fmt.Fprintf(out, "warning: %v\n", warning)
	}

	exec := report.Execution
	fmt.Fprintf(out, "Merged %d tests: %d failed, %d skipped, %d errors\n",
		exec.Total(), len(exec.Failed()), len(exec.Skipped()), len(exec.Errors()))
	if report.OK() {
		fmt.Fprintln(out, "Result: PASS")
		return
	}
	var reasons []string
	for i, shard := range report.Shards {
		if shard.Status != merge.ShardAdopted {
			reasons = append(reasons, fmt.Sprintf("shard %d %v", i, shard.Status))
		}
	}
	if failed := len(exec.Failed()); failed > 0 {
		reasons = append(reasons, fmt.Sprintf("%d test failures", failed))
	}
	if errs := len(exec.Errors()); errs > 0 {
		reasons = append(reasons, fmt.Sprintf("%d errors", errs))
	}
	fmt.Fprintf(out, "Result: FAIL (%v)\n", strings.Join(reasons, ", "))
}

// exitError is returned when the merged run is not green. It implements the
// exitCoder interface used by main to set the process exit code.
type exitError int

func (e exitError) Error() string {
	return fmt.Sprintf("exit code %d", int(e))
}

func (e exitError) ExitCode() int {
	return int(e)
}
