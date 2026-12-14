package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"bqagent/internal/evalharness"
	appruntime "bqagent/internal/runtime"
)

func main() {
	var suite, mode, manifestPath string
	var repeats int
	flag.StringVar(&suite, "suite", "smoke", "smoke or all")
	flag.StringVar(&mode, "mode", "replay", "replay or live")
	flag.StringVar(&manifestPath, "manifest", filepath.Join("eval", "tasks.json"), "task manifest")
	flag.IntVar(&repeats, "repeats", 1, "live repetitions")
	flag.Parse()
	manifest, err := evalharness.Load(manifestPath)
	if err != nil {
		fatal(err)
	}
	if err := validateSelection(manifest, suite, mode); err != nil {
		fatal(err)
	}
	root, cwdErr := os.Getwd()
	if cwdErr != nil {
		fatal(cwdErr)
	}
	runtimeConfig := appruntime.ConfigFromEnv(os.Getenv)
	var report evalharness.Report
	if mode == "replay" {
		report = evalharness.RunReplay(manifest, suite, root, runtimeConfig.RunTraceEnabled)
	} else {
		report = runLive(manifest, suite, repeats, runtimeConfig, root)
	}
	dir, err := evalharness.WriteReport(root, report)
	if err != nil {
		fatal(err)
	}
	fmt.Printf("eval=%s passed=%d failed=%d report=%s\n", report.ID, report.Passed, report.Failed, dir)
	if report.Failed > 0 {
		os.Exit(1)
	}
}

func validateSelection(manifest evalharness.Manifest, suite, mode string) error {
	if mode != "live" && mode != "replay" {
		return fmt.Errorf("mode must be replay or live")
	}
	for _, task := range manifest.Tasks {
		if suite == "all" || task.Suite == suite {
			return nil
		}
	}
	return fmt.Errorf("no evaluation tasks for suite %q", suite)
}

func runLive(manifest evalharness.Manifest, suite string, repeats int, llmConfig appruntime.Config, reportRoot string) evalharness.Report {
	if llmConfig.APIKey == "" {
		fatal(fmt.Errorf("LLM API key is required for live eval"))
	}
	if repeats < 1 {
		repeats = 1
	}
	report := evalharness.Report{ID: "eval_" + time.Now().UTC().Format("20060102T150405Z"), Mode: "live", Suite: suite, StartedAt: time.Now().UTC()}

	for _, task := range manifest.Tasks {
		if suite != "all" && task.Suite != suite {
			continue
		}
		for run := 0; run < repeats; run++ {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			item := evalharness.RunScenario(ctx, task, &llmConfig)
			cancel()
			item.RunID = evalharness.RecordTaskTrace(reportRoot, report.ID, task, item, llmConfig.RunTraceEnabled)
			report.Results = append(report.Results, item)
			if item.Passed {
				report.Passed++
			} else {
				report.Failed++
			}
		}
	}
	report.FinishedAt = time.Now().UTC()
	return report
}
func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(2) }
