package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"doppel.moe/katydid/internal/importer"
	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/mb"
)

func main() {
	os.Exit(run())
}

func run() int {
	defaultLibrary := os.Getenv("KATYDID_LIBRARY")
	libraryPath := flag.String("library", defaultLibrary, "music library root")
	apply := flag.Bool("apply", false, "apply the migration (default is dry-run)")
	jsonOut := flag.Bool("json", false, "write the report as JSON")
	flag.Parse()

	if *libraryPath == "" {
		fmt.Fprintln(os.Stderr, "migrate-plural: no library root: set -library or KATYDID_LIBRARY")
		return 1
	}
	info, err := os.Stat(*libraryPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-plural: stat library %s: %v\n", *libraryPath, err)
		return 1
	}
	if !info.IsDir() {
		fmt.Fprintf(os.Stderr, "migrate-plural: library %s is not a directory\n", *libraryPath)
		return 1
	}

	index := library.NewIndex(*libraryPath)
	if err := index.Scan(); err != nil {
		fmt.Fprintf(os.Stderr, "migrate-plural: initial scan: %v\n", err)
		return 1
	}
	manager := importer.New(index, newMBClient())
	report, err := manager.MigrateFiling(context.Background(), *apply)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-plural: %v\n", err)
		return 1
	}

	itemErrors := 0
	for _, item := range report.Items {
		itemErrors += len(item.Errors)
	}
	if *jsonOut {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			fmt.Fprintf(os.Stderr, "migrate-plural: encode report: %v\n", err)
			return 1
		}
		if itemErrors > 0 {
			fmt.Fprintf(os.Stderr, "migrate-plural: %d item error(s)\n", itemErrors)
			return 1
		}
		return 0
	}

	printReport(report)
	if itemErrors > 0 {
		return 1
	}
	return 0
}

func newMBClient() *mb.Client {
	mbBase := os.Getenv("KATYDID_MB")
	cacheDir := os.Getenv("KATYDID_MB_CACHE")
	if cacheDir == "" {
		if user, err := os.UserCacheDir(); err == nil {
			cacheDir = filepath.Join(user, "katydid", "mb")
		}
	}
	noCache := os.Getenv("KATYDID_MB_NOCACHE") != ""
	return mb.New(mbBase, cacheDir, noCache)
}

func printReport(report importer.FilingMigrationReport) {
	linkPrefix := "PLAN LINK"
	stalePrefix := "PLAN REMOVE STALE"
	if report.Applied {
		linkPrefix = "LINK"
		stalePrefix = "REMOVE STALE"
		fmt.Println("mode: apply")
	} else {
		fmt.Println("mode: dry-run (no changes)")
	}

	for _, item := range report.Items {
		if item.Move {
			status := ""
			if report.Applied && !item.Moved {
				status = " (not moved)"
			}
			fmt.Printf("%s %s -> %s%s\n", linkPrefixAction(report, "MOVE"), item.OldCanonicalID, item.NewCanonicalID, status)
		} else if item.OldCanonicalID != "" {
			fmt.Printf("KEEP %s\n", item.OldCanonicalID)
		}
		if item.Kind != "" || item.Reason != "" {
			fmt.Printf("  kind=%s reason=%s artist=%s\n", item.Kind, item.Reason, item.ArtistName)
		}
		for _, alias := range item.DesiredAliases {
			line := fmt.Sprintf("  %s %s %s", linkPrefix, strings.ToUpper(alias.Action), alias.Path)
			if alias.Target != "" {
				line += " -> " + alias.Target
			}
			if alias.Error != "" {
				line += " (" + alias.Error + ")"
			}
			fmt.Println(line)
		}
		for _, alias := range item.StaleAliases {
			line := fmt.Sprintf("  %s %s %s", stalePrefix, strings.ToUpper(alias.Action), alias.Path)
			if alias.Error != "" {
				line += " (" + alias.Error + ")"
			}
			fmt.Println(line)
		}
		for _, message := range item.Errors {
			fmt.Printf("  ERROR %s\n", message)
		}
	}

	if report.Applied {
		fmt.Println("apply complete; run 'kat scan' to refresh other library clients")
	} else {
		fmt.Println("dry-run complete; rerun with -apply to apply these changes")
	}
}

func linkPrefixAction(report importer.FilingMigrationReport, action string) string {
	if report.Applied {
		return action
	}
	return "PLAN " + action
}
