package importer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/mb"
	"doppel.moe/katydid/internal/mb/mbtest"
	"doppel.moe/katydid/internal/sidecar"
	"doppel.moe/katydid/internal/testaudio"
)

func publishTrack(position int, title string, credits ...mb.ArtistCredit) mb.ReleaseTrack {
	track := mbtest.Track(position, title)
	track.ArtistCredit = credits
	return track
}

func supercellFeatRelease(id string) mb.Release {
	release := mbtest.SyntheticRelease(id, "rg-"+id, "supercell", "supercell feat. 初音ミク", "2008-01-01",
		mb.ReleaseMedia{Position: 1, Format: "CD", TrackCount: 2, Tracks: []mb.ReleaseTrack{
			publishTrack(1, "Kimi no Sekai", filingCredit(testArtistA, "supercell", ""), filingCredit(testArtistB, "初音ミク", "")),
			publishTrack(2, "Melt", filingCredit(testArtistA, "supercell", ""), filingCredit(testArtistB, "初音ミク", "")),
		}})
	release.ArtistCredit = []mb.ArtistCredit{
		filingCredit(testArtistA, "supercell", " feat. "),
		filingCredit(testArtistB, "初音ミク", ""),
	}
	return release
}

func supercellPartialRelease(id string) mb.Release {
	release := mbtest.SyntheticRelease(id, "rg-"+id, "supercell", "supercell feat. 初音ミク", "2008-01-01",
		mb.ReleaseMedia{Position: 1, Format: "CD", TrackCount: 2, Tracks: []mb.ReleaseTrack{
			publishTrack(1, "Kimi no Sekai", filingCredit(testArtistA, "supercell", ""), filingCredit(testArtistB, "初音ミク", "")),
			publishTrack(2, "Melt", filingCredit(testArtistA, "supercell", "")),
		}})
	release.ArtistCredit = []mb.ArtistCredit{
		filingCredit(testArtistA, "supercell", " feat. "),
		filingCredit(testArtistB, "初音ミク", ""),
	}
	return release
}

func supercellSoloRelease(id string) mb.Release {
	release := mbtest.SyntheticRelease(id, "rg-"+id, "supercell", "supercell", "2008-01-01",
		mb.ReleaseMedia{Position: 1, Format: "CD", TrackCount: 2, Tracks: []mb.ReleaseTrack{
			publishTrack(1, "Kimi no Sekai", filingCredit(testArtistA, "supercell", "")),
			publishTrack(2, "Melt", filingCredit(testArtistA, "supercell", "")),
		}})
	release.ArtistCredit = []mb.ArtistCredit{filingCredit(testArtistA, "supercell", "")}
	return release
}

func writeSupercellFiles(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	testaudio.MakeTrackedAlbum(t, src, "01 - Kimi no Sekai.flac", "Kimi no Sekai", "supercell feat. 初音ミク", "supercell feat. 初音ミク", "supercell", 1, 1, 2008)
	testaudio.MakeTrackedAlbum(t, src, "02 - Melt.flac", "Melt", "supercell feat. 初音ミク", "supercell feat. 初音ミク", "supercell", 2, 1, 2008)
	return src
}

