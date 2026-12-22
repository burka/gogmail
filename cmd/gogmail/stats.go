package main

import (
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/burka/gogmail/gmail"
)

func runStats(args []string, d deps, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("gogmail stats", flag.ContinueOnError)
	flags.SetOutput(stderr)
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	dir, err := gmail.StateDir(d.getenv)
	if err != nil {
		return err
	}
	usage, err := gmail.ReadUsage(dir)
	if err != nil {
		return err
	}
	if len(usage.Days) == 0 {
		_, _ = fmt.Fprintf(stdout, "no Gmail requests recorded yet in %s\n", dir)
		return nil
	}
	_, _ = fmt.Fprintln(stdout, "Gmail API requests per day:")
	for _, day := range slices.Sorted(maps.Keys(usage.Days)) {
		_, _ = fmt.Fprintln(stdout, dayLine(day, usage.Days[day]))
	}
	if d.clock.Now().Before(usage.NotBefore) {
		_, _ = fmt.Fprintln(stdout, &gmail.RateLimitError{Until: usage.NotBefore})
	}
	return nil
}

func dayLine(day string, counts map[string]int) string {
	var parts []string
	units := 0
	for _, method := range slices.Sorted(maps.Keys(counts)) {
		parts = append(parts, fmt.Sprintf("%s %d", method, counts[method]))
		units += counts[method] * gmail.QuotaUnits(method)
	}
	return fmt.Sprintf("  %s  %s  (%d quota units)", day, strings.Join(parts, ", "), units)
}
