package importer

import (
	"fmt"
	"path/filepath"
	"strings"

	"doppel.moe/katydid/internal/policy"
	"doppel.moe/katydid/internal/sidecar"
)

const (
	collectiveNamespace = "[katydid] Plural"
	aliasNamePrefix     = "[katydid] "
)

func planAlbumDirs(pol policy.Policy, plan filingPlan, album string, year int) (canonical string, aliases []sidecar.Alias, err error) {
	switch plan.Kind {
	case filingArtist:
		canonical, err = policy.PlanDir(pol, plan.Artist.Name, album, year)
	case filingCollaboration:
		canonical, err = policy.PlanDirNamespaced(pol, []string{collectiveNamespace}, "[katydid] Collaborations", album, year)
	case filingMultiple:
		canonical, err = policy.PlanDirNamespaced(pol, []string{collectiveNamespace}, "[katydid] Multiple Artists", album, year)
	case filingVarious:
		canonical, err = policy.PlanDirNamespaced(pol, []string{collectiveNamespace}, "[katydid] Various Artists", album, year)
	default:
		return "", nil, fmt.Errorf("unknown filing kind %q", plan.Kind)
	}
	if err != nil {
		return "", nil, err
	}

	type aliasKey struct {
		identity string
		path     string
	}
	seen := map[aliasKey]bool{}
	for _, artist := range plan.Aliases {
		dir, err := policy.PlanDir(pol, artist.Name, album, year)
		if err != nil {
			return "", nil, err
		}
		aliasPath := prefixAlbumDir(dir)
		if aliasPath == canonical {
			continue
		}
		target, err := relativeAliasTarget(canonical, aliasPath)
		if err != nil {
			return "", nil, err
		}
		key := aliasKey{identity: filingArtistIdentity(artist), path: aliasPath}
		if seen[key] {
			continue
		}
		seen[key] = true
		aliases = append(aliases, sidecar.Alias{
			ArtistID:   artist.ID,
			ArtistName: artist.Name,
			Path:       aliasPath,
			Target:     target,
		})
	}
	return canonical, aliases, nil
}

func prefixAlbumDir(path string) string {
	return filepath.Join(filepath.Dir(path), aliasNamePrefix+filepath.Base(path))
}

func relativeAliasTarget(canonical, alias string) (string, error) {
	target, err := filepath.Rel(filepath.Dir(alias), canonical)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(filepath.Clean(target)), nil
}

func safeLibraryPath(root, rel string) (string, error) {
	if rel == "" {
		return "", fmt.Errorf("library path is empty")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("library path %q is absolute", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("library path %q escapes root", rel)
	}
	joined := filepath.Join(root, clean)
	back, err := filepath.Rel(root, joined)
	if err != nil {
		return "", err
	}
	if back == ".." || strings.HasPrefix(back, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("library path %q escapes root", rel)
	}
	return joined, nil
}
