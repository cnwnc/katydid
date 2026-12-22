package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/mb"
	"doppel.moe/katydid/internal/sidecar"
	"doppel.moe/katydid/internal/testaudio"
)

const migrationReleaseID = "rel-migrate"

func migrationFixture() mbFixture {
	release := filingRelease(
		[]mb.ArtistCredit{
			filingCredit(testArtistA, "supercell", " feat. "),
			filingCredit(testArtistB, "Miku", ""),
		},
		filingTrack(1,
			filingCredit(testArtistA, "supercell", ""),
			filingCredit(testArtistB, "Miku", ""),
		),
		filingTrack(2,
			filingCredit(testArtistA, "supercell", ""),
			filingCredit(testArtistB, "Miku", ""),
		),
	)
	release.ID = migrationReleaseID
	release.Title = "Different Release Title"
	release.Date = "2008-05-01"
	return mbFixture{releases: []mb.Release{*release}}
}

func setupMigrationAlbum(t *testing.T, root, albumID string, year int, filing *sidecar.Filing) string {
	t.Helper()
	dir := filepath.Join(root, albumID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir album: %v", err)
	}
	testaudio.MakeTracked(t, dir, "01 - Track 1.flac", "Track 1", "supercell", "supercell", 1, 1, 2008)
	testaudio.MakeTracked(t, dir, "02 - Track 2.flac", "Track 2", "supercell", "supercell", 2, 1, 2008)
	sc := &sidecar.Album{
		Album:       "supercell",
		AlbumArtist: "Various Artists",
		Year:        year,
		MusicBrainz: sidecar.MusicBrainz{ReleaseID: migrationReleaseID},
		Provenance:  sidecar.Provenance{Imported: time.Now().UTC(), By: "test"},
		Filing:      filing,
		Tracks: []sidecar.Track{
			{File: "01 - Track 1.flac", Title: "Track 1", Track: 1, Disc: 1},
			{File: "02 - Track 2.flac", Title: "Track 2", Track: 2, Disc: 1},
		},
	}
	if err := sidecar.Save(dir, sc); err != nil {
		t.Fatalf("save sidecar: %v", err)
	}
	return dir
}

func requireMigrationSymlink(t *testing.T, path, wantTarget string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s: not a symlink", path)
	}
	target, err := os.Readlink(path)
	if err != nil {
		t.Fatalf("readlink %s: %v", path, err)
	}
	if target != wantTarget {
		t.Errorf("%s target = %q, want %q", path, target, wantTarget)
	}
}

func requireNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s exists (err=%v), want absent", path, err)
	}
}

func TestMigrateFilingDryRunMakesNoChanges(t *testing.T) {
	startMB(t, migrationFixture())
	root := t.TempDir()
	oldID := filepath.Join("Various Artists", "2008 - supercell")
	newID := filepath.Join("supercell", "2008 - supercell")
	oldDir := setupMigrationAlbum(t, root, oldID, 2008, nil)
	manager := newManager(t, root)
	if err := manager.index.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	report, err := manager.MigrateFiling(context.Background(), false)
	if err != nil {
		t.Fatalf("migrate dry-run: %v", err)
	}
	if report.Applied || !report.DryRun {
		t.Errorf("report mode: applied=%v dry_run=%v", report.Applied, report.DryRun)
	}
	if len(report.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(report.Items))
	}
	item := report.Items[0]
	if item.OldCanonicalID != oldID || item.NewCanonicalID != newID {
		t.Errorf("canonical ids: %q -> %q", item.OldCanonicalID, item.NewCanonicalID)
	}
	if item.Kind != "artist" || item.Reason != "album-feat" {
		t.Errorf("kind/reason: %q / %q", item.Kind, item.Reason)
	}
	if !item.Move || item.Moved {
		t.Errorf("move flags: move=%v moved=%v", item.Move, item.Moved)
	}
	if len(item.Errors) != 0 {
		t.Errorf("errors: %v", item.Errors)
	}
	if len(item.DesiredAliases) != 1 {
		t.Fatalf("desired aliases = %+v, want one", item.DesiredAliases)
	}
	alias := item.DesiredAliases[0]
	if alias.Path != filepath.Join("Miku", "[katydid] 2008 - supercell") {
		t.Errorf("alias path = %q", alias.Path)
	}
	if alias.Target != "../supercell/2008 - supercell" {
		t.Errorf("alias target = %q", alias.Target)
	}
	if alias.Action != "create" {
		t.Errorf("alias action = %q, want create", alias.Action)
	}

	if _, err := sidecar.Load(oldDir); err != nil {
		t.Errorf("old sidecar after dry-run: %v", err)
	}
	requireNoPath(t, filepath.Join(root, newID))
	requireNoPath(t, filepath.Join(root, alias.Path))
	requireNoPath(t, filepath.Join(root, "musiclib.yaml"))
	sc, err := sidecar.Load(oldDir)
	if err != nil {
		t.Fatalf("load sidecar: %v", err)
	}
	if sc.Filing != nil {
		t.Errorf("dry-run wrote sidecar filing: %+v", sc.Filing)
	}
}

