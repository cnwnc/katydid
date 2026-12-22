package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"doppel.moe/katydid/internal/sidecar"
)

func main() {
	os.Exit(run())
}

func run() int {
	defaultLibrary := os.Getenv("KATYDID_LIBRARY")
	libraryPath := flag.String("library", defaultLibrary, "music library root")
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

	albums, err := findPluralAlbums(*libraryPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-plural: %v\n", err)
		return 1
	}
	for _, album := range albums {
		fmt.Println(album)
	}
	return 0
}

func findPluralAlbums(root string) ([]string, error) {
	var matches []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != sidecar.FileName {
			return nil
		}
		dir := filepath.Dir(path)
		album, err := sidecar.Load(dir)
		if err != nil {
			return err
		}
		if !hasPluralCredits(album) {
			return nil
		}
		rel, err := filepath.Rel(root, dir)
		if err != nil {
			return err
		}
		matches = append(matches, rel)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return matches, nil
}

func hasPluralCredits(album *sidecar.Album) bool {
	if len(album.AlbumArtists) > 1 {
		return true
	}
	for _, track := range album.Tracks {
		if len(track.Artists) > 1 {
			return true
		}
	}
	return false
}