func TestPublishFilingAliasAndIndex(t *testing.T) {
	release := supercellFeatRelease("rel-supercell")
	startMB(t, mbFixture{releases: []mb.Release{release}})
	root := t.TempDir()
	src := writeSupercellFiles(t)
	manager := newManager(t, root)

	result, err := manager.Import(context.Background(), Request{Dir: src, MBID: release.ID, By: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	canonical := filepath.Join("supercell", "2008 - supercell")
	if result.AlbumID != canonical {
		t.Fatalf("album id: got %q, want %q", result.AlbumID, canonical)
	}

	aliasRel := filepath.Join("初音ミク", "[katydid] 2008 - supercell")
	wantAlias := sidecar.Alias{ArtistID: testArtistB, ArtistName: "初音ミク", Path: aliasRel, Target: "../supercell/2008 - supercell"}
	sc, err := sidecar.Load(filepath.Join(root, canonical))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sc.AlbumArtist != "supercell feat. 初音ミク" {
		t.Errorf("sidecar album artist: %q", sc.AlbumArtist)
	}
	if sc.Filing == nil {
		t.Fatalf("sidecar filing is nil")
	}
	if sc.Filing.Kind != string(filingArtist) || sc.Filing.ArtistID != testArtistA || sc.Filing.ArtistName != "supercell" || sc.Filing.Reason != "album-feat" {
		t.Errorf("sidecar filing: %+v", sc.Filing)
	}
	if !reflect.DeepEqual(sc.Filing.Aliases, []sidecar.Alias{wantAlias}) {
		t.Errorf("sidecar filing aliases: %+v, want %+v", sc.Filing.Aliases, []sidecar.Alias{wantAlias})
	}

	aliasFull := filepath.Join(root, aliasRel)
	info, err := os.Lstat(aliasFull)
	if err != nil {
		t.Fatalf("lstat alias: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("alias is not a symlink")
	}
	target, err := os.Readlink(aliasFull)
	if err != nil {
		t.Fatalf("readlink alias: %v", err)
	}
	if target != "../supercell/2008 - supercell" {
		t.Errorf("alias target: got %q, want %q", target, "../supercell/2008 - supercell")
	}

	albums := manager.index.Albums(library.Query{})
	if len(albums) != 1 || albums[0].ID != canonical {
		t.Errorf("manager index albums: %+v", albums)
	}
	fresh := library.NewIndex(root)
	if err := fresh.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albums = fresh.Albums(library.Query{})
	if len(albums) != 1 || albums[0].ID != canonical {
		t.Errorf("fresh index albums: %+v", albums)
	}
}

func TestPublishFilingOmitsAliasWhenGuestAbsent(t *testing.T) {
	release := supercellPartialRelease("rel-partial")
	startMB(t, mbFixture{releases: []mb.Release{release}})
	root := t.TempDir()
	src := writeSupercellFiles(t)
	manager := newManager(t, root)

	result, err := manager.Import(context.Background(), Request{Dir: src, MBID: release.ID, By: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	canonical := filepath.Join("supercell", "2008 - supercell")
	if result.AlbumID != canonical {
		t.Fatalf("album id: got %q, want %q", result.AlbumID, canonical)
	}
	sc, err := sidecar.Load(filepath.Join(root, canonical))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sc.Filing == nil || sc.Filing.Kind != string(filingArtist) || sc.Filing.Reason != "album-feat" {
		t.Fatalf("sidecar filing: %+v", sc.Filing)
	}
	if len(sc.Filing.Aliases) != 0 {
		t.Errorf("filing aliases: %+v, want none", sc.Filing.Aliases)
	}
	aliasFull := filepath.Join(root, "初音ミク", "[katydid] 2008 - supercell")
	if _, err := os.Lstat(aliasFull); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("alias path should not exist, got err=%v", err)
	}
}

func TestPublishFilingAliasCollisionKeepsDirectory(t *testing.T) {
	release := supercellFeatRelease("rel-collision")
	startMB(t, mbFixture{releases: []mb.Release{release}})
	root := t.TempDir()
	aliasRel := filepath.Join("初音ミク", "[katydid] 2008 - supercell")
	collisionDir := filepath.Join(root, aliasRel)
	if err := os.MkdirAll(collisionDir, 0o755); err != nil {
		t.Fatalf("mkdir collision: %v", err)
	}
	sentinel := filepath.Join(collisionDir, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	src := writeSupercellFiles(t)
	manager := newManager(t, root)

	result, err := manager.Import(context.Background(), Request{Dir: src, MBID: release.ID, By: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if result.Status != statusImported {
		t.Fatalf("status: %q", result.Status)
	}
	info, err := os.Lstat(collisionDir)
	if err != nil {
		t.Fatalf("lstat collision dir: %v", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Errorf("collision path changed type: %v", info.Mode())
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "keep" {
		t.Errorf("sentinel after import: data=%q err=%v", string(data), err)
	}
	joined := strings.Join(result.Notes, "\n")
	if !strings.Contains(joined, aliasRel) || !strings.Contains(joined, "left unchanged") {
		t.Errorf("notes missing collision note: %q", joined)
	}
	sc, err := sidecar.Load(filepath.Join(root, result.AlbumID))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sc.Filing == nil || len(sc.Filing.Aliases) != 0 {
		t.Errorf("failed alias must not be recorded as owned: %+v", sc.Filing.Aliases)
	}
}

func TestPublishReplaceReconcilesOldAliases(t *testing.T) {
	feat := supercellFeatRelease("rel-feat")
	solo := supercellSoloRelease("rel-solo")
	startMB(t, mbFixture{releases: []mb.Release{feat, solo}})
	root := t.TempDir()
	src := writeSupercellFiles(t)
	manager := newManager(t, root)
	ctx := context.Background()

	if _, err := manager.Import(ctx, Request{Dir: src, MBID: feat.ID, By: "test"}); err != nil {
		t.Fatalf("first import: %v", err)
	}
	aliasRel := filepath.Join("初音ミク", "[katydid] 2008 - supercell")
	aliasFull := filepath.Join(root, aliasRel)
	if info, err := os.Lstat(aliasFull); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("first alias missing: info=%v err=%v", info, err)
	}

	unrelatedDir := filepath.Join(root, "Unrelated", "keep")
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatalf("mkdir unrelated: %v", err)
	}
	unrelatedSentinel := filepath.Join(unrelatedDir, "keep.txt")
	if err := os.WriteFile(unrelatedSentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write unrelated sentinel: %v", err)
	}
	unrelatedLink := filepath.Join(root, "unrelated-link")
	unrelatedTarget := filepath.Join("supercell", "2008 - supercell")
	if err := os.Symlink(unrelatedTarget, unrelatedLink); err != nil {
		t.Fatalf("symlink unrelated: %v", err)
	}

	result, err := manager.Import(ctx, Request{Dir: src, MBID: solo.ID, Replace: true, By: "test"})
	if err != nil {
		t.Fatalf("replace import: %v", err)
	}
	canonical := filepath.Join("supercell", "2008 - supercell")
	if result.AlbumID != canonical {
		t.Fatalf("album id: got %q, want %q", result.AlbumID, canonical)
	}
	if _, err := os.Lstat(aliasFull); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale alias still exists: err=%v", err)
	}
	data, err := os.ReadFile(unrelatedSentinel)
	if err != nil || string(data) != "keep" {
		t.Errorf("unrelated directory changed: data=%q err=%v", string(data), err)
	}
	if info, err := os.Lstat(unrelatedLink); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("unrelated symlink changed: info=%v err=%v", info, err)
	} else if target, err := os.Readlink(unrelatedLink); err != nil || target != unrelatedTarget {
		t.Errorf("unrelated symlink target: got %q err=%v", target, err)
	}
	sc, err := sidecar.Load(filepath.Join(root, canonical))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sc.Filing == nil || sc.Filing.Kind != string(filingArtist) || sc.Filing.Reason != "album-single" {
		t.Errorf("filing after replace: %+v", sc.Filing)
	}
	if len(sc.Filing.Aliases) != 0 {
		t.Errorf("filing aliases after replace: %+v", sc.Filing.Aliases)
	}
	trashEntries, err := os.ReadDir(filepath.Join(root, ".trash"))
	if err != nil || len(trashEntries) != 1 {
		t.Errorf("trash after replace: err=%v entries=%d", err, len(trashEntries))
	}
}

func TestPublishCollaborationNamespaceAndAliases(t *testing.T) {
	release := mbtest.SyntheticRelease("rel-collab", "rg-collab", "supercell", "Artist A & Artist B", "2008-01-01",
		mb.ReleaseMedia{Position: 1, Format: "CD", TrackCount: 2, Tracks: []mb.ReleaseTrack{
			publishTrack(1, "Kimi no Sekai", filingCredit(testArtistA, "Artist A", ""), filingCredit(testArtistB, "Artist B", "")),
			publishTrack(2, "Melt", filingCredit(testArtistA, "Artist A", ""), filingCredit(testArtistB, "Artist B", "")),
		}})
	release.ArtistCredit = []mb.ArtistCredit{
		filingCredit(testArtistA, "Artist A", " & "),
		filingCredit(testArtistB, "Artist B", ""),
	}
	startMB(t, mbFixture{releases: []mb.Release{release}})
	root := t.TempDir()
	src := t.TempDir()
	testaudio.MakeTrackedAlbum(t, src, "01 - Kimi no Sekai.flac", "Kimi no Sekai", "Artist A & Artist B", "Artist A & Artist B", "supercell", 1, 1, 2008)
	testaudio.MakeTrackedAlbum(t, src, "02 - Melt.flac", "Melt", "Artist A & Artist B", "Artist A & Artist B", "supercell", 2, 1, 2008)
	manager := newManager(t, root)

	result, err := manager.Import(context.Background(), Request{Dir: src, MBID: release.ID, By: "test"})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	canonical := filepath.Join("[katydid] Plural", "[katydid] Collaborations", "2008 - supercell")
	if result.AlbumID != canonical {
		t.Fatalf("album id: got %q, want %q", result.AlbumID, canonical)
	}
	wantAliases := []sidecar.Alias{
		{ArtistID: testArtistA, ArtistName: "Artist A", Path: filepath.Join("Artist A", "[katydid] 2008 - supercell"), Target: "../[katydid] Plural/[katydid] Collaborations/2008 - supercell"},
		{ArtistID: testArtistB, ArtistName: "Artist B", Path: filepath.Join("Artist B", "[katydid] 2008 - supercell"), Target: "../[katydid] Plural/[katydid] Collaborations/2008 - supercell"},
	}
	sc, err := sidecar.Load(filepath.Join(root, canonical))
	if err != nil {
		t.Fatalf("sidecar: %v", err)
	}
	if sc.Filing == nil || sc.Filing.Kind != string(filingCollaboration) || sc.Filing.ArtistName != "Artist A & Artist B" || sc.Filing.Reason != "track-collaboration" {
		t.Fatalf("sidecar filing: %+v", sc.Filing)
	}
	if !reflect.DeepEqual(sc.Filing.Aliases, wantAliases) {
		t.Errorf("filing aliases: %+v, want %+v", sc.Filing.Aliases, wantAliases)
	}
	wantTarget := filepath.ToSlash(filepath.Join("..", "[katydid] Plural", "[katydid] Collaborations", "2008 - supercell"))
	for _, alias := range wantAliases {
		full := filepath.Join(root, alias.Path)
		info, err := os.Lstat(full)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("alias %s missing: info=%v err=%v", alias.Path, info, err)
		}
		target, err := os.Readlink(full)
		if err != nil || target != wantTarget {
			t.Errorf("alias %s target: got %q err=%v, want %q", alias.Path, target, err, wantTarget)
		}
	}
	fresh := library.NewIndex(root)
	if err := fresh.Scan(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	albums := fresh.Albums(library.Query{})
	if len(albums) != 1 || albums[0].ID != canonical {
		t.Errorf("index albums: %+v", albums)
	}
}

func TestReconcileAliasesReplacesChangedManagedLink(t *testing.T) {
	root := t.TempDir()
	oldCanonical := filepath.Join("old", "2008 - album")
	newCanonical := filepath.Join("new", "2008 - album")
	managed := sidecar.Alias{ArtistID: "a", ArtistName: "Artist", Path: filepath.Join("Artist", "[katydid] 2008 - album")}
	unmanaged := sidecar.Alias{ArtistID: "b", ArtistName: "Guest", Path: filepath.Join("Guest", "[katydid] 2008 - album")}

	managedFull := filepath.Join(root, managed.Path)
	if err := os.MkdirAll(filepath.Dir(managedFull), 0o755); err != nil {
		t.Fatalf("mkdir managed: %v", err)
	}
	oldTarget, err := relativeAliasTarget(oldCanonical, managed.Path)
	if err != nil {
		t.Fatalf("old target: %v", err)
	}
	if err := os.Symlink(oldTarget, managedFull); err != nil {
		t.Fatalf("symlink managed: %v", err)
	}

	unmanagedFull := filepath.Join(root, unmanaged.Path)
	if err := os.MkdirAll(filepath.Dir(unmanagedFull), 0o755); err != nil {
		t.Fatalf("mkdir unmanaged: %v", err)
	}
	unmanagedTarget, err := relativeAliasTarget(filepath.Join("other", "2008 - album"), unmanaged.Path)
	if err != nil {
		t.Fatalf("unmanaged target: %v", err)
	}
	if err := os.Symlink(unmanagedTarget, unmanagedFull); err != nil {
		t.Fatalf("symlink unmanaged: %v", err)
	}

	managed.Target = oldTarget
	unmanaged.Target = unmanagedTarget
	notes := reconcileAliases(root, newCanonical, []sidecar.Alias{managed}, []sidecar.Alias{managed, unmanaged})
	wantTarget, err := relativeAliasTarget(newCanonical, managed.Path)
	if err != nil {
		t.Fatalf("new target: %v", err)
	}
	got, err := os.Readlink(managedFull)
	if err != nil || got != wantTarget {
		t.Errorf("managed link target: got %q err=%v, want %q", got, err, wantTarget)
	}
	got, err = os.Readlink(unmanagedFull)
	if err != nil || got != unmanagedTarget {
		t.Errorf("unmanaged link target: got %q err=%v, want %q", got, err, unmanagedTarget)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "alias replaced") {
		t.Errorf("notes missing replacement: %q", joined)
	}
	if !strings.Contains(joined, unmanaged.Path) || !strings.Contains(joined, "left unchanged") {
		t.Errorf("notes missing unmanaged collision: %q", joined)
	}
}

func TestReconcileAliasesPreservesStaleOccupiedPath(t *testing.T) {
	root := t.TempDir()
	previous := sidecar.Alias{ArtistID: "a", ArtistName: "Artist", Path: filepath.Join("Artist", "[katydid] 2008 - album")}
	occupied := filepath.Join(root, previous.Path)
	if err := os.MkdirAll(occupied, 0o755); err != nil {
		t.Fatalf("mkdir occupied: %v", err)
	}
	sentinel := filepath.Join(occupied, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	notes := reconcileAliases(root, filepath.Join("Canonical", "2008 - album"), []sidecar.Alias{previous}, nil)
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep" {
		t.Errorf("occupied path changed: data=%q err=%v", string(data), err)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, previous.Path) || !strings.Contains(joined, "left unchanged") {
		t.Errorf("notes missing stale collision: %q", joined)
	}
}

func TestReconcileAliasesRejectsSymlinkedParent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "Alias")); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	desired := sidecar.Alias{ArtistID: "a", ArtistName: "Alias", Path: filepath.Join("Alias", "[katydid] 2008 - album")}
	notes := reconcileAliases(root, filepath.Join("Canonical", "2008 - album"), nil, []sidecar.Alias{desired})
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatalf("read outside: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("symlinked parent was followed: %v", entries)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "symlink") {
		t.Errorf("notes missing symlinked parent rejection: %q", joined)
	}
}

func TestReconcileAliasesDoesNotClaimChangedTarget(t *testing.T) {
	root := t.TempDir()
	canonical := filepath.Join("Owner", "2008 - album")
	desired := sidecar.Alias{
		ArtistID:   "guest-id",
		ArtistName: "Guest",
		Path:       filepath.Join("Guest", "[katydid] 2008 - album"),
	}
	var err error
	desired.Target, err = relativeAliasTarget(canonical, desired.Path)
	if err != nil {
		t.Fatalf("plan target: %v", err)
	}
	full := filepath.Join(root, desired.Path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir alias parent: %v", err)
	}
	wrongTarget := "../Other/2008 - album"
	if err := os.Symlink(wrongTarget, full); err != nil {
		t.Fatalf("create unrelated link: %v", err)
	}

	owned, _ := reconcileAliasesWithResults(root, canonical, nil, []sidecar.Alias{desired})
	if len(owned) != 0 {
		t.Fatalf("unrelated link recorded as owned: %+v", owned)
	}
	owned, _ = reconcileAliasesWithResults(root, canonical, []sidecar.Alias{desired}, []sidecar.Alias{desired})
	if len(owned) != 0 {
		t.Fatalf("changed target claimed through old metadata: %+v", owned)
	}
	got, err := os.Readlink(full)
	if err != nil || got != wrongTarget {
		t.Fatalf("wrong-target link changed: target=%q err=%v", got, err)
	}

	owned, _ = reconcileAliasesWithResults(root, canonical, []sidecar.Alias{desired}, nil)
	if len(owned) != 0 {
		t.Fatalf("changed stale target treated as owned: %+v", owned)
	}
	if _, err := os.Lstat(full); err != nil {
		t.Fatalf("changed stale target was removed: %v", err)
	}
}