func TestMigrateFilingApplyMoveAliasAndIdempotence(t *testing.T) {
	startMB(t, migrationFixture())
	root := t.TempDir()
	oldID := filepath.Join("Various Artists", "supercell")
	newID := filepath.Join("supercell", "2008 - supercell")
	aliasPath := filepath.Join("Miku", "[katydid] 2008 - supercell")
	setupMigrationAlbum(t, root, oldID, 0, nil)
	manager := newManager(t, root)
	if err := manager.index.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	report, err := manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("migrate apply: %v", err)
	}
	if !report.Applied || report.DryRun {
		t.Errorf("report mode: applied=%v dry_run=%v", report.Applied, report.DryRun)
	}
	if len(report.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(report.Items))
	}
	item := report.Items[0]
	if len(item.Errors) != 0 {
		t.Fatalf("errors: %v", item.Errors)
	}
	if !item.Moved {
		t.Errorf("item was not moved: %+v", item)
	}
	requireNoPath(t, filepath.Join(root, oldID))
	requireNoPath(t, filepath.Join(root, "Various Artists"))
	sc, err := sidecar.Load(filepath.Join(root, newID))
	if err != nil {
		t.Fatalf("load migrated sidecar: %v", err)
	}
	if sc.Album != "supercell" || sc.Year != 0 {
		t.Errorf("sidecar title/year changed: %q / %d", sc.Album, sc.Year)
	}
	if sc.Filing == nil {
		t.Fatal("sidecar filing missing")
	}
	if sc.Filing.Kind != "artist" || sc.Filing.ArtistID != testArtistA || sc.Filing.ArtistName != "supercell" || sc.Filing.Reason != "album-feat" {
		t.Errorf("filing metadata: %+v", sc.Filing)
	}
	wantAliases := []sidecar.Alias{{
		ArtistID:   testArtistB,
		ArtistName: "Miku",
		Path:       aliasPath,
		Target:     "../supercell/2008 - supercell",
	}}
	if len(sc.Filing.Aliases) != len(wantAliases) || sc.Filing.Aliases[0] != wantAliases[0] {
		t.Errorf("filing aliases = %+v, want %+v", sc.Filing.Aliases, wantAliases)
	}
	requireMigrationSymlink(t, filepath.Join(root, aliasPath), "../supercell/2008 - supercell")
	requireNoPath(t, filepath.Join(root, "musiclib.yaml"))

	albums := manager.index.Albums(library.Query{})
	if len(albums) != 1 || albums[0].ID != newID {
		t.Errorf("index after apply = %+v", albums)
	}

	report, err = manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if len(report.Items) != 1 {
		t.Fatalf("second items = %d, want 1", len(report.Items))
	}
	item = report.Items[0]
	if len(item.Errors) != 0 {
		t.Errorf("second errors: %v", item.Errors)
	}
	if item.OldCanonicalID != newID || item.NewCanonicalID != newID || item.Move || item.Moved {
		t.Errorf("second item: %+v", item)
	}
	if len(item.DesiredAliases) != 1 || item.DesiredAliases[0].Action != "keep" {
		t.Errorf("second alias action: %+v", item.DesiredAliases)
	}
	requireMigrationSymlink(t, filepath.Join(root, aliasPath), "../supercell/2008 - supercell")

	if err := os.Remove(filepath.Join(root, aliasPath)); err != nil {
		t.Fatalf("remove alias for repair: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "Miku")); err != nil {
		t.Fatalf("remove alias parent: %v", err)
	}
	report, err = manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("repair apply: %v", err)
	}
	item = report.Items[0]
	if len(item.Errors) != 0 {
		t.Errorf("repair errors: %v", item.Errors)
	}
	if item.Move || item.Moved {
		t.Errorf("repair moved album: %+v", item)
	}
	if len(item.DesiredAliases) != 1 || item.DesiredAliases[0].Action != "create" {
		t.Errorf("repair alias action: %+v", item.DesiredAliases)
	}
	requireMigrationSymlink(t, filepath.Join(root, aliasPath), "../supercell/2008 - supercell")
}

func TestMigrateFilingApplyTargetCollisionLeavesOriginal(t *testing.T) {
	startMB(t, migrationFixture())
	root := t.TempDir()
	oldID := filepath.Join("Various Artists", "2008 - supercell")
	newID := filepath.Join("supercell", "2008 - supercell")
	oldDir := setupMigrationAlbum(t, root, oldID, 2008, nil)
	newDir := filepath.Join(root, newID)
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	marker := filepath.Join(newDir, "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	manager := newManager(t, root)
	if err := manager.index.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	report, err := manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("migrate apply: %v", err)
	}
	if len(report.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(report.Items))
	}
	item := report.Items[0]
	if len(item.Errors) == 0 {
		t.Errorf("expected collision error: %+v", item)
	}
	if item.Moved {
		t.Errorf("collision still moved album: %+v", item)
	}
	if _, err := sidecar.Load(oldDir); err != nil {
		t.Errorf("old sidecar missing after collision: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("target marker changed: %v", err)
	}
	requireNoPath(t, filepath.Join(root, "Miku", "[katydid] 2008 - supercell"))
}

