package importer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"doppel.moe/katydid/internal/sidecar"
)

// reconcileAliases updates the alias symlinks for a published canonical album.
// It never removes real files, real directories, or symlinks not recorded in
// previous. Failures become notes so the canonical import can still succeed.
func reconcileAliases(root, canonical string, previous, desired []sidecar.Alias) []string {
	_, notes := reconcileAliasesWithResults(root, canonical, previous, desired)
	return notes
}

func reconcileAliasesWithResults(root, canonical string, previous, desired []sidecar.Alias) ([]sidecar.Alias, []string) {
	owned := []sidecar.Alias{}
	notes := []string{}
	record := func(alias sidecar.Alias, rel, target string) {
		alias.Path = rel
		alias.Target = target
		owned = append(owned, alias)
	}
	canonicalRel, err := cleanAliasPath(root, canonical)
	if err != nil {
		return nil, append(notes, fmt.Sprintf("alias reconciliation skipped: invalid canonical path %q: %v", canonical, err))
	}

	desiredByPath := map[string]sidecar.Alias{}
	desiredPaths := []string{}
	for _, alias := range desired {
		rel, err := cleanAliasPath(root, alias.Path)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias skipped: invalid desired path %q: %v", alias.Path, err))
			continue
		}
		if rel == canonicalRel {
			continue
		}
		if _, exists := desiredByPath[rel]; exists {
			notes = append(notes, fmt.Sprintf("alias skipped: multiple artists share %s", rel))
			continue
		}
		desiredByPath[rel] = alias
		desiredPaths = append(desiredPaths, rel)
	}
	sort.Strings(desiredPaths)

	previousByPath := map[string]sidecar.Alias{}
	previousPaths := []string{}
	for _, alias := range previous {
		rel, err := cleanAliasPath(root, alias.Path)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias skipped: invalid previous path %q: %v", alias.Path, err))
			continue
		}
		if rel == canonicalRel {
			continue
		}
		if pathContainsAlias(rel, canonicalRel) {
			notes = append(notes, fmt.Sprintf("alias %s: overlaps canonical album %s, left unchanged", rel, canonicalRel))
			continue
		}
		if _, exists := previousByPath[rel]; exists {
			continue
		}
		previousByPath[rel] = alias
		previousPaths = append(previousPaths, rel)
	}
	sort.Strings(previousPaths)

	desiredSet := make(map[string]bool, len(desiredByPath))
	for rel := range desiredByPath {
		desiredSet[rel] = true
	}

	for _, rel := range previousPaths {
		if desiredSet[rel] {
			continue
		}
		full, err := safeLibraryPath(root, rel)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias %s: invalid stale path: %v", rel, err))
			continue
		}
		if err := requireAliasParent(root, rel); err != nil {
			notes = append(notes, fmt.Sprintf("alias collision: stale path %s has an unsafe parent, left unchanged", rel))
			continue
		}
		info, err := os.Lstat(full)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			notes = append(notes, fmt.Sprintf("alias %s: cannot inspect stale link: %v", rel, err))
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			notes = append(notes, fmt.Sprintf("alias collision: stale path %s is not a symlink, left unchanged", rel))
			continue
		}
		existing, err := os.Readlink(full)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias %s: cannot read stale link: %v", rel, err))
			continue
		}
		previousTarget := previousByPath[rel].Target
		if previousTarget == "" || !sameLinkTarget(existing, previousTarget) {
			notes = append(notes, fmt.Sprintf("alias collision: stale path %s target changed, left unchanged", rel))
			continue
		}
		if err := os.Remove(full); err != nil {
			notes = append(notes, fmt.Sprintf("alias %s: cannot remove stale link: %v", rel, err))
		}
	}

	for _, rel := range desiredPaths {
		full, err := safeLibraryPath(root, rel)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias %s: invalid path: %v", rel, err))
			continue
		}
		target, err := relativeAliasTarget(canonicalRel, rel)
		if err != nil {
			notes = append(notes, fmt.Sprintf("alias %s: cannot compute target: %v", rel, err))
			continue
		}
		info, err := os.Lstat(full)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink == 0 {
				notes = append(notes, fmt.Sprintf("alias collision: %s is not a symlink, left unchanged", rel))
				continue
			}
			if err := requireAliasParent(root, rel); err != nil {
				notes = append(notes, fmt.Sprintf("alias collision: %s has an unsafe parent, left unchanged", rel))
				continue
			}
			existing, err := os.Readlink(full)
			if err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot read existing link: %v", rel, err))
				continue
			}
			if sameLinkTarget(existing, target) {
				record(desiredByPath[rel], rel, target)
				continue
			}
			previousTarget, managed := previousByPath[rel]
			if !managed || previousTarget.Target == "" || !sameLinkTarget(existing, previousTarget.Target) {
				notes = append(notes, fmt.Sprintf("alias collision: %s existing symlink points to %s, left unchanged", rel, existing))
				continue
			}
			if err := ensureAliasParent(root, rel); err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot replace link: %v", rel, err))
				continue
			}
			if err := os.Remove(full); err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot remove old link: %v", rel, err))
				continue
			}
			if err := os.Symlink(target, full); err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot create replacement link: %v", rel, err))
				continue
			}
			record(desiredByPath[rel], rel, target)
			notes = append(notes, fmt.Sprintf("alias replaced: %s -> %s", rel, target))
		case errors.Is(err, os.ErrNotExist):
			if err := ensureAliasParent(root, rel); err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot create parent directory: %v", rel, err))
				continue
			}
			if err := os.Symlink(target, full); err != nil {
				notes = append(notes, fmt.Sprintf("alias %s: cannot create link: %v", rel, err))
				continue
			}
			record(desiredByPath[rel], rel, target)
			notes = append(notes, fmt.Sprintf("alias created: %s -> %s", rel, target))
		default:
			notes = append(notes, fmt.Sprintf("alias %s: cannot inspect path: %v", rel, err))
		}
	}
	return owned, notes
}

