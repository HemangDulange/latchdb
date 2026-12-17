package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// load reads a result that save wrote.
func load(dir, name string, v any) (machine, error) {
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)+".json"))
	if err != nil {
		return machine{}, err
	}
	file := struct {
		Machine machine
		Result  any
	}{Result: v}
	return file.Machine, json.Unmarshal(b, &file)
}

// table turns the committed results into the tables of the README. A test
// compares them, so the README cannot show a number that was not measured.
func table(dir string) (string, error) {
	commits, err := commitRuns(dir, "after")
	if err != nil {
		return "", err
	}
	oldCommits, err := commitRuns(dir, "before")
	if err != nil {
		return "", err
	}
	var reads readResult
	var lite liteResult
	var recovery []recoveryResult
	var plans []planResult
	for _, f := range []struct {
		name string
		to   any
	}{
		{"reads", &reads}, {"sqlite", &lite}, {"recovery", &recovery}, {"plans", &plans},
	} {
		if _, err := load(dir, f.name, f.to); err != nil {
			return "", fmt.Errorf("%s: %w", f.name, err)
		}
	}
	slow, fast, err := appendChangeTimes(filepath.Join(dir, "append-change.txt"))
	if err != nil {
		return "", err
	}

	var b strings.Builder
	row := func(what, ours, theirs string, ratio float64) {
		winner := fmt.Sprintf("LatchDB, %.1f×", ratio)
		if ratio > 0.95 && ratio < 1.05 {
			winner = "about equal"
		} else if ratio < 1 {
			winner = fmt.Sprintf("**SQLite**, %.1f×", 1/ratio)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", what, ours, theirs, winner)
	}
	fmt.Fprintf(&b, "| Workload | LatchDB | SQLite %s | Faster |\n|---|---:|---:|---|\n", lite.Version)
	for i, c := range commits.GroupCommit {
		row(fmt.Sprintf("Durable commits per second, %s", clients(c.Clients)), thousands(c.CommitsPerSec), thousands(lite.Commits[i].CommitsPerSec), c.CommitsPerSec/lite.Commits[i].CommitsPerSec)
	}
	l := lite.Reads
	row("Point lookups per second", thousands(reads.LookupsPerSec), thousands(l.LookupsPerSec), reads.LookupsPerSec/l.LookupsPerSec)
	for _, r := range []struct {
		what         string
		ours, theirs float64
		unit         string
	}{
		{"Point lookup, median", reads.LookupP50, l.LookupP50, "µs"},
		{"Point lookup, 99th percentile", reads.LookupP99, l.LookupP99, "µs"},
		{"Range scan, 20,000 rows by key", reads.RangeMs, l.RangeMs, "ms"},
		{"Full scan with a filter, 200,000 rows", reads.ScanMs, l.ScanMs, "ms"},
		{"Join of 200,000 with 2,000 rows, grouped", reads.JoinMs, l.JoinMs, "ms"},
		{"Sort of 200,000 rows", reads.SortMs, l.SortMs, "ms"},
	} {
		row(r.what, fmt.Sprintf("%.1f %s", r.ours, r.unit), fmt.Sprintf("%.1f %s", r.theirs, r.unit), r.theirs/r.ours)
	}

	b.WriteString("\n| Clients | Commits per second with group commit | Without |\n|---:|---:|---:|\n")
	for i, c := range commits.GroupCommit {
		fmt.Fprintf(&b, "| %d | %s | %s |\n", c.Clients, thousands(c.CommitsPerSec), thousands(commits.Without[i].CommitsPerSec))
	}

	b.WriteString("\n| Log to replay | Records | Recovery time |\n|---:|---:|---:|\n")
	for _, r := range recovery {
		fmt.Fprintf(&b, "| %.0f MB | %s | %s ms |\n", r.LogMB, thousands(float64(r.Records)), thousands(r.RecoveryMs))
	}

	b.WriteString("\n| Bottleneck fixed: comparing pages for the log | Before | After |\n|---|---:|---:|\n")
	fmt.Fprintf(&b, "| One page comparison | %s ns | %s ns |\n", thousands(slow), thousands(fast))
	for i, c := range commits.GroupCommit {
		fmt.Fprintf(&b, "| Commits per second, %s | %s | %s |\n", clients(c.Clients), thousands(oldCommits.GroupCommit[i].CommitsPerSec), thousands(c.CommitsPerSec))
	}

	b.WriteString("\n| Query | Chosen plan | Worst plan |\n|---|---:|---:|\n")
	for _, p := range plans {
		worst := fmt.Sprintf("%.1f ms", p.WorstMs)
		if p.WorstMs >= 1000 {
			worst = thousands(p.WorstMs) + " ms"
		}
		if p.WorstTimedOut {
			worst = fmt.Sprintf("stopped after %.0f s", p.WorstMs/1000)
		}
		chosen := fmt.Sprintf("%.1f ms", p.ChosenMs)
		if p.ChosenMs < 1 {
			chosen = fmt.Sprintf("%.3f ms", p.ChosenMs)
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", strings.ToUpper(p.Name[:1])+p.Name[1:], chosen, worst)
	}
	return b.String(), nil
}

// commitRuns combines the runs of the commit benchmark in commit-runs. There are
// three with the current code, taken in turn with three from before the last
// optimization, so that a slow phase of the machine affects both alike. Each
// figure is the median of three.
func commitRuns(dir, which string) (commitResult, error) {
	var runs [3]commitResult
	for i := range runs {
		if _, err := load(dir, fmt.Sprintf("commit-runs/%s-%d", which, i+1), &runs[i]); err != nil {
			return commitResult{}, err
		}
	}
	mid := func(rates func(commitResult) []commitRate) []commitRate {
		out := slices.Clone(rates(runs[0]))
		for i := range out {
			out[i].CommitsPerSec = medianOf([]float64{rates(runs[0])[i].CommitsPerSec, rates(runs[1])[i].CommitsPerSec, rates(runs[2])[i].CommitsPerSec})
		}
		return out
	}
	return commitResult{
		SyncMs:      medianOf([]float64{runs[0].SyncMs, runs[1].SyncMs, runs[2].SyncMs}),
		GroupCommit: mid(func(r commitResult) []commitRate { return r.GroupCommit }),
		Without:     mid(func(r commitResult) []commitRate { return r.Without }),
	}, nil
}

func clients(n int) string {
	if n == 1 {
		return "1 client"
	}
	return fmt.Sprintf("%d clients", n)
}

func thousands(v float64) string {
	s := strconv.FormatFloat(v, 'f', 0, 64)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// appendChangeTimes reads the medians of the two halves of append-change.txt.
func appendChangeTimes(path string) (before, after float64, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, err
	}
	old, cur, ok := strings.Cut(string(b), "# after")
	if !ok {
		return 0, 0, fmt.Errorf("%s has no second half", path)
	}
	mid := func(s string) float64 {
		var v []float64
		for _, m := range regexp.MustCompile(`([\d.]+) ns/op`).FindAllStringSubmatch(s, -1) {
			f, _ := strconv.ParseFloat(m[1], 64)
			v = append(v, f)
		}
		slices.Sort(v)
		if len(v) == 0 {
			return 0
		}
		return v[len(v)/2]
	}
	return mid(old), mid(cur), nil
}