func TestMigrateFilingStaleAliasCleanupLeavesUnrelatedPaths(t *testing.T) {
	startMB(t, migrationFixture())
	root := t.TempDir()
	oldID := filepath.Join("Various Artists", "2008 - supercell")
	oldDir := setupMigrationAlbum(t, root, oldID, 2008, nil)
	stalePath := filepath.Join("Old Alias", "[katydid] 2008 - supercell")
	staleAbs := filepath.Join(root, stalePath)
	if err := os.MkdirAll(filepath.Dir(staleAbs), 0o755); err != nil {
		t.Fatalf("mkdir stale parent: %v", err)
	}
	staleTarget, err := filepath.Rel(filepath.Dir(staleAbs), oldDir)
	if err != nil {
		t.Fatalf("stale rel: %v", err)
	}
	if err := os.Symlink(staleTarget, staleAbs); err != nil {
		t.Fatalf("stale symlink: %v", err)
	}
	unrelatedDir := filepath.Join(root, "Unrelated")
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatalf("mkdir unrelated: %v", err)
	}
	unrelatedLink := filepath.Join(unrelatedDir, "keep link")
	unrelatedTarget, err := filepath.Rel(unrelatedDir, oldDir)
	if err != nil {
		t.Fatalf("unrelated rel: %v", err)
	}
	if err := os.Symlink(unrelatedTarget, unrelatedLink); err != nil {
		t.Fatalf("unrelated symlink: %v", err)
	}
	unrelatedFile := filepath.Join(unrelatedDir, "keep.txt")
	if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("unrelated file: %v", err)
	}

	previous := &sidecar.Filing{
		Kind:       "artist",
		ArtistID:   testArtistA,
		ArtistName: "supercell",
		Reason:     "legacy",
		Aliases: []sidecar.Alias{{
			ArtistID:   testArtistB,
			ArtistName: "Miku",
			Path:       stalePath,
			Target:     staleTarget,
		}},
	}
	sc, err := sidecar.Load(oldDir)
	if err != nil {
		t.Fatalf("load sidecar: %v", err)
	}
	sc.Filing = previous
	if err := sidecar.Save(oldDir, sc); err != nil {
		t.Fatalf("save sidecar: %v", err)
	}
	manager := newManager(t, root)
	if err := manager.index.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	report, err := manager.MigrateFiling(context.Background(), false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if len(report.Items) != 1 || len(report.Items[0].StaleAliases) != 1 {
		t.Fatalf("dry-run stale aliases: %+v", report.Items)
	}
	stale := report.Items[0].StaleAliases[0]
	if stale.Path != stalePath || stale.Action != "remove" {
		t.Errorf("dry-run stale: %+v", stale)
	}
	requireMigrationSymlink(t, staleAbs, staleTarget)

	report, err = manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(report.Items) != 1 || len(report.Items[0].Errors) != 0 {
		t.Errorf("apply item: %+v", report.Items)
	}
	requireNoPath(t, staleAbs)
	requireMigrationSymlink(t, unrelatedLink, unrelatedTarget)
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Errorf("unrelated file changed: %v", err)
	}
	sc, err = sidecar.Load(filepath.Join(root, "supercell", "2008 - supercell"))
	if err != nil {
		t.Fatalf("load migrated sidecar: %v", err)
	}
	if sc.Filing == nil || len(sc.Filing.Aliases) != 1 {
		t.Fatalf("filing aliases after cleanup: %+v", sc.Filing)
	}
	if sc.Filing.Aliases[0].Path != filepath.Join("Miku", "[katydid] 2008 - supercell") {
		t.Errorf("remaining alias = %+v", sc.Filing.Aliases)
	}
	requireMigrationSymlink(t, filepath.Join(root, "Miku", "[katydid] 2008 - supercell"), "../supercell/2008 - supercell")
}

func TestMigrateFilingRejectsSymlinkedAliasParent(t *testing.T) {
	startMB(t, migrationFixture())
	root := t.TempDir()
	setupMigrationAlbum(t, root, filepath.Join("Various Artists", "2008 - supercell"), 2008, nil)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "Miku")); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	manager := newManager(t, root)
	if err := manager.index.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}

	report, err := manager.MigrateFiling(context.Background(), false)
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if len(report.Items) != 1 || len(report.Items[0].DesiredAliases) != 1 {
		t.Fatalf("dry-run aliases: %+v", report.Items)
	}
	alias := report.Items[0].DesiredAliases[0]
	if alias.Action != "conflict" {
		t.Fatalf("dry-run alias action = %q, want conflict", alias.Action)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("dry-run wrote outside library: entries=%v err=%v", entries, err)
	}

	report, err = manager.MigrateFiling(context.Background(), true)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(report.Items[0].Errors) == 0 {
		t.Fatal("apply did not report symlinked alias parent")
	}
	entries, err = os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Fatalf("apply wrote outside library: entries=%v err=%v", entries, err)
	}
}
