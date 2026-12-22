package importer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/match"
	"doppel.moe/katydid/internal/policy"
	"doppel.moe/katydid/internal/sidecar"
)

type FilingMigrationReport struct {
	Applied bool                  `json:"applied"`
	DryRun  bool                  `json:"dry_run"`
	Items   []FilingMigrationItem `json:"items"`
}

type FilingMigrationItem struct {
	OldCanonicalID string                 `json:"old_canonical_id"`
	NewCanonicalID string                 `json:"new_canonical_id"`
	ReleaseID      string                 `json:"release_id,omitempty"`
	Kind           string                 `json:"kind,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	ArtistID       string                 `json:"artist_id,omitempty"`
	ArtistName     string                 `json:"artist_name,omitempty"`
	Move           bool                   `json:"move"`
	Moved          bool                   `json:"moved,omitempty"`
	DesiredAliases []FilingMigrationAlias `json:"desired_aliases,omitempty"`
	StaleAliases   []FilingMigrationAlias `json:"stale_aliases,omitempty"`
	Errors         []string               `json:"errors,omitempty"`
}

type FilingMigrationAlias struct {
	ArtistID   string `json:"artist_id,omitempty"`
	ArtistName string `json:"artist_name,omitempty"`
	Path       string `json:"path"`
	Target     string `json:"target,omitempty"`
	Action     string `json:"action,omitempty"`
	Error      string `json:"error,omitempty"`
}

type migrationPlan struct {
	oldID       string
	newID       string
	releaseID   string
	plan        filingPlan
	desired     []sidecar.Alias
	previous    []sidecar.Alias
	item        FilingMigrationItem
	valid       bool
	moveBlocked bool
}

// MigrateFiling plans and optionally applies the current filing rules to
// every sidecar-backed album. Dry-run mode only reads sidecars and inspects
// existing paths and links.
func (m *Manager) MigrateFiling(ctx context.Context, apply bool) (FilingMigrationReport, error) {
	report := FilingMigrationReport{Applied: apply, DryRun: !apply}
	root := m.index.Root()

	cfg, err := policy.Load(root)
	if err != nil {
		return report, err
	}
	pol, err := cfg.Policy("")
	if err != nil {
		return report, err
	}

	albums := m.index.Albums(library.Query{})
	plans := make([]*migrationPlan, 0, len(albums))
	for _, album := range albums {
		p, skip := m.planFilingMigration(ctx, root, pol, album)
		if skip {
			continue
		}
		plans = append(plans, p)
	}

	if apply {
		m.mu.Lock()
		for _, p := range plans {
			m.applyFilingMigration(root, p)
		}
		m.mu.Unlock()
		report.Items = assignMigrationItems(plans)
		if err := m.index.Scan(); err != nil {
			return report, fmt.Errorf("scan after migration: %w", err)
		}
		return report, nil
	}

	for _, p := range plans {
		if !p.valid {
			continue
		}
		p.inspect(root)
		p.appendAliasErrors()
	}
	report.Items = assignMigrationItems(plans)
	return report, nil
}

func assignMigrationItems(plans []*migrationPlan) []FilingMigrationItem {
	items := make([]FilingMigrationItem, 0, len(plans))
	for _, p := range plans {
		items = append(items, p.item)
	}
	return items
}

func (m *Manager) planFilingMigration(ctx context.Context, root string, pol policy.Policy, album library.Album) (*migrationPlan, bool) {
	p := &migrationPlan{oldID: album.ID}
	p.item.OldCanonicalID = album.ID
	p.item.NewCanonicalID = album.ID

	dir, err := safeLibraryPath(root, album.ID)
	if err != nil {
		p.item.Errors = append(p.item.Errors, err.Error())
		return p, false
	}
	sc, err := sidecar.Load(dir)
	if err != nil {
		if errors.Is(err, sidecar.ErrNoSidecar) && album.Pending {
			return nil, true
		}
		p.item.Errors = append(p.item.Errors, fmt.Sprintf("load sidecar: %v", err))
		return p, false
	}

	requestedID := strings.TrimSpace(sc.MusicBrainz.ReleaseID)
	if requestedID == "" {
		p.item.Errors = append(p.item.Errors, "sidecar has no MusicBrainz release ID")
		return p, false
	}
	release, err := m.mb.LookupRelease(ctx, requestedID)
	if err != nil {
		p.item.Errors = append(p.item.Errors, err.Error())
		return p, false
	}
	releaseID := strings.TrimSpace(release.ID)
	if releaseID == "" {
		releaseID = requestedID
	}
	p.releaseID = releaseID
	p.item.ReleaseID = releaseID

	plan := planFiling(release, sc.AlbumArtist)
	year := sc.Year
	if year == 0 {
		year = match.YearOf(release.Date)
	}
	canonical, aliases, err := planAlbumDirs(pol, plan, sc.Album, year)
	if err != nil {
		p.item.Errors = append(p.item.Errors, err.Error())
		return p, false
	}
	canonical = filepath.Clean(canonical)
	if _, err := safeLibraryPath(root, canonical); err != nil {
		p.item.Errors = append(p.item.Errors, err.Error())
		return p, false
	}

	p.newID = canonical
	p.plan = plan
	p.desired = append([]sidecar.Alias(nil), aliases...)
	if sc.Filing != nil {
		p.previous = append([]sidecar.Alias(nil), sc.Filing.Aliases...)
	}
	p.item.NewCanonicalID = canonical
	p.item.Kind = string(plan.Kind)
	p.item.Reason = plan.Reason
	p.item.ArtistID = plan.Artist.ID
	p.item.ArtistName = plan.Artist.Name
	p.item.Move = canonical != album.ID

	for _, alias := range aliases {
		target, err := relativeAliasTarget(canonical, alias.Path)
		if err != nil {
			p.item.Errors = append(p.item.Errors, err.Error())
			continue
		}
		p.item.DesiredAliases = append(p.item.DesiredAliases, FilingMigrationAlias{
			ArtistID:   alias.ArtistID,
			ArtistName: alias.ArtistName,
			Path:       alias.Path,
			Target:     target,
		})
	}
	p.recomputeStale()
	p.valid = true
	return p, false
}

func (p *migrationPlan) recomputeStale() {
	desired := map[string]bool{}
	for _, alias := range p.desired {
		desired[filepath.Clean(alias.Path)] = true
	}
	p.item.StaleAliases = nil
	for _, alias := range p.previous {
		if desired[filepath.Clean(alias.Path)] {
			continue
		}
		target, err := relativeAliasTarget(p.oldID, alias.Path)
		if err != nil {
			target = ""
		}
		p.item.StaleAliases = append(p.item.StaleAliases, FilingMigrationAlias{
			ArtistID:   alias.ArtistID,
			ArtistName: alias.ArtistName,
			Path:       alias.Path,
			Target:     target,
		})
	}
}

func (p *migrationPlan) inspect(root string) {
	p.moveBlocked = false
	if p.newID != p.oldID {
		oldDir, err := safeLibraryPath(root, p.oldID)
		if err != nil {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, err.Error())
		} else if info, err := os.Lstat(oldDir); err != nil {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("old canonical directory: %v", err))
		} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("old canonical path is not a directory: %s", p.oldID))
		}
		newDir, err := safeLibraryPath(root, p.newID)
		if err != nil {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, err.Error())
		} else if _, err := os.Lstat(newDir); err == nil {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("canonical target already exists: %s", p.newID))
		} else if !errors.Is(err, os.ErrNotExist) {
			p.moveBlocked = true
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("inspect canonical target: %v", err))
		}
	}

	oldDir, _ := safeLibraryPath(root, p.oldID)
	previous := map[string]sidecar.Alias{}
	for _, alias := range p.previous {
		previous[filepath.Clean(alias.Path)] = alias
	}
	for i := range p.item.DesiredAliases {
		alias := &p.item.DesiredAliases[i]
		abs, err := safeLibraryPath(root, alias.Path)
		if err != nil {
			alias.Action = "conflict"
			alias.Error = err.Error()
			continue
		}
		if filepath.Clean(alias.Path) == filepath.Clean(p.newID) {
			alias.Action = "conflict"
			alias.Error = "alias path is the canonical album"
			continue
		}
		if err := inspectAliasParent(root, alias.Path); err != nil {
			alias.Action = "conflict"
			alias.Error = err.Error()
			continue
		}
		if p.newID != p.oldID && filepath.Clean(abs) == filepath.Clean(oldDir) {
			alias.Action = "create"
			continue
		}
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			alias.Action = "create"
			continue
		}
		if err != nil {
			alias.Action = "conflict"
			alias.Error = err.Error()
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			alias.Action = "conflict"
			alias.Error = "path exists and is not a symlink"
			continue
		}
		link, err := os.Readlink(abs)
		if err != nil {
			alias.Action = "conflict"
			alias.Error = err.Error()
			continue
		}
		if sameLinkTarget(link, alias.Target) {
			alias.Action = "keep"
			continue
		}
		owned, exists := previous[filepath.Clean(alias.Path)]
		if exists && owned.Target != "" && sameLinkTarget(link, owned.Target) {
			alias.Action = "replace"
			continue
		}
		alias.Action = "conflict"
		alias.Error = "path is occupied by an unmanaged symlink"
	}

	for i := range p.item.StaleAliases {
		stale := &p.item.StaleAliases[i]
		abs, err := safeLibraryPath(root, stale.Path)
		if err != nil {
			stale.Action = "conflict"
			stale.Error = err.Error()
			continue
		}
		if pathContainsAlias(p.newID, filepath.Clean(stale.Path)) {
			stale.Action = "conflict"
			stale.Error = "stale alias overlaps the canonical album"
			continue
		}
		if err := inspectAliasParent(root, stale.Path); err != nil {
			stale.Action = "conflict"
			stale.Error = err.Error()
			continue
		}
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			stale.Action = "absent"
			continue
		}
		if err != nil {
			stale.Action = "conflict"
			stale.Error = err.Error()
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			stale.Action = "conflict"
			stale.Error = "refusing to remove a non-symlink"
			continue
		}
		link, err := os.Readlink(abs)
		owned := previous[filepath.Clean(stale.Path)]
		if err != nil || owned.Target == "" || !sameLinkTarget(link, owned.Target) {
			stale.Action = "conflict"
			stale.Error = "stale link target changed"
			continue
		}
		stale.Action = "remove"
	}
}

func (p *migrationPlan) appendAliasErrors() {
	for _, alias := range p.item.DesiredAliases {
		if alias.Error != "" {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: %s", alias.Path, alias.Error))
		}
	}
	for _, alias := range p.item.StaleAliases {
		if alias.Error != "" {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("stale alias %s: %s", alias.Path, alias.Error))
		}
	}
}

func (m *Manager) applyFilingMigration(root string, p *migrationPlan) {
	if !p.valid {
		return
	}
	oldDir, err := safeLibraryPath(root, p.oldID)
	if err != nil {
		p.item.Errors = appendUniqueString(p.item.Errors, err.Error())
		return
	}
	sc, err := sidecar.Load(oldDir)
	if err != nil {
		p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("reload sidecar: %v", err))
		return
	}
	currentReleaseID := strings.TrimSpace(sc.MusicBrainz.ReleaseID)
	if !strings.EqualFold(currentReleaseID, p.releaseID) {
		p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("sidecar release ID changed: %q, planned %q", currentReleaseID, p.releaseID))
		return
	}

	p.previous = nil
	if sc.Filing != nil {
		p.previous = append(p.previous, sc.Filing.Aliases...)
	}
	p.recomputeStale()
	p.inspect(root)
	p.appendAliasErrors()

	move := p.newID != p.oldID
	if move && p.moveBlocked {
		return
	}

	newDir, err := safeLibraryPath(root, p.newID)
	if err != nil {
		p.item.Errors = appendUniqueString(p.item.Errors, err.Error())
		return
	}
	if move {
		if err := ensureAliasParent(root, p.newID); err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("create target parent: %v", err))
			return
		}
		if err := os.Rename(oldDir, newDir); err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("move %s to %s: %v", p.oldID, p.newID, err))
			return
		}
		p.item.Moved = true
	}

	targetDir := oldDir
	if move {
		targetDir = newDir
	}
	desiredFiling := &sidecar.Filing{
		Kind:       string(p.plan.Kind),
		ArtistID:   p.plan.Artist.ID,
		ArtistName: p.plan.Artist.Name,
		Reason:     p.plan.Reason,
	}
	ownedAliases, _ := reconcileAliasesWithResults(root, p.newID, p.previous, p.desired)
	desiredFiling.Aliases = ownedAliases
	if !sameSidecarFiling(sc.Filing, desiredFiling) {
		sc.Filing = desiredFiling
		if err := sidecar.Save(targetDir, sc); err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("save sidecar: %v", err))
		}
	}
	p.verifyAliases(root)

	if move {
		cleanupEmptyParents(root, oldDir)
	}
}

func (p *migrationPlan) verifyAliases(root string) {
	for _, alias := range p.item.DesiredAliases {
		if alias.Action == "conflict" {
			continue
		}
		abs, err := safeLibraryPath(root, alias.Path)
		if err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: %v", alias.Path, err))
			continue
		}
		info, err := os.Lstat(abs)
		if err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: %v", alias.Path, err))
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: path is not a symlink", alias.Path))
			continue
		}
		link, err := os.Readlink(abs)
		if err != nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: %v", alias.Path, err))
			continue
		}
		if !sameLinkTarget(link, alias.Target) {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("alias %s: target %q, want %q", alias.Path, link, alias.Target))
		}
	}
	for _, alias := range p.item.StaleAliases {
		if alias.Action != "remove" {
			continue
		}
		abs, err := safeLibraryPath(root, alias.Path)
		if err != nil {
			continue
		}
		if _, err := os.Lstat(abs); err == nil {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("stale alias %s still exists", alias.Path))
		} else if !errors.Is(err, os.ErrNotExist) {
			p.item.Errors = appendUniqueString(p.item.Errors, fmt.Sprintf("stale alias %s: %v", alias.Path, err))
		}
	}
}

func sameSidecarFiling(a, b *sidecar.Filing) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.ArtistID != b.ArtistID || a.ArtistName != b.ArtistName || a.Reason != b.Reason {
		return false
	}
	if len(a.Aliases) != len(b.Aliases) {
		return false
	}
	for i := range a.Aliases {
		if a.Aliases[i] != b.Aliases[i] {
			return false
		}
	}
	return true
}

func sameLinkTarget(link, want string) bool {
	return filepath.Clean(link) == filepath.Clean(filepath.FromSlash(want))
}

func appendUniqueString(list []string, value string) []string {
	for _, existing := range list {
		if existing == value {
			return list
		}
	}
	return append(list, value)
}

func cleanupEmptyParents(root, oldDir string) {
	rootClean := filepath.Clean(root)
	parent := filepath.Dir(filepath.Clean(oldDir))
	for {
		clean := filepath.Clean(parent)
		if clean == rootClean {
			return
		}
		rel, err := filepath.Rel(rootClean, clean)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		info, err := os.Lstat(clean)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return
		}
		if err := os.Remove(clean); err != nil {
			return
		}
		parent = filepath.Dir(clean)
	}
}
