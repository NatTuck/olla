package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/usage"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/logger"
)

// usageDateLayout is the day format accepted by --usage-from / --usage-to.
const usageDateLayout = "2006-01-02"

// runUsageSummarize backfills the per-day summaries for every completed day
// file in the configured usage directory and returns a process exit code.
//
// Rotation summarises a day as it is left behind, so this is the recovery path:
// a process that was down across midnight, a first run over files written before
// summaries existed, or a manual re-run after inspecting a bad day.
func runUsageSummarize(cfg *config.Config, styled logger.StyledLogger) int {
	dir := cfg.Usage.Dir
	if dir == "" {
		dir = config.DefaultUsageDir
	}
	if err := usage.CatchUp(dir, time.Now(), styled); err != nil {
		fmt.Fprintf(os.Stderr, "usage summarise failed: %v\n", err)
		return 1
	}
	fmt.Printf("usage summaries up to date in %s\n", dir)
	return 0
}

// runUsageReport prints the grouped usage table for a day range and returns a
// process exit code. It reads the summaries plus today's raw file, so it works
// on a live instance without waiting for rotation.
func runUsageReport(cfg *config.Config, groupBy, from, to string, styled logger.StyledLogger) int {
	dir := cfg.Usage.Dir
	if dir == "" {
		dir = config.DefaultUsageDir
	}

	opts := usage.ReportOptions{Dir: dir, GroupBy: groupBy}
	if from != "" {
		t, err := time.Parse(usageDateLayout, from)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid --usage-from %q (want YYYY-MM-DD): %v\n", from, err)
			return 2
		}
		opts.From = t
	}
	if to != "" {
		t, err := time.Parse(usageDateLayout, to)
		if err != nil {
			fmt.Fprintf(os.Stderr, "invalid --usage-to %q (want YYYY-MM-DD): %v\n", to, err)
			return 2
		}
		opts.To = t
	}
	groupBy = strings.TrimSpace(groupBy)
	if groupBy == "" {
		groupBy = usage.GroupByKey
	}
	opts.GroupBy = groupBy

	report, err := usage.BuildReport(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "usage report failed: %v\n", err)
		return 1
	}
	fmt.Print(usage.FormatTable(report))
	return 0
}