func cleanAliasPath(root, rel string) (string, error) {
	if _, err := safeLibraryPath(root, rel); err != nil {
		return "", err
	}
	return filepath.Clean(rel), nil
}

func pathContainsAlias(parent, child string) bool {
	if parent == child {
		return true
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// ensureAliasParent creates missing parent directories one component at a time
// and refuses to continue through a symlinked or non-directory component.
func ensureAliasParent(root, rel string) error {
	return prepareAliasParent(root, rel, true, false)
}

func requireAliasParent(root, rel string) error {
	return prepareAliasParent(root, rel, false, false)
}

func inspectAliasParent(root, rel string) error {
	return prepareAliasParent(root, rel, false, true)
}

func prepareAliasParent(root, rel string, create, missingOK bool) error {
	parent := filepath.Dir(rel)
	if parent == "." {
		return nil
	}
	current := ""
	for _, part := range strings.Split(filepath.ToSlash(parent), "/") {
		if part == "" || part == "." {
			continue
		}
		if current == "" {
			current = part
		} else {
			current = filepath.Join(current, part)
		}
		full, err := safeLibraryPath(root, current)
		if err != nil {
			return err
		}
		info, err := os.Lstat(full)
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("parent %s is a symlink", current)
			}
			if !info.IsDir() {
				return fmt.Errorf("parent %s is not a directory", current)
			}
		case errors.Is(err, os.ErrNotExist):
			if missingOK {
				return nil
			}
			if !create {
				return fmt.Errorf("parent %s does not exist", current)
			}
			if err := os.Mkdir(full, 0o755); err != nil {
				if !errors.Is(err, os.ErrExist) {
					return fmt.Errorf("create parent %s: %w", current, err)
				}
				again, lerr := os.Lstat(full)
				if lerr != nil {
					return fmt.Errorf("inspect parent %s: %w", current, lerr)
				}
				if again.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("parent %s is a symlink", current)
				}
				if !again.IsDir() {
					return fmt.Errorf("parent %s is not a directory", current)
				}
			}
		default:
			return fmt.Errorf("inspect parent %s: %w", current, err)
		}
	}
	return nil
}

func sameLinkTarget(link, want string) bool {
	return filepath.Clean(link) == filepath.Clean(filepath.FromSlash(want))
}
