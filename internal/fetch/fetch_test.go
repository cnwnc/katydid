package fetch_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"doppel.moe/katydid/internal/api"
	"doppel.moe/katydid/internal/fetch"
	"doppel.moe/katydid/internal/importer"
	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/match"
	"doppel.moe/katydid/internal/slskd"
)

type fakeSlskd struct {
	searches    map[string]*slskd.Search
	enqueued    map[string][]slskd.File
	downloads   []slskd.UserResponse
	createErr   error
	enqueuedSeq []string
	failEnqueue map[string]error
	removed     []removedTransfer
}

type removedTransfer struct {
	user, id string
	local    bool
}

func newFakeSlskd() *fakeSlskd {
	return &fakeSlskd{searches: map[string]*slskd.Search{}, enqueued: map[string][]slskd.File{}}
}

func (f *fakeSlskd) CreateSearch(_ context.Context, req slskd.SearchRequest) (*slskd.Search, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	search := &slskd.Search{ID: fmt.Sprintf("search-%d", len(f.searches)+1), SearchText: req.SearchText}
	f.searches[search.ID] = search
	return search, nil
}

func (f *fakeSlskd) Search(_ context.Context, id string, _ bool) (*slskd.Search, error) {
	search, ok := f.searches[id]
	if !ok {
		return nil, errors.New("no such search")
	}
	return search, nil
}

func (f *fakeSlskd) DeleteSearch(_ context.Context, id string) error {
	delete(f.searches, id)
	return nil
}

func (f *fakeSlskd) EnqueueDownloads(_ context.Context, username string, files []slskd.File) error {
	if err := f.failEnqueue[username]; err != nil {
		return err
	}
	f.enqueued[username] = append(f.enqueued[username], files...)
	f.enqueuedSeq = append(f.enqueuedSeq, username)
	return nil
}

func (f *fakeSlskd) Downloads(_ context.Context) ([]slskd.UserResponse, error) {
	return f.downloads, nil
}

func (f *fakeSlskd) RemoveDownload(_ context.Context, username, id string, remove bool) error {
	f.removed = append(f.removed, removedTransfer{user: username, id: id, local: remove})
	for _, user := range f.downloads {
		if user.Username != username {
			continue
		}
		for _, dir := range user.Directories {
			kept := dir.Files[:0]
			for _, transfer := range dir.Files {
				if transfer.ID != id {
					kept = append(kept, transfer)
				}
			}
			dir.Files = kept
		}
	}
	return nil
}

type fakeKatyd struct {
	resolve         api.ResolveResponse
	resolveErr      error
	resolves        int
	imported        []importer.Request
	importDirFiles  [][]string
	importResult    importer.Result
	decided         []string
	decideResult    importer.Result
	recorded        map[string]importer.Result
	resolveGroup    api.ResolveResponse
	resolveGroupFor string
	albums          api.AlbumsResponse
}

func (f *fakeKatyd) Resolve(_ string, _ string, _ int, _ string) (api.ResolveResponse, error) {
	f.resolves++
	return f.resolve, f.resolveErr
}

func (f *fakeKatyd) Albums(_ library.Query) (api.AlbumsResponse, error) {
	return f.albums, nil
}

func (f *fakeKatyd) Import(req importer.Request) (importer.Result, error) {
	f.imported = append(f.imported, req)
	if entries, err := os.ReadDir(req.Dir); err == nil {
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		f.importDirFiles = append(f.importDirFiles, names)
	}
	return f.importResult, nil
}

func (f *fakeKatyd) Decide(token string, _ importer.DecideInput) (importer.Result, error) {
	f.decided = append(f.decided, token)
	return f.decideResult, nil
}

func harness(t *testing.T, slskdFake *fakeSlskd, katydFake *fakeKatyd, tune ...func(*fetch.Config)) (*fetch.Orchestrator, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := fetch.OpenStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	cfg := fetch.Config{
		Slskd:        slskdFake,
		Katyd:        katydFake,
		DownloadsDir: filepath.Join(dir, "downloads"),
	}
	for _, f := range tune {
		f(&cfg)
	}
	return fetch.New(store, cfg), dir
}

func find(t *testing.T, orchestrator *fetch.Orchestrator, id string) fetch.Want {
	t.Helper()
	want, ok := orchestrator.Want(id)
	if !ok {
		t.Fatalf("want %s vanished", id)
	}
	return want
}

func TestQueuedToSearchingOnAutoResolve(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 1998, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("state = %q, want searching", want.State)
	}
	if want.TrackCount != 2 {
		t.Fatalf("track count = %d, want 2", want.TrackCount)
	}
	if len(slskdFake.searches) != 1 {
		t.Fatalf("searches = %d, want 1", len(slskdFake.searches))
	}
}

func TestWantAlreadyInLibrarySkipsFetch(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	katydFake.albums = api.AlbumsResponse{Albums: []library.Album{{
		ID:   "Saetia/1998 - Saetia",
		Meta: library.Meta{ReleaseID: "r1"},
	}}}
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saeita", Album: "saeita", Year: 0, GroupID: "rg-1"})
	orchestrator.Tick(context.Background())
	got := find(t, orchestrator, want.ID)
	if got.State != fetch.StateImported || got.AlbumID != "Saetia/1998 - Saetia" {
		t.Fatalf("state %q album %q err %q, want imported without fetching", got.State, got.AlbumID, got.Error)
	}
	if len(slskdFake.enqueuedSeq) != 0 {
		t.Fatalf("nothing should be downloaded: %+v", slskdFake.enqueuedSeq)
	}
	if len(got.Notes) == 0 || !strings.Contains(got.Notes[0], "already in the library") {
		t.Fatalf("notes should explain the skip: %+v", got.Notes)
	}
}

func TestResolvedNamesRecordedTypedKept(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	katydFake.resolveGroup.Candidates[0].Artist = "Saetia"
	katydFake.resolveGroup.Candidates[0].Title = "Saetia"
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saeita", Album: "saeita", Year: 0, GroupID: "rg-1"})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.ReleaseArtist != "Saetia" || want.ReleaseTitle != "Saetia" {
		t.Fatalf("resolved names = %q / %q", want.ReleaseArtist, want.ReleaseTitle)
	}
	if want.Artist != "saeita" || want.Album != "saeita" {
		t.Fatalf("typed specifier should be kept: %q / %q", want.Artist, want.Album)
	}
}

func TestMissingFileRetriesThenFailsNamed(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, root := harness(t, slskdFake, katydFake, func(c *fetch.Config) { c.BindRetry = time.Nanosecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
		{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900},
	}}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	os.WriteFile(filepath.Join(localDir, "01 - vault.flac"), make([]byte, 500), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900, State: "Completed, Succeeded"},
	}}}}}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading || w.Error != "" {
		t.Fatalf("missing file should wait, not fail: state %q err %q", w.State, w.Error)
	}
	if w.Paths[`dir\SAETIA\01 - vault.flac`] == "" {
		t.Fatalf("found file should be bound: %+v", w.Paths)
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateFailed || !strings.Contains(w.Error, "02 - orbit.flac") {
		t.Fatalf("stale missing file should fail naming it: state %q err %q", w.State, w.Error)
	}
}

func TestDuplicateCopyFailsNamingBoth(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
	}}}
	orchestrator.Tick(context.Background())
	for _, dir := range []string{"SAETIA", "SAETIA.1"} {
		os.MkdirAll(filepath.Join(root, "downloads", dir), 0o755)
		os.WriteFile(filepath.Join(root, "downloads", dir, "01 - vault.flac"), make([]byte, 500), 0o644)
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
	}}}}}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateFailed || !strings.Contains(w.Error, "found at") || !strings.Contains(w.Error, "delete the stale copy") {
		t.Fatalf("duplicate copies should fail loud: state %q err %q", w.State, w.Error)
	}
}

func TestVanishedBindingRebindsAfterReboot(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
		{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900},
	}}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	file := filepath.Join(localDir, "01 - vault.flac")
	os.WriteFile(file, make([]byte, 500), 0o644)
	// track 2 is still transferring: track 1 can bind but nothing imports
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900, State: "Downloading"},
	}}}}}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Paths[`dir\SAETIA\01 - vault.flac`] == "" {
		t.Fatalf("file should be bound: %+v", w.Paths)
	}
	// tmpfs wiped the tree (reboot): the binding dangles and must drop,
	// and nothing may import from dangling links
	os.Remove(file)
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Paths != nil && w.Paths[`dir\SAETIA\01 - vault.flac`] != "" {
		t.Fatalf("dangling binding should be dropped: %+v", w.Paths)
	}
	if w.StagingDir != "" {
		t.Fatalf("staging must not be built from dangling bindings: %q", w.StagingDir)
	}
	if w.State != fetch.StateDownloading {
		t.Fatalf("want should wait for the rebind: state %q err %q", w.State, w.Error)
	}
	// the file lands again and the slot rebinds
	os.WriteFile(file, make([]byte, 500), 0o644)
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Paths[`dir\SAETIA\01 - vault.flac`] == "" {
		t.Fatalf("file should rebind: %+v", w.Paths)
	}
}

func TestTerminalWantsReapWithTheirFiles(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
	}}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	file := filepath.Join(localDir, "01 - vault.flac")
	os.WriteFile(file, make([]byte, 500), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
	}}}}}
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "x"}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateImported {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("imported want should purge its download: %v", err)
	}
	// reopen with an expired window, as after a config change plus restart
	store, err := fetch.OpenStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	expired := fetch.New(store, fetch.Config{
		Slskd:          slskdFake,
		Katyd:          katydFake,
		DownloadsDir:   filepath.Join(root, "downloads"),
		ExpireTerminal: time.Nanosecond,
	})
	expired.Tick(context.Background())
	if _, ok := expired.Want(want.ID); ok {
		t.Fatalf("expired imported want should be reaped")
	}
}

func TestNeedsDecisionExpiresAfterADay(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
	}}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	file := filepath.Join(localDir, "01 - vault.flac")
	os.WriteFile(file, make([]byte, 500), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
	}}}}}
	katydFake.importResult = importer.Result{Status: "needs_decision", Decision: &importer.Decision{Token: "tok-1"}}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateNeedsPick {
		t.Fatalf("state %q, want needs_decision", w.State)
	}
	// still inside the window: files must survive the parked decision
	orchestrator.Tick(context.Background())
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("parked decision needs its files: %v", err)
	}
	if _, ok := orchestrator.Want(want.ID); !ok {
		t.Fatalf("parked want should survive inside the window")
	}
	// reopen the store with an expired window, as after a config change
	// plus restart; the decision is gone and the downloads with it
	store, err := fetch.OpenStore(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	expired := fetch.New(store, fetch.Config{
		Slskd:               slskdFake,
		Katyd:               katydFake,
		DownloadsDir:        filepath.Join(root, "downloads"),
		ExpireNeedsDecision: time.Nanosecond,
		ExpireTerminal:      time.Hour,
	})
	expired.Tick(context.Background())
	w = find(t, expired, want.ID)
	if w.State != fetch.StateFailed || !strings.Contains(w.Error, "expired") {
		t.Fatalf("expired decision should fail the want: state %q err %q", w.State, w.Error)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("expired decision should purge its downloads: %v", err)
	}
}

func TestZombieTransfersBindFromDisk(t *testing.T) {
	// the tmpfs-fill incident: slskd's transfer entries never went
	// terminal, but every file is on disk — the want must finish anyway
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "x"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
	}}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	os.WriteFile(filepath.Join(localDir, "01 - vault.flac"), make([]byte, 500), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Queued"},
	}}}}}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateImported {
		t.Fatalf("files on disk should import despite zombie transfers: state %q err %q", w.State, w.Error)
	}
}

func TestPeerSwitchKeepsStagedFiles(t *testing.T) {
	// one slot bound, one permanently failing: exhausting retries must
	// one slot bound, one permanently failing: exhausting retries hands
	// just that slot to failover (searching), never touching the staged
	// file and never switching the whole want
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\02 - orbit (other rip).flac`, Size: 910},
		}},
	}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	staged := filepath.Join(localDir, "01 - vault.flac")
	os.WriteFile(staged, make([]byte, 500), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 900, State: "Completed, Errored", Exception: strPtr("File not shared.")},
	}}}}}
	for i := 0; i < 3; i++ {
		orchestrator.Tick(context.Background())
		w = find(t, orchestrator, want.ID)
		if w.State != fetch.StateDownloading {
			t.Fatalf("tick %d: state %q err %q, want still retrying", i+1, w.State, w.Error)
		}
		if len(w.ExcludedPeers) != 0 {
			t.Fatalf("tick %d: a single file failure must not switch the peer", i+1)
		}
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged file must survive: %v", err)
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateSearching || len(w.Excluded) != 1 || w.Excluded[`dir\SAETIA\02 - orbit.flac`] != "peer" {
		t.Fatalf("fourth failure should hand the slot to failover: state %q excluded %v", w.State, w.Excluded)
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading || w.Owners[`x\saetia\02 - orbit (other rip).flac`] != "other" {
		t.Fatalf("orbit should be re-sourced from other: state %q owners %v err %q", w.State, w.Owners, w.Error)
	}
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged file must survive failover: %v", err)
	}
	if len(w.Enqueued) != 2 {
		t.Fatalf("enqueued should be 2 (1 kept + 1 re-sourced): %d", len(w.Enqueued))
	}
}

func TestFlacPoolSplitsAcrossPeers(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	// a 4-track album, no single flac host complete; two partilists
	// whose union covers it (meets the 2-tracks-per-lane minimum),
	// lossy full-album host present but outclassed per policy
	katydFake = autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, root = harness(t, slskdFake, katydFake)
	want, _ = orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	search = slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "halfa", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `a\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `a\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "halfb", Files: []slskd.File{
			{Filename: `b\saetia\03 - storm.flac`, Size: 29},
			{Filename: `b\saetia\04 - ground.flac`, Size: 39},
		}},
		{Username: "lossy", Files: []slskd.File{
			{Filename: `c\saetia\01 - vault.mp3`, Size: 5},
			{Filename: `c\saetia\03 - storm.mp3`, Size: 7},
		}},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if w.Owners[`a\SAETIA\01 - vault.flac`] != "halfa" || w.Owners[`b\saetia\03 - storm.flac`] != "halfb" {
		t.Fatalf("flac slots should split across the two flac peers: %v", w.Owners)
	}
	if len(slskdFake.enqueued["halfa"]) != 2 || len(slskdFake.enqueued["halfb"]) != 2 {
		t.Fatalf("each pool peer should carry two files: %v", slskdFake.enqueued)
	}
	if len(slskdFake.enqueued["lossy"]) != 0 {
		t.Fatalf("lossy host must never join a flac pool: %v", slskdFake.enqueued["lossy"])
	}
	held := false
	for _, note := range w.Notes {
		if strings.Contains(note, "pooling") {
			held = true
		}
	}
	if !held {
		t.Fatalf("pooling should be noted: %+v", w.Notes)
	}
	// all four files land and import as one album
	os.MkdirAll(filepath.Join(root, "downloads", "a"), 0o755)
	os.MkdirAll(filepath.Join(root, "downloads", "b"), 0o755)
	os.WriteFile(filepath.Join(root, "downloads", "a", "01 - vault.flac"), make([]byte, 9), 0o644)
	os.WriteFile(filepath.Join(root, "downloads", "a", "02 - orbit.flac"), make([]byte, 19), 0o644)
	os.WriteFile(filepath.Join(root, "downloads", "b", "03 - storm.flac"), make([]byte, 29), 0o644)
	os.WriteFile(filepath.Join(root, "downloads", "b", "04 - ground.flac"), make([]byte, 39), 0o644)
	slskdFake.downloads = []slskd.UserResponse{
		{Username: "halfa", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `a\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
			{ID: "t2", Filename: `a\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Succeeded"},
		}}}},
		{Username: "halfb", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t3", Filename: `b\saetia\03 - storm.flac`, Size: 29, State: "Completed, Succeeded"},
			{ID: "t4", Filename: `b\saetia\04 - ground.flac`, Size: 39, State: "Completed, Succeeded"},
		}}}},
	}
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "x"}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateImported {
		t.Fatalf("pooled album should import: state %q err %q", w.State, w.Error)
	}
	if got := katydFake.importDirFiles[0]; len(got) != 4 {
		t.Fatalf("staged %v, want all four pool files", got)
	}
}

func TestCompleteHostJoinsPool(t *testing.T) {
	// one flac host with the whole album plus two partilists: the pool
	// splits across the biggest flac contributors — speed comes from
	// lanes, flac is flac. The complete host is not capped to a slice:
	// it joins as a lane and carries what the projected-time
	// assignment wins, which can outweigh its share.
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "full", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `f\01 - vault.flac`, Size: 9},
			{Filename: `f\02 - orbit.flac`, Size: 19},
			{Filename: `f\03 - storm.flac`, Size: 29},
			{Filename: `f\04 - ground.flac`, Size: 39},
		}},
		{Username: "halfa", Files: []slskd.File{
			{Filename: `a\01 - vault.flac`, Size: 9},
			{Filename: `a\02 - orbit.flac`, Size: 19},
		}},
		{Username: "halfb", Files: []slskd.File{
			{Filename: `b\03 - storm.flac`, Size: 29},
			{Filename: `b\04 - ground.flac`, Size: 39},
		}},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	// lanes = min(4 tracks/2 min share, maxLanes, peers) = 2, taken from
	// the biggest flac contributors: full and halfa. Each track goes to
	// the feasible lane whose projected completion time dips lowest;
	// no speeds are reported so both lanes equalize bytes, halfa only
	// holds two of the four tracks, so it ends up with one and full
	// with three.
	if w.Owners[`a\02 - orbit.flac`] != "halfa" {
		t.Fatalf("halfa should carry orbit: %v", w.Owners)
	}
	if w.Owners[`f\01 - vault.flac`] != "full" || w.Owners[`f\03 - storm.flac`] != "full" {
		t.Fatalf("full should carry its lanes: %v", w.Owners)
	}
	if len(slskdFake.enqueued["full"]) != 3 || len(slskdFake.enqueued["halfa"]) != 1 {
		t.Fatalf("lane shares off: %v", slskdFake.enqueued)
	}
	if len(slskdFake.enqueued["halfb"]) != 0 {
		t.Fatalf("only the top-2 flac peers should be lanes: %v", slskdFake.enqueued)
	}
}

func TestFlacGapFallsBackToSingleHost(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	// the flac union misses a track, but a lossy host has everything:
	// per policy the lossy host takes the whole album, unsplit
	search.Responses = []slskd.Response{
		{Username: "halfflac", Files: []slskd.File{
			{Filename: `a\01 - vault.flac`, Size: 9},
		}},
		{Username: "allmp3", Files: []slskd.File{
			{Filename: `b\01 - vault.mp3`, Size: 5},
			{Filename: `b\02 - orbit.mp3`, Size: 6},
		}},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if len(slskdFake.enqueued["allmp3"]) != 2 {
		t.Fatalf("lossy host should carry the whole album: %v", slskdFake.enqueued)
	}
	if len(slskdFake.enqueued["halfflac"]) != 0 {
		t.Fatalf("a flac gap disqualifies the pool entirely: %v", slskdFake.enqueued)
	}
	for _, file := range w.Enqueued {
		if w.Owners[file.Filename] != "allmp3" {
			t.Fatalf("everything should belong to the lossy host: %v", w.Owners)
		}
	}
}

func TestPoolSlotFailsOverToFlacPeer(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "halfa", Files: []slskd.File{
			{Filename: `a\01 - vault.flac`, Size: 9},
			{Filename: `a\02 - orbit.flac`, Size: 19},
		}},
		{Username: "halfb", Files: []slskd.File{
			{Filename: `b\03 - storm.flac`, Size: 29},
			{Filename: `b\04 - ground.flac`, Size: 39},
		}},
		{Username: "halfc", Files: []slskd.File{
			{Filename: `c\01 - vault.flac`, Size: 12},
			{Filename: `c\02 - orbit.flac`, Size: 22},
		}},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Owners[`a\01 - vault.flac`] != "halfa" || w.Owners[`b\03 - storm.flac`] != "halfb" {
		t.Fatalf("initial split wrong: %v", w.Owners)
	}
	// halfa permanently refuses its files; both slots move to halfc's
	// flac (the load-preference would pick halfb for one, but halfb
	// lacks those tracks), halfb's own slots untouched
	slskdFake.downloads = []slskd.UserResponse{{Username: "halfa", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `a\01 - vault.flac`, Size: 9, State: "Completed, Errored", Exception: strPtr("File not shared.")},
		{ID: "t2", Filename: `a\02 - orbit.flac`, Size: 19, State: "Completed, Errored", Exception: strPtr("File not shared.")},
	}}}}}
	for i := 0; i < 4; i++ {
		orchestrator.Tick(context.Background())
	}
	// tick 5: the failover round re-sources the dead slots
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Owners[`c\01 - vault.flac`] != "halfc" || w.Owners[`c\02 - orbit.flac`] != "halfc" {
		t.Fatalf("failed slots should move to halfc's flac: owners %v state %q err %q", w.Owners, w.State, w.Error)
	}
	if w.Owners[`b\03 - storm.flac`] != "halfb" {
		t.Fatalf("healthy slots should be untouched: %v", w.Owners)
	}
	if len(w.Enqueued) != 4 {
		t.Fatalf("enqueued %d, want all four tracks still planned", len(w.Enqueued))
	}
}

func TestPinnedGroupSkipsGroupSearch(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: "rg-1"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("state = %q (%s), want searching", want.State, want.Error)
	}
	if want.GroupID != "rg-1" {
		t.Fatalf("group = %q, want the pinned rg-1", want.GroupID)
	}
	if want.TrackCount != 2 || len(want.TrackTitles) != 2 {
		t.Fatalf("track shape = %d titles %d, want the pinned group release", want.TrackCount, len(want.TrackTitles))
	}
	if katydFake.resolves != 0 {
		t.Fatalf("group search resolve calls = %d, want 0", katydFake.resolves)
	}
}

func TestLowConfidenceGatesOnReleasePick(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := &fakeKatyd{
		resolve: api.ResolveResponse{
			Candidates: []match.Candidate{
				{ReleaseID: "r1", TitleSim: 0.7, ArtistSim: 1},
				{ReleaseID: "r2", TitleSim: 0.65, ArtistSim: 0.9},
			},
			Auto: false,
		},
		resolveGroup:    api.ResolveResponse{Candidates: []match.Candidate{{ReleaseID: "r2-rel", TrackCount: 12, TitleSim: 1, ArtistSim: 1, TrackTitles: []string{"A", "B"}}}, Auto: true},
		resolveGroupFor: "r2",
	}
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "drukqs", Album: "drukqs", Year: 2001, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateNeedsRelease {
		t.Fatalf("state = %q, want needs_release", want.State)
	}
	if len(slskdFake.searches) != 0 {
		t.Fatalf("no search should exist before the pick")
	}
	decided, err := orchestrator.Decide(context.Background(), want.ID, 2, false)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if decided.State != fetch.StateSearching {
		t.Fatalf("state = %q, want searching", decided.State)
	}
	if decided.TrackCount != 12 {
		t.Fatalf("track count = %d, want 12 from picked candidate", decided.TrackCount)
	}
	if _, err := orchestrator.Decide(context.Background(), want.ID, 1, false); err == nil {
		t.Fatalf("second decide on searching want should fail")
	}
}

func TestSearchToDownloadPicksBestDirectory(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	searchID := want.SearchID
	slskdFake.searches[searchID].IsComplete = true
	slskdFake.searches[searchID].Responses = []slskd.Response{
		{
			Username: "flacless", HasFreeUploadSlot: true, UploadSpeed: 1000000,
			Files: []slskd.File{
				{Filename: `Music\Saetia\Saetia - 1998\01.mp3`, Size: 100},
				{Filename: `Music\Saetia\Saetia - 1998\02.mp3`, Size: 101},
			},
		},
		{
			Username: "flacpeer", QueueLength: 5,
			Files: []slskd.File{
				{Filename: `SAETIA\SAETIA 1998\01 - vault.flac`, Size: 200},
				{Filename: `SAETIA\SAETIA 1998\02 - orbit.flac`, Size: 201},
			},
		},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("state = %q, want downloading", want.State)
	}
	if want.Peer != "flacpeer" {
		t.Fatalf("peer = %q, want flacpeer (lossless beats free slot)", want.Peer)
	}
	if len(want.Enqueued) != 2 {
		t.Fatalf("enqueued = %d files, want 2", len(want.Enqueued))
	}
	enqueued := slskdFake.enqueued["flacpeer"]
	if len(enqueued) != 2 || enqueued[0].Size != 200 {
		t.Fatalf("enqueued at slskd = %+v", enqueued)
	}
}

func TestDownloadToImportHappyPath(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "saetia_saetia_1998"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files:    []slskd.File{{Filename: `dir\SAETIA\01 - vault.flac`, Size: 500}},
	}}
	orchestrator.Tick(context.Background())

	downloads := filepath.Join(root, "downloads")
	localDir := filepath.Join(downloads, "SAETIA")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "01 - vault.flac"), make([]byte, 500), 0o644); err != nil {
		t.Fatal(err)
	}
	slskdFake.downloads = []slskd.UserResponse{{
		Username: "peer",
		Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{{
			ID: "t1", Username: "peer", Filename: `dir\SAETIA\01 - vault.flac`, Size: 500,
			State: "Completed, Succeeded",
		}}}},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported {
		t.Fatalf("state = %q error %q, want imported", want.State, want.Error)
	}
	if want.AlbumID != "saetia_saetia_1998" {
		t.Fatalf("album id = %q", want.AlbumID)
	}
	if len(katydFake.imported) != 1 || katydFake.imported[0].By != "fetchd" {
		t.Fatalf("imported requests = %+v", katydFake.imported)
	}
	if katydFake.imported[0].MBID != "r1" {
		t.Fatalf("import should pin the resolved release: %+v", katydFake.imported[0])
	}
	// the handoff is a staging dir of symlinks, never the downloads tree
	if got := katydFake.importDirFiles[0]; len(got) != 1 || got[0] != "01 - vault.flac" {
		t.Fatalf("staged files = %v", got)
	}
	if katydFake.imported[0].Dir == filepath.Join(root, "downloads", "SAETIA") {
		t.Fatalf("import should never see the downloads dir: %q", katydFake.imported[0].Dir)
	}
	if want.StagingDir != "" {
		t.Fatalf("staging dir should be cleaned after import: %q", want.StagingDir)
	}
	if _, err := os.Stat(filepath.Join(root, "downloads", "SAETIA", "01 - vault.flac")); !os.IsNotExist(err) {
		t.Fatalf("downloaded file should be purged after import: %v", err)
	}
	if err := orchestrator.Remove(want.ID); err != nil {
		t.Fatalf("remove terminal want: %v", err)
	}
	if _, ok := orchestrator.Want(want.ID); ok {
		t.Fatalf("want still present after remove")
	}
}

func TestImportNeedingDecisionPassthrough(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	katydFake.importResult = importer.Result{Status: "needs_decision", Decision: &importer.Decision{
		Token: "tok123", Dir: "/x", Candidates: []match.Candidate{{ReleaseID: "r1"}},
	}}
	katydFake.decideResult = importer.Result{Status: "imported", AlbumID: "picked"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files:    []slskd.File{{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9}},
	}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	os.WriteFile(filepath.Join(localDir, "01 - vault.flac"), make([]byte, 9), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{
		Username: "peer",
		Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{{
			ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded",
		}}}},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateNeedsPick {
		t.Fatalf("state = %q, want needs_decision", want.State)
	}
	if want.DecisionToken != "tok123" {
		t.Fatalf("token = %q", want.DecisionToken)
	}
	if err := orchestrator.Remove(want.ID); err == nil {
		t.Fatalf("removing a non-terminal want must fail")
	}
	decided, err := orchestrator.Decide(context.Background(), want.ID, 1, false)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if decided.State != fetch.StateImported || decided.AlbumID != "picked" {
		t.Fatalf("decided = %+v", decided)
	}
	if len(katydFake.decided) != 1 || katydFake.decided[0] != "tok123" {
		t.Fatalf("katyd decide calls = %+v", katydFake.decided)
	}
}

func TestFailedTransfersFailTheWant(t *testing.T) {
	t.Skip("superseded: failures now re-enqueue; covered by TestFailedTransfersAreReenqueued")
	slskdFake := newFakeSlskd()
	katydFake := &fakeKatyd{
		resolve: api.ResolveResponse{
			Candidates: []match.Candidate{{ReleaseID: "r1", TrackCount: 2, TitleSim: 1, ArtistSim: 1}},
			Auto:       true,
		},
	}
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	slskdFake.downloads = []slskd.UserResponse{{
		Username: "peer",
		Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
			{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
				Exception: strPtr("peer disconnected")},
		}}},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed {
		t.Fatalf("state = %q, want failed", want.State)
	}
	if want.Error == "" || len(katydFake.imported) != 0 {
		t.Fatalf("want = %+v, imports = %d", want, len(katydFake.imported))
	}
}

func TestNoResultsFailsTheWant(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "obscure", Album: "nothing", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	slskdFake.searches[want.SearchID].IsComplete = true
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed || want.Error == "" {
		t.Fatalf("want = %+v, want failed with error", want)
	}
}

func TestStoreRoundTripAndCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	store, err := fetch.OpenStore(path)
	if err != nil {
		t.Fatalf("fresh store: %v", err)
	}
	orchestrator := fetch.New(store, fetch.Config{})
	if _, err := orchestrator.Add(fetch.Spec{Artist: "a", Album: "b", Year: 1999, GroupID: ""}); err != nil {
		t.Fatalf("add: %v", err)
	}
	reopened, err := fetch.OpenStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if wants := reopened.Want.Wants; len(wants) != 1 || wants[0].Artist != "a" {
		t.Fatalf("reopened wants = %+v", wants)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fetch.OpenStore(path); err == nil {
		t.Fatalf("corrupt state must fail loud")
	}
}

func TestAddValidation(t *testing.T) {
	orchestrator, _ := harness(t, newFakeSlskd(), &fakeKatyd{})
	if _, err := orchestrator.Add(fetch.Spec{Artist: "", Album: "x", Year: 0, GroupID: ""}); err == nil {
		t.Fatalf("empty artist must fail")
	}
}

func strPtr(value string) *string { return &value }

func (f *fakeKatyd) RecordedResult(request string) (importer.Result, bool) {
	if f.recorded == nil {
		return importer.Result{}, false
	}
	result, ok := f.recorded[request]
	return result, ok
}

func TestWantsInNeedsPickReconcileExternalDecision(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	katydFake.importResult = importer.Result{Status: "needs_decision", Decision: &importer.Decision{
		Token: "tok-1", Candidates: []match.Candidate{{ReleaseID: "r1"}},
	}}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files:    []slskd.File{{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9}},
	}}
	orchestrator.Tick(context.Background())
	localDir := filepath.Join(root, "downloads", "SAETIA")
	os.MkdirAll(localDir, 0o755)
	os.WriteFile(filepath.Join(localDir, "01 - vault.flac"), make([]byte, 9), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{
		Username: "peer",
		Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{{
			ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded",
		}}}},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateNeedsPick {
		t.Fatalf("state = %q, want needs_decision", want.State)
	}

	// resolved externally through kat decide: katyd recorded the outcome
	katydFake.recorded = map[string]importer.Result{
		want.ID: {Status: "imported", AlbumID: "saetia_saetia_1998"},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported || want.AlbumID != "saetia_saetia_1998" {
		t.Fatalf("state = %q album = %q, want imported", want.State, want.AlbumID)
	}
}

func TestFailedTransfersAreReenqueued(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	before := len(slskdFake.enqueuedSeq)
	slskdFake.downloads = []slskd.UserResponse{{
		Username: "peer",
		Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
			{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
				Exception: strPtr("Too many files")},
		}}},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want still downloading while retrying", want.State, want.Error)
	}
	if len(slskdFake.enqueuedSeq) != before+1 {
		t.Fatalf("failed file should be re-enqueued: %d enqueues", len(slskdFake.enqueuedSeq)-before)
	}
	cumulative := slskdFake.enqueued["peer"]
	if len(cumulative) != 3 || cumulative[2].Filename != `dir\SAETIA\02 - orbit.flac` {
		t.Fatalf("last enqueue should be only the failed file: %+v", cumulative)
	}
}

// twoPeerWant starts a two-track want whose search answered from two
// peers, "peer" preferred (free slot) over "other", and returns it once
// the first peer has been enqueued.
func twoPeerWant(t *testing.T, slskdFake *fakeSlskd) (*fetch.Orchestrator, fetch.Want) {
	t.Helper()
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"))
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peer" {
		t.Fatalf("first pick = %q, want peer", want.Peer)
	}
	return orchestrator, want
}

func failedTransfers(user string, files map[string]int64, reason string) slskd.UserResponse {
	transfers := []slskd.Transfer{}
	for name, size := range files {
		transfers = append(transfers, slskd.Transfer{ID: name, Filename: name, Size: size, State: "Completed, Errored", Exception: strPtr(reason)})
	}
	return slskd.UserResponse{Username: user, Directories: []slskd.DirectoryResponse{{Files: transfers}}}
}

func TestWholeAlbumRefusedSwitchesPeer(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	slskdFake.downloads = []slskd.UserResponse{failedTransfers("peer", map[string]int64{
		`dir\SAETIA\01 - vault.flac`: 9,
		`dir\SAETIA\02 - orbit.flac`: 19,
	}, "File not shared.")}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.ExcludedPeers) != 1 || want.ExcludedPeers[0] != "peer" {
		t.Fatalf("after refusal: state %q excluded %v err %q", want.State, want.ExcludedPeers, want.Error)
	}
	if len(slskdFake.searches) != 1 {
		t.Fatalf("the finished search should be reused, got %d searches", len(slskdFake.searches))
	}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("should move to other: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}
	if len(slskdFake.enqueued["other"]) != 2 {
		t.Fatalf("other enqueued %d files, want 2", len(slskdFake.enqueued["other"]))
	}
	if len(want.Attempts) != 0 {
		t.Fatalf("attempts should reset for the new peer: %v", want.Attempts)
	}
}

func TestRepeatedFileFailureSwitchesPeer(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Rejected", Exception: strPtr("File not shared.")},
	}}}}}

	for i := 0; i < 3; i++ {
		orchestrator.Tick(context.Background())
		if got := find(t, orchestrator, want.ID); got.State != fetch.StateDownloading || got.Peer != "peer" {
			t.Fatalf("retry %d should stay on peer: state %q peer %q", i+1, got.State, got.Peer)
		}
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.Excluded) != 1 || want.Excluded[`dir\SAETIA\02 - orbit.flac`] != "peer" {
		t.Fatalf("fourth failure should fail the slot over: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
	}
	orchestrator.Tick(context.Background())
	got := find(t, orchestrator, want.ID)
	if got.State != fetch.StateDownloading || got.Owners[`x\saetia\02 orbit.flac`] != "other" {
		t.Fatalf("orbit should be re-sourced from other: state %q owners %v", got.State, got.Owners)
	}
}

func TestReenqueueErrorRetriesInsteadOfFailing(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"))
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	slskdFake.failEnqueue = map[string]error{
		"peer": errors.New(`POST /api/v0/transfers/downloads/peer: status 500: "Failed to connect to user peer"`),
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
			Exception: strPtr("Too many files")},
	}}}}}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Error != "" {
		t.Fatalf("re-enqueue error must not fail the want: state %q err %q", want.State, want.Error)
	}
	if !strings.Contains(strings.Join(want.Notes, "\n"), "will retry") {
		t.Fatalf("the failure should be noted for retry: %v", want.Notes)
	}

	for i := 0; i < 3; i++ {
		orchestrator.Tick(context.Background())
	}
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("the attempts bound should fail the file over to searching: state %q err %q", want.State, want.Error)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed || !strings.Contains(want.Error, "no source left for 1 track(s)") {
		t.Fatalf("an unsourced slot with no peers left should fail loud: state %q err %q", want.State, want.Error)
	}
}

func TestInitialEnqueueErrorDropsPeerAndResources(t *testing.T) {
	slskdFake := newFakeSlskd()
	slskdFake.failEnqueue = map[string]error{"peer": errors.New(`status 500: "Failed to connect to user peer"`)}
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"))
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || want.Error != "" {
		t.Fatalf("enqueue error must not fail the want: state %q err %q", want.State, want.Error)
	}
	if len(want.ExcludedPeers) != 1 || want.ExcludedPeers[0] != "peer" {
		t.Fatalf("the unreachable peer should be dropped: %v", want.ExcludedPeers)
	}
	if len(want.Enqueued) != 0 {
		t.Fatalf("a void pick should leave nothing enqueued: %v", want.Enqueued)
	}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("should re-source from other: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}
	if len(slskdFake.enqueued["other"]) != 2 {
		t.Fatalf("other should carry both files: %v", slskdFake.enqueued["other"])
	}
}

func TestFailoverEnqueueErrorKeepsSearching(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"))
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
		{Username: "third", Files: []slskd.File{
			{Filename: `y\saetia\01 vault.flac`, Size: 11},
			{Filename: `y\saetia\02 orbit.flac`, Size: 21},
		}},
	}
	orchestrator.Tick(context.Background())
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
			Exception: strPtr("Too many files")},
	}}}}}
	for i := 0; i < 4; i++ {
		orchestrator.Tick(context.Background())
	}
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("orbit should be searching for a new peer: state %q err %q", want.State, want.Error)
	}

	slskdFake.failEnqueue = map[string]error{"other": errors.New(`status 500: "Failed to connect to user other"`)}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || want.Error != "" {
		t.Fatalf("a replacement enqueue error must not fail the want: state %q err %q", want.State, want.Error)
	}
	if len(want.ExcludedPeers) != 1 || want.ExcludedPeers[0] != "other" {
		t.Fatalf("the unreachable replacement peer should be dropped: %v", want.ExcludedPeers)
	}
	if want.Excluded[`dir\SAETIA\02 - orbit.flac`] != "peer" {
		t.Fatalf("the dead file should stay flagged for the next round: %v", want.Excluded)
	}

	slskdFake.failEnqueue = nil
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Owners[`y\saetia\02 orbit.flac`] != "third" {
		t.Fatalf("third should take the slot: state %q owners %v err %q", want.State, want.Owners, want.Error)
	}
}

func TestNoPeerLeftFailsTheWant(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	refuse := func(user string, files map[string]int64) {
		slskdFake.downloads = []slskd.UserResponse{failedTransfers(user, files, "File not shared.")}
		orchestrator.Tick(context.Background())
		orchestrator.Tick(context.Background())
	}
	refuse("peer", map[string]int64{`dir\SAETIA\01 - vault.flac`: 9, `dir\SAETIA\02 - orbit.flac`: 19})
	refuse("other", map[string]int64{`x\saetia\01 vault.flac`: 10, `x\saetia\02 orbit.flac`: 20})

	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed || !strings.Contains(want.Error, "no other peer") {
		t.Fatalf("state %q err %q, want failed with no other peer", want.State, want.Error)
	}
}

func autoTitlesResolver(titles ...string) *fakeKatyd {
	groups := []match.Candidate{{ReleaseID: "rg-1", TitleSim: 1, ArtistSim: 1}}
	releases := []match.Candidate{{ReleaseID: "r1", TrackCount: len(titles), TitleSim: 1, ArtistSim: 1, TrackTitles: titles}}
	return &fakeKatyd{
		resolve:         api.ResolveResponse{Candidates: groups, Auto: true},
		resolveGroup:    api.ResolveResponse{Candidates: releases, Auto: true},
		resolveGroupFor: "rg-1",
	}
}

func startDownloadWanted(t *testing.T, slskdFake *fakeSlskd, katydFake *fakeKatyd) (fetch.Want, string) {
	t.Helper()
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "metallica", Album: "master of puppets", Year: 1986, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	return want, root
}

func TestSingleIsRejectedForLowCoverage(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Battery", "Master of Puppets", "The Thing That Should Not Be", "Orion")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "metallica", Album: "master of puppets", Year: 1986, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username:          "singlepeer",
		HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `MoP 7 inch\Master of Puppets.flac`, Size: 100},
			{Filename: `MoP 7 inch\Welcome Home (Sanitarium).flac`, Size: 101},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateFailed {
		t.Fatalf("state = %q (%s), want failed without downloading the single", found.State, found.Error)
	}
	if len(slskdFake.enqueuedSeq) != 0 {
		t.Fatalf("nothing should be enqueued: %+v", slskdFake.enqueuedSeq)
	}
}

func TestBestCoveragePeerWinsAndOnlyMatchedFilesEnqueue(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Battery", "Master of Puppets", "The Thing That Should Not Be", "Orion")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "metallica", Album: "master of puppets", Year: 1986, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{
			Username:          "singlepeer",
			HasFreeUploadSlot: true,
			Files: []slskd.File{
				{Filename: `single\Master of Puppets.flac`, Size: 100},
				{Filename: `single\Welcome Home (Sanitarium).flac`, Size: 101},
			},
		},
		{
			Username: "albumpeer",
			Files: []slskd.File{
				{Filename: `MoP\01 - Battery.flac`, Size: 200},
				{Filename: `MoP\02 - Master of Puppets.flac`, Size: 201},
				{Filename: `MoP\03 - The Thing That Should Not Be.flac`, Size: 202},
				{Filename: `MoP\04 - Orion.flac`, Size: 203},
			},
		},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want downloading", found.State, found.Error)
	}
	if found.Peer != "albumpeer" {
		t.Fatalf("peer = %q, want albumpeer", found.Peer)
	}
	if len(found.Enqueued) != 4 {
		t.Fatalf("enqueued %d files, want 4", len(found.Enqueued))
	}
}

func TestSplitMultiDiscDirectoriesPoolTogether(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("CD1 A", "CD1 B", "CD2 C", "CD2 D")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "splitpeer",
		Files: []slskd.File{
			{Filename: `Album\CD1\01 - CD1 A.flac`, Size: 100},
			{Filename: `Album\CD1\02 - CD1 B.flac`, Size: 101},
			{Filename: `Album\CD2\01 - CD2 C.flac`, Size: 102},
			{Filename: `Album\CD2\02 - CD2 D.flac`, Size: 103},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading || found.Peer != "splitpeer" {
		t.Fatalf("state = %q peer = %q (%s), want split directories pooled", found.State, found.Peer, found.Error)
	}
	if len(found.Enqueued) != 4 {
		t.Fatalf("enqueued %d, want 4", len(found.Enqueued))
	}
}

var blackPeerResponses = []slskd.Response{
	{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
		{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
	}},
	{Username: "other", Files: []slskd.File{
		{Filename: `x\saetia\01 vault.flac`, Size: 10},
		{Filename: `x\saetia\02 orbit.flac`, Size: 20},
	}},
}

func blackRefusePeer(slskdFake *fakeSlskd) {
	slskdFake.downloads = []slskd.UserResponse{failedTransfers("peer", map[string]int64{
		`dir\SAETIA\01 - vault.flac`: 9,
		`dir\SAETIA\02 - orbit.flac`: 19,
	}, "File not shared.")}
}

func TestPeerBlacklistedAfterTwoDrops(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	spec := fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""}
	blackRefusePeer(slskdFake)
	orchestrator.Tick(context.Background())
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("first drop: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}

	queued, _ := orchestrator.Add(spec)
	orchestrator.Tick(context.Background())
	current := find(t, orchestrator, queued.ID)
	search := slskdFake.searches[current.SearchID]
	search.IsComplete = true
	search.Responses = blackPeerResponses
	orchestrator.Tick(context.Background())
	current = find(t, orchestrator, queued.ID)
	if current.Peer != "peer" {
		t.Fatalf("one strike should not blacklist yet: peer %q", current.Peer)
	}
	blackRefusePeer(slskdFake)
	orchestrator.Tick(context.Background())
	orchestrator.Tick(context.Background())
	current = find(t, orchestrator, queued.ID)
	if current.State != fetch.StateDownloading || current.Peer != "other" {
		t.Fatalf("second drop: state %q peer %q err %q", current.State, current.Peer, current.Error)
	}

	queued2, _ := orchestrator.Add(spec)
	orchestrator.Tick(context.Background())
	current2 := find(t, orchestrator, queued2.ID)
	search2 := slskdFake.searches[current2.SearchID]
	search2.IsComplete = true
	search2.Responses = blackPeerResponses
	orchestrator.Tick(context.Background())
	current2 = find(t, orchestrator, queued2.ID)
	if current2.Peer != "other" {
		t.Fatalf("blacklisted peer must be skipped despite the free slot: peer %q", current2.Peer)
	}
	if got := len(slskdFake.enqueued["peer"]); got != 4 {
		t.Fatalf("blacklisted peer must not be enqueued again: %d files", got)
	}
}

func TestBlacklistYieldsAndForgivesOnDelivery(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	spec := fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""}

	blackRefusePeer(slskdFake)
	orchestrator.Tick(context.Background())
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("first drop: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}

	// second want whose search offers ONLY the struck peer: still
	// allowed (one strike), and the refusal blacklists it
	queued, _ := orchestrator.Add(spec)
	orchestrator.Tick(context.Background())
	current := find(t, orchestrator, queued.ID)
	search := slskdFake.searches[current.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{blackPeerResponses[0]}
	orchestrator.Tick(context.Background())
	current = find(t, orchestrator, queued.ID)
	if current.Peer != "peer" {
		t.Fatalf("one strike should not blacklist yet: peer %q", current.Peer)
	}
	blackRefusePeer(slskdFake)
	orchestrator.Tick(context.Background())
	orchestrator.Tick(context.Background())
	current = find(t, orchestrator, queued.ID)
	if current.Peer != "peer" || current.State != fetch.StateDownloading {
		t.Fatalf("starvation should yield to the blacklisted peer: state %q peer %q err %q", current.State, current.Peer, current.Error)
	}
	if !strings.Contains(strings.Join(current.Notes, "\n"), "blacklist yielded") {
		t.Fatalf("the yield should be noted: %v", current.Notes)
	}

	// a delivered file forgives the peer
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
			Exception: strPtr("Too many files")},
	}}}}}
	orchestrator.Tick(context.Background())
	current = find(t, orchestrator, queued.ID)
	if current.State != fetch.StateDownloading {
		t.Fatalf("delivery should forgive and keep downloading: state %q err %q", current.State, current.Error)
	}

	queued2, _ := orchestrator.Add(spec)
	orchestrator.Tick(context.Background())
	current2 := find(t, orchestrator, queued2.ID)
	search2 := slskdFake.searches[current2.SearchID]
	search2.IsComplete = true
	search2.Responses = blackPeerResponses
	orchestrator.Tick(context.Background())
	current2 = find(t, orchestrator, queued2.ID)
	if current2.Peer != "peer" {
		t.Fatalf("a forgiven peer should be pickable again: peer %q", current2.Peer)
	}
}

func (f *fakeKatyd) ResolveGroup(group string) (api.ResolveResponse, error) {
	if len(f.resolveGroup.Candidates) > 0 && group == f.resolveGroupFor {
		return f.resolveGroup, nil
	}
	return api.ResolveResponse{}, errors.New("no such group fixture")
}

func TestViewerRendersWant(t *testing.T) {
	orchestrator, _ := harness(t, newFakeSlskd(), &fakeKatyd{})
	if _, err := orchestrator.Add(fetch.Spec{Artist: "a", Album: "b"}); err != nil {
		t.Fatalf("add: %v", err)
	}
	server := fetch.Server{Orchestrator: orchestrator}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/viewer", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("content type = %q, want text/html", ct)
	}
	if !strings.Contains(body, `<meta http-equiv="refresh"`) {
		t.Fatalf("missing refresh meta: %s", body)
	}
	if !strings.Contains(body, "a - b") {
		t.Fatalf("missing want title: %s", body)
	}
	if !strings.Contains(body, `action="/want/cancel"`) || !strings.Contains(body, `type="submit"`) {
		t.Fatalf("missing kill form: %s", body)
	}
	if strings.Contains(body, "<style") || strings.Contains(body, "<script") {
		t.Fatalf("viewer must stay bare HTML: %s", body)
	}
}

func TestViewerEscapes(t *testing.T) {
	orchestrator, _ := harness(t, newFakeSlskd(), &fakeKatyd{})
	if _, err := orchestrator.Add(fetch.Spec{Artist: "A<B>", Album: "D&E"}); err != nil {
		t.Fatalf("add: %v", err)
	}
	server := fetch.Server{Orchestrator: orchestrator}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/viewer", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "A&lt;B&gt;") {
		t.Fatalf("artist should be escaped: %s", body)
	}
	if strings.Contains(body, "A<B>") {
		t.Fatalf("raw artist leaked: %s", body)
	}
}

func TestStalledPeerDroppedAfterNoStart(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"), func(cfg *fetch.Config) { cfg.StallAfter = time.Nanosecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peer" {
		t.Fatalf("first pick = %q, want peer", want.Peer)
	}
	queuedTransfers := []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Queued, Remotely"},
	}}}}}
	slskdFake.downloads = queuedTransfers
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.Excluded) != 2 {
		t.Fatalf("an owner that never started anything should fail over: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
	}
	if want.Excluded[`dir\SAETIA\01 - vault.flac`] != "peer" {
		t.Fatalf("exclusion should name the stalled owner: %v", want.Excluded)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("should re-source from other: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}
	if !strings.Contains(strings.Join(want.Notes, "\n"), "stalled peer dropped") {
		t.Fatalf("the stall should be noted: %v", want.Notes)
	}
}

func TestStallKeepsMovingPeers(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	// queued but climbing: place-in-queue movement proves the peer is
	// alive and must not be dropped
	place := int64(100)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely", PlaceInQueue: &place},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Queued, Remotely", PlaceInQueue: &place},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || len(want.Excluded) != 0 {
		t.Fatalf("first sight must only initialize the clocks: state %q excluded %v", want.State, want.Excluded)
	}
	for i := 0; i < 3; i++ {
		place -= 10
		orchestrator.Tick(context.Background())
		want = find(t, orchestrator, want.ID)
	}
	if want.State != fetch.StateDownloading || len(want.Excluded) != 0 {
		t.Fatalf("a moving queue position keeps the peer: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
	}
	// a peer actively transferring keeps its lanes only while bytes
	// actually flow: a queue spot does not protect a stalled row
	for i := 0; i < 3; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Transferring", BytesTransferred: int64(i + 1), PlaceInQueue: &place},
			{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Queued, Remotely", PlaceInQueue: &place},
		}}}}}
		orchestrator.Tick(context.Background())
		want = find(t, orchestrator, want.ID)
		if want.State != fetch.StateDownloading || len(want.Excluded) != 0 {
			t.Fatalf("flowing bytes keep the peer: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
		}
	}
}

func TestFrozenTransferringStalls(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake, func(c *fetch.Config) { c.StallAfter = time.Millisecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peerA", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "peerB", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 9},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peerA" {
		t.Fatalf("setup: first pick = %q", want.Peer)
	}
	// rows that left the queue but show no new bytes: slskd never
	// times these out, so only the stall window can end them
	slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Transferring", BytesTransferred: 3},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Initializing", BytesTransferred: 2},
	}}}}}
	orchestrator.Tick(context.Background())
	time.Sleep(5 * time.Millisecond)
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.Excluded) != 2 {
		t.Fatalf("frozen bytes must stall the peer: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
	}
	retired := 0
	for _, r := range slskdFake.removed {
		if r.user == "peerA" && r.local {
			retired++
		}
	}
	if retired != 2 {
		t.Fatalf("the stalled peer's zombie rows must be retired with their data: %+v", slskdFake.removed)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "peerB" {
		t.Fatalf("the dropped pool must re-source to peerB: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}
}

func TestCancelFailsActiveWant(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)

	cancelled, err := orchestrator.Cancel(want.ID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if cancelled.State != fetch.StateFailed || !strings.Contains(cancelled.Error, "cancelled by operator") {
		t.Fatalf("cancel should fail the want: state %q err %q", cancelled.State, cancelled.Error)
	}

	if _, err := orchestrator.Cancel(want.ID); err == nil {
		t.Fatalf("cancelling a failed want should be refused")
	}
	if _, err := orchestrator.Cancel("nope"); err == nil {
		t.Fatalf("cancelling an unknown id should fail")
	}
	// the reaper path stays available: Remove still works on it
	if err := orchestrator.Remove(want.ID); err != nil {
		t.Fatalf("remove after cancel: %v", err)
	}
}

func TestCancelEndpointFormAndJSON(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, want := twoPeerWant(t, slskdFake)
	server := &fetch.Server{Orchestrator: orchestrator}

	form := strings.NewReader("id=" + want.ID)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/want/cancel", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/viewer" {
		t.Fatalf("form cancel should redirect to viewer: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := find(t, orchestrator, want.ID); got.State != fetch.StateFailed {
		t.Fatalf("form cancel should fail the want: %q", got.State)
	}

	jsonFake := newFakeSlskd()
	jsonOrchestrator, jsonWant := twoPeerWant(t, jsonFake)
	jsonServer := &fetch.Server{Orchestrator: jsonOrchestrator}
	body := strings.NewReader(`{"id":"` + jsonWant.ID + `"}`)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/want/cancel", body)
	req.Header.Set("Content-Type", "application/json")
	jsonServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("json cancel should return 200: %d %s", rec.Code, rec.Body.String())
	}
	if got := find(t, jsonOrchestrator, jsonWant.ID); got.State != fetch.StateFailed {
		t.Fatalf("json cancel should fail the want: %q", got.State)
	}
}

func TestWantsSnapshotIsIndependent(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	state := `{"schema":1,"wants":[{"id":"w1","artist":"saetia","album":"saetia","state":"downloading","notes":["keep"],"paths":{"remote":"/local"}}]}`
	if err := os.WriteFile(statePath, []byte(state), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	store, err := fetch.OpenStore(statePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	orchestrator := fetch.New(store, fetch.Config{})

	wants := orchestrator.Wants()
	if len(wants) != 1 {
		t.Fatalf("want count = %d, want 1", len(wants))
	}
	wants[0].Notes = append(wants[0].Notes, "mutated snapshot")
	wants[0].Paths["extra"] = "path"
	wants[0].Paths["remote"] = "/changed"

	stored, ok := orchestrator.Want("w1")
	if !ok {
		t.Fatalf("want w1 vanished")
	}
	if len(stored.Notes) != 1 || stored.Notes[0] != "keep" {
		t.Fatalf("snapshot notes leaked into stored want: %v", stored.Notes)
	}
	if len(stored.Paths) != 1 || stored.Paths["remote"] != "/local" {
		t.Fatalf("snapshot paths leaked into stored want: %v", stored.Paths)
	}
	if _, ok := stored.Paths["extra"]; ok {
		t.Fatalf("snapshot path entry leaked into stored want: %v", stored.Paths)
	}
}

func TestViewerRowStates(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "al-1"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	viewerBody := func() string {
		server := fetch.Server{Orchestrator: orchestrator}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/viewer", nil))
		return rec.Body.String()
	}
	body := viewerBody()
	if !strings.Contains(body, "<td>yes</td>") || !strings.Contains(body, "<td>0s</td>") {
		t.Fatalf("an active owner should read yes with waiting time: %s", body)
	}

	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, "01 - vault.flac"), make([]byte, 9), 0o644); err != nil {
		t.Fatalf("write vault: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, "02 - orbit.flac"), make([]byte, 19), 0o644); err != nil {
		t.Fatalf("write orbit: %v", err)
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Succeeded"},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported {
		t.Fatalf("setup: want should import, state %q err %q", want.State, want.Error)
	}
	body = viewerBody()
	if !strings.Contains(body, "<td>done</td>") {
		t.Fatalf("a completed owner should read done: %s", body)
	}
	if strings.Contains(body, "<td>yes</td>") || strings.Contains(body, "<td>0s</td>") {
		t.Fatalf("done rows must not claim activity or waiting: %s", body)
	}
}

func TestViewerRowFailedAfterGiveUp(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, "01 - vault.flac"), make([]byte, 9), 0o644); err != nil {
		t.Fatalf("write vault: %v", err)
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Errored",
			Exception: strPtr("File not shared.")},
	}}}}}
	for i := 0; i < 4; i++ {
		orchestrator.Tick(context.Background())
	}
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || want.Excluded[`dir\SAETIA\02 - orbit.flac`] != "peer" {
		t.Fatalf("setup: orbit should be excluded and searching: state %q excluded %v", want.State, want.Excluded)
	}
	server := fetch.Server{Orchestrator: orchestrator}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/viewer", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "<td>failed</td>") {
		t.Fatalf("a given-up owner should read failed while its slot waits to re-source: %s", body)
	}
	if strings.Contains(body, "<td>0s</td>") {
		t.Fatalf("a failed row must not show waiting: %s", body)
	}

	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed {
		t.Fatalf("setup: with no other candidate the want should fail, state %q", want.State)
	}
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/viewer", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "<td>failed</td>") {
		t.Fatalf("failed want rows should read failed: %s", body)
	}
}

func TestBindPathsUnicodeTrivia(t *testing.T) {
	// 弱虫モンブラン composed (U+30D6) vs decomposed (U+30D5 + U+3099)
	nfc := "03 弱虫モンブラン.flac"
	nfd := "03 弱虫モ" + "ン" + "フ\u3099ラン.flac"
	if nfd == nfc {
		t.Fatalf("test fixture must not already be equal")
	}
	// fullwidth parens vs ASCII, tiny suffix so the title still matches
	wide := "07 アンコール（R）.flac"
	ascii := "07 アンコール (R).flac"
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("弱虫モンブラン", "アンコール")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "al-1"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `dir\SAETIA\` + nfc, Size: 9},
			{Filename: `dir\SAETIA\` + wide, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())

	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, nfd), make([]byte, 9), 0o644); err != nil {
		t.Fatalf("write nfd file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, ascii), make([]byte, 19), 0o644); err != nil {
		t.Fatalf("write ascii-paren file: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported {
		t.Fatalf("both unicode-variant files should bind and import: state %q paths %v err %q", want.State, want.Paths, want.Error)
	}
	if len(katydFake.imported) != 1 || len(katydFake.importDirFiles) != 1 || len(katydFake.importDirFiles[0]) != 2 {
		t.Fatalf("staging should carry both bound files: %+v", katydFake.importDirFiles)
	}
}

func TestBindPathsLooseMatchRequiresUniqueness(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("弱虫モンブラン")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{{Filename: `dir\SAETIA\03 弱虫モンブラン.flac`, Size: 9}},
	}}
	orchestrator.Tick(context.Background())
	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	twin := "03 弱虫モ" + "ン" + "フ\u3099ラン.flac"
	for _, name := range []string{twin, "03 弱虫モンブラン (2).flac"} {
		if err := os.WriteFile(filepath.Join(downloads, name), make([]byte, 9), 0o644); err != nil {
			t.Fatalf("write %q: %v", name, err)
		}
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if len(want.Paths) != 0 || want.Error == "" || !strings.Contains(want.Error, "delete the stale copy") {
		t.Fatalf("two same-size near-identical candidates must fail loud, not guess: %v err %q", want.Paths, want.Error)
	}
}

func TestBindPathsSlskdInfixRename(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("ハグ", "ゼロ")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "al-1"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `dir\ALBUM\06 ハグ.flac`, Size: 9},
			{Filename: `dir\ALBUM\10 ゼロ.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// slskd renamed both on collision with existing files
	for name, size := range map[string]int64{
		"06 ハグ_639262869338775827.flac": 9,
		"10 ゼロ_639262871880774396.flac": 19,
	} {
		if err := os.WriteFile(filepath.Join(downloads, name), make([]byte, size), 0o644); err != nil {
			t.Fatalf("write %q: %v", name, err)
		}
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported {
		t.Fatalf("infix-renamed files should bind and import: state %q err %q", want.State, want.Error)
	}
	if len(katydFake.importDirFiles) != 1 || len(katydFake.importDirFiles[0]) != 2 {
		t.Fatalf("staging should carry both files: %+v", katydFake.importDirFiles)
	}
}

func TestStallDropsOwnerWithInvisibleTransfers(t *testing.T) {
	slskdFake := newFakeSlskd()
	orchestrator, _ := harness(t, slskdFake, autoTitlesResolver("vault", "orbit"), func(cfg *fetch.Config) { cfg.StallAfter = time.Nanosecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "other", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peer" {
		t.Fatalf("first pick = %q, want peer", want.Peer)
	}
	// the operator cancelled every transfer: the list holds nothing
	slskdFake.downloads = nil
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.Excluded) != 2 {
		t.Fatalf("an owner with no visible transfers should stall-drop: state %q excluded %v err %q", want.State, want.Excluded, want.Error)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Peer != "other" {
		t.Fatalf("should re-source from other: state %q peer %q err %q", want.State, want.Peer, want.Error)
	}
}

func TestFailoverRemembersBurnedPairs(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	// peers A and B both carry orbit; peer A carries vault too
	search.Responses = []slskd.Response{
		{Username: "peerA", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "peerB", Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 10},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peerA" {
		t.Fatalf("first pick = %q, want peerA", want.Peer)
	}

	// orbit fails on peerA four times: the pair burns out
	orbitA := `dir\SAETIA\02 - orbit.flac`
	for i := 0; i < 4; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely"},
			{ID: "t2", Filename: orbitA, Size: 19, State: "Completed, Errored", Exception: strPtr("hard time limit")},
		}}}}}
		orchestrator.Tick(context.Background())
	}
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || want.Excluded[orbitA] != "peerA" {
		t.Fatalf("burnout should exclude and search: state %q excluded %v", want.State, want.Excluded)
	}
	if len(want.SlotDead[1]) != 1 || want.SlotDead[1][0] != "peerA" {
		t.Fatalf("burned pair must be recorded on the slot: %v", want.SlotDead)
	}

	// failover must move the slot to peerB, and the stale per-file
	// entries must be gone with the old name
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Owners[`x\saetia\02 orbit.flac`] != "peerB" {
		t.Fatalf("slot should re-source to peerB: state %q owners %v", want.State, want.Owners)
	}
	if _, dead := want.Excluded[orbitA]; dead {
		t.Fatalf("the swapped-out name must not darken the re-sourced slot: %v", want.Excluded)
	}

	// peerB burns out too; with both pairs dead the want fails loud
	orbitB := `x\saetia\02 orbit.flac`
	for i := 0; i < 4; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "peerB", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t2", Filename: orbitB, Size: 20, State: "Completed, Errored", Exception: strPtr("hard time limit")},
		}}}}}
		orchestrator.Tick(context.Background())
	}
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("peerB burnout should search: state %q", want.State)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed || !strings.Contains(want.Error, "no source left for 1 track(s)") {
		t.Fatalf("fully burned slot must fail loud, not ping-pong: state %q err %q", want.State, want.Error)
	}
}

func TestVanishedDeadFileGoesSearching(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "gate", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peerA", HasFreeUploadSlot: true, Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
		{Filename: `dir\SAETIA\02 - gate.flac`, Size: 29},
		{Filename: `dir\SAETIA\03 - orbit.flac`, Size: 19},
	}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("setup: want should download: state %q err %q", want.State, want.Error)
	}
	// orbit fails three times while the other slots are invisible; on
	// the fourth failure it burns out while gate fails for the first
	// time and is re-enqueued, so the want stays downloading with a
	// dead file aboard
	gate := `dir\SAETIA\02 - gate.flac`
	orbit := `dir\SAETIA\03 - orbit.flac`
	for i := 0; i < 3; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t3", Filename: orbit, Size: 19, State: "Completed, Errored", Exception: strPtr("hard time limit")},
		}}}}}
		orchestrator.Tick(context.Background())
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t2", Filename: gate, Size: 29, State: "Completed, Errored", Exception: strPtr("peer busy")},
		{ID: "t3", Filename: orbit, Size: 19, State: "Completed, Errored", Exception: strPtr("hard time limit")},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("a live retry keeps the want downloading: state %q", want.State)
	}
	if want.Excluded[orbit] != "peerA" {
		t.Fatalf("orbit should be given up: %v", want.Excluded)
	}
	retired := false
	for _, r := range slskdFake.removed {
		if r.user == "peerA" && r.id == "t3" && r.local {
			retired = true
		}
	}
	if !retired {
		t.Fatalf("give-up must retire the transfer with its local data: %+v", slskdFake.removed)
	}
	// the dead pair's rows vanish from slskd's view (operator cleanup,
	// restart): nothing is left to fail next tick, so the dead file
	// itself must push the want into a resourcing round
	slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely"},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("a dead file with nothing left to fail must nudge the want to searching: state %q", want.State)
	}
	for _, r := range slskdFake.removed {
		if r.id == "t1" {
			t.Fatalf("a healthy queued slot must not be retired: %+v", slskdFake.removed)
		}
	}
}

func TestStallDropCancelsQueuedTransfers(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake, func(c *fetch.Config) { c.StallAfter = time.Millisecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peerA", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "peerB", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `x\saetia\01 vault.flac`, Size: 9},
			{Filename: `x\saetia\02 orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peerA" {
		t.Fatalf("setup: first pick = %q", want.Peer)
	}
	slskdFake.downloads = []slskd.UserResponse{{Username: "peerA", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Queued, Remotely"},
	}}}}}
	time.Sleep(5 * time.Millisecond)
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("a stalled owner must be dropped: state %q", want.State)
	}
	for _, id := range []string{"t1", "t2"} {
		retired := false
		for _, r := range slskdFake.removed {
			if r.user == "peerA" && r.id == id && r.local {
				retired = true
			}
		}
		if !retired {
			t.Fatalf("stall-drop must retire queued transfer %s with its data: %+v", id, slskdFake.removed)
		}
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Owners[`x\saetia\01 vault.flac`] != "peerB" {
		t.Fatalf("the dropped pool must re-source to peerB: state %q owners %v", want.State, want.Owners)
	}
}

func TestStallDropKeepsSucceededUnboundFile(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake, func(c *fetch.Config) { c.StallAfter = time.Nanosecond })
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		}},
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.Peer != "peer" {
		t.Fatalf("setup: first pick = %q, want peer", want.Peer)
	}
	doneFile := `dir\SAETIA\01 - vault.flac`
	stalledFile := `dir\SAETIA\02 - orbit.flac`
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: doneFile, Size: 9, State: "Completed, Succeeded", BytesTransferred: 9},
		{ID: "t2", Filename: stalledFile, Size: 19, State: "Queued, Remotely"},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching {
		t.Fatalf("state = %q, want searching after stall drop", want.State)
	}
	if want.Excluded[stalledFile] != "peer" {
		t.Fatalf("queued file should be excluded: %v", want.Excluded)
	}
	if _, excluded := want.Excluded[doneFile]; excluded {
		t.Fatalf("succeeded unbound file must not be excluded: %v", want.Excluded)
	}
	enqueued := false
	for _, file := range want.Enqueued {
		if file.Filename == doneFile {
			enqueued = true
		}
	}
	if !enqueued {
		t.Fatalf("succeeded unbound file should remain enqueued: %+v", want.Enqueued)
	}
	abandoned := map[string]bool{}
	for _, file := range want.Abandoned {
		abandoned[file.Filename] = true
	}
	if !abandoned[stalledFile] {
		t.Fatalf("queued file should be abandoned: %+v", want.Abandoned)
	}
	if abandoned[doneFile] {
		t.Fatalf("succeeded unbound file must not be abandoned: %+v", want.Abandoned)
	}
	for _, r := range slskdFake.removed {
		if r.id == "t1" {
			t.Fatalf("succeeded transfer must not be retired: %+v", slskdFake.removed)
		}
	}
}

func TestServerDownHoldsPeers(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
	}}}
	slskdFake.failEnqueue = map[string]error{"peer": fmt.Errorf(
		`POST /api/v0/transfers/downloads/peer: status 500: "The server connection must be connected and logged in to fetch user endpoint (currently: Disconnected)"`)}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.ExcludedPeers) != 0 {
		t.Fatalf("a slskd outage is not the peer's fault: state %q excluded %v", want.State, want.ExcludedPeers)
	}
	if !strings.Contains(strings.Join(want.Notes, ";"), "slskd server disconnected") {
		t.Fatalf("the outage should be visible once: %v", want.Notes)
	}
	delete(slskdFake.failEnqueue, "peer")
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("the plan must apply once the link returns: state %q err %q", want.State, want.Error)
	}
}

func TestPurgeSweepsAbandonedCopies(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "al-1"}
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{Username: "peer", HasFreeUploadSlot: true, Files: []slskd.File{
		{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
		{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
	}}}
	orchestrator.Tick(context.Background())
	// the copies that bind, a renamed collision, a partial, and one
	// file the want never carried: only the last one belongs to anyone
	// else and must survive
	bound := filepath.Join(root, "downloads", "SAETIA")
	strays := filepath.Join(root, "downloads", "other-user")
	if err := os.MkdirAll(bound, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.MkdirAll(strays, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	os.WriteFile(filepath.Join(bound, "01 - vault.flac"), make([]byte, 9), 0o644)
	os.WriteFile(filepath.Join(bound, "02 - orbit.flac"), make([]byte, 19), 0o644)
	os.WriteFile(filepath.Join(strays, "01 - vault.flac"), make([]byte, 5), 0o644)
	os.WriteFile(filepath.Join(strays, "01 - vault_123456789012345678.flac"), make([]byte, 5), 0o644)
	os.WriteFile(filepath.Join(strays, "02 - orbit.flac.incomplete"), make([]byte, 6), 0o644)
	os.WriteFile(filepath.Join(strays, "unrelated bootleg.flac"), make([]byte, 4), 0o644)
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: `dir\SAETIA\01 - vault.flac`, Size: 9, State: "Completed, Succeeded"},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Completed, Succeeded"},
	}}}}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateImported {
		t.Fatalf("setup: want should import: state %q err %q", want.State, want.Error)
	}
	for _, stray := range []string{
		filepath.Join(bound, "01 - vault.flac"),
		filepath.Join(strays, "01 - vault.flac"),
		filepath.Join(strays, "01 - vault_123456789012345678.flac"),
		filepath.Join(strays, "02 - orbit.flac.incomplete"),
	} {
		if _, err := os.Stat(stray); !os.IsNotExist(err) {
			t.Fatalf("stray %s should be swept by the import purge: %v", stray, err)
		}
	}
	if _, err := os.Stat(filepath.Join(strays, "unrelated bootleg.flac")); err != nil {
		t.Fatalf("a file the want never carried must survive the sweep: %v", err)
	}
	swept := false
	for _, note := range want.Notes {
		if strings.Contains(note, "swept") {
			swept = true
		}
	}
	if !swept {
		t.Fatalf("the sweep should be visible in notes: %v", want.Notes)
	}
}

func TestMigrationHealsDuplicateEnqueuedAndStaleExclusions(t *testing.T) {
	dir := t.TempDir()
	downloads := filepath.Join(dir, "downloads", "SAETIA")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	bound := filepath.Join(downloads, "01 - vault.flac")
	if err := os.WriteFile(bound, make([]byte, 500), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	state := fmt.Sprintf(`{
  "schema": 1,
  "wants": [{
    "id": "heal1",
    "artist": "saetia",
    "album": "saetia",
    "track_count": 1,
    "track_titles": ["vault"],
    "state": "downloading",
    "created_at": "2026-10-02T00:00:00Z",
    "updated_at": "2026-10-02T00:00:00Z",
    "peer": "peerA",
    "enqueued": [
      {"filename": "dir\\SAETIA\\01 - vault.flac", "size": 500},
      {"filename": "dir\\SAETIA\\01 - vault.flac", "size": 500}
    ],
    "paths": {"dir\\SAETIA\\01 - vault.flac": %q},
    "owners": {"dir\\SAETIA\\01 - vault.flac": "peerA"},
    "slots": {"dir\\SAETIA\\01 - vault.flac": 0},
    "excluded": {"dir\\SAETIA\\ghost.flac": "gonepeer"}
  }]
}`, bound)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(state), 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
	store, err := fetch.OpenStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	katydFake.importResult = importer.Result{Status: "imported", AlbumID: "al-1"}
	orchestrator := fetch.New(store, fetch.Config{
		Slskd:        slskdFake,
		Katyd:        katydFake,
		DownloadsDir: filepath.Join(dir, "downloads"),
	})
	orchestrator.Tick(context.Background())
	want := find(t, orchestrator, "heal1")
	if want.State != fetch.StateImported {
		t.Fatalf("a double-booked fully-bound want must heal and import: state %q err %q", want.State, want.Error)
	}
	if len(want.Enqueued) != 1 || len(want.Excluded) != 0 {
		t.Fatalf("duplicates and stale exclusions must be pruned: enq %d excluded %v", len(want.Enqueued), want.Excluded)
	}
	if _, err := os.Stat(bound); !os.IsNotExist(err) {
		t.Fatalf("the import purge should have deleted the bound file: %v", err)
	}
}

// editionResolver is autoTitlesResolver with the release candidate carrying
// a title, so the want's ReleaseTitle reflects the edition requested.
func editionResolver(title string, titles ...string) *fakeKatyd {
	groups := []match.Candidate{{ReleaseID: "rg-1", TitleSim: 1, ArtistSim: 1}}
	releases := []match.Candidate{{ReleaseID: "r1", TrackCount: len(titles), TitleSim: 1, ArtistSim: 1, TrackTitles: titles, Title: title}}
	return &fakeKatyd{
		resolve:         api.ResolveResponse{Candidates: groups, Auto: true},
		resolveGroup:    api.ResolveResponse{Candidates: releases, Auto: true},
		resolveGroupFor: "rg-1",
	}
}

func TestFreshPickKeepsOnlyRequestedEdition(t *testing.T) {
	// desired live edition; a full live source exists alongside two
	// standard peers whose union covers the same tracks — the plan must
	// never mix the editions, and must pick the live source
	slskdFake := newFakeSlskd()
	katydFake := editionResolver("Saetia (Live)", "vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	if found.ReleaseTitle != "Saetia (Live)" {
		t.Fatalf("ReleaseTitle = %q, want the live edition", found.ReleaseTitle)
	}
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "livefull", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `l\SAETIA (Live)\01 - vault.flac`, Size: 9},
			{Filename: `l\SAETIA (Live)\02 - orbit.flac`, Size: 19},
			{Filename: `l\SAETIA (Live)\03 - storm.flac`, Size: 29},
			{Filename: `l\SAETIA (Live)\04 - ground.flac`, Size: 39},
		}},
		{Username: "orig1", Files: []slskd.File{
			{Filename: `o1\Belly Live\SAETIA\01 - vault.flac`, Size: 10},
			{Filename: `o1\Belly Live\SAETIA\02 - orbit.flac`, Size: 20},
		}},
		{Username: "orig2", Files: []slskd.File{
			{Filename: `o2\SAETIA\03 - storm.flac`, Size: 30},
			{Filename: `o2\SAETIA\04 - ground.flac`, Size: 40},
		}},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q, want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 4 {
		t.Fatalf("enqueued %d files, want all four tracks from the live source", len(found.Enqueued))
	}
	for _, file := range found.Enqueued {
		if found.Owners[file.Filename] != "livefull" {
			t.Fatalf("file %q should belong to livefull: owners %v", file.Filename, found.Owners)
		}
	}
	if len(slskdFake.enqueued["livefull"]) != 4 {
		t.Fatalf("livefull enqueued %d files, want 4", len(slskdFake.enqueued["livefull"]))
	}
	if len(slskdFake.enqueued["orig1"]) != 0 || len(slskdFake.enqueued["orig2"]) != 0 {
		t.Fatalf("standard editions must not contribute: %v", slskdFake.enqueued)
	}
}

func TestFreshPickFailsWhenOnlyOtherEditionExists(t *testing.T) {
	// no live source at all: the want must fail, not quietly take the
	// standard edition
	slskdFake := newFakeSlskd()
	katydFake := editionResolver("Saetia (Live)", "vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	responses := []slskd.Response{{
		Username: "standard", Files: []slskd.File{
			{Filename: `s\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `s\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	for attempt := 0; attempt < 10; attempt++ {
		found = find(t, orchestrator, want.ID)
		if found.State == fetch.StateFailed {
			break
		}
		search := slskdFake.searches[found.SearchID]
		if search == nil {
			t.Fatalf("state %q has no active search", found.State)
		}
		search.IsComplete = true
		search.Responses = responses
		orchestrator.Tick(context.Background())
	}
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateFailed {
		t.Fatalf("state %q err %q, want failed", found.State, found.Error)
	}
	if len(slskdFake.enqueued["standard"]) != 0 {
		t.Fatalf("standard files must not be enqueued: %v", slskdFake.enqueued)
	}
}

func TestFailoverRejectsMismatchedReplacementEdition(t *testing.T) {
	// a standard-edition want whose only replacement is in a live
	// directory must stay unplanned and fail loudly
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "flacA", Files: []slskd.File{
			{Filename: `a\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `a\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "flacB", Files: []slskd.File{
			{Filename: `b\SAETIA\03 - storm.flac`, Size: 29},
			{Filename: `b\SAETIA\04 - ground.flac`, Size: 39},
		}},
		{Username: "liveC", Files: []slskd.File{
			{Filename: `live\SAETIA (Live)\01 - vault.flac`, Size: 10},
			{Filename: `live\SAETIA (Live)\02 - orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.Owners[`a\SAETIA\01 - vault.flac`] != "flacA" || found.Owners[`b\SAETIA\03 - storm.flac`] != "flacB" {
		t.Fatalf("initial split wrong: %v", found.Owners)
	}
	// flacA permanently refuses its files: the per-slot failover must
	// not swap them for live-edition files
	slskdFake.downloads = []slskd.UserResponse{failedTransfers("flacA", map[string]int64{
		`a\SAETIA\01 - vault.flac`: 9,
		`a\SAETIA\02 - orbit.flac`: 19,
	}, "File not shared.")}
	for i := 0; i < 4; i++ {
		orchestrator.Tick(context.Background())
	}
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateSearching {
		t.Fatalf("state %q, want searching after burnout", found.State)
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateFailed {
		t.Fatalf("state %q err %q, want failed (no compatible replacement)", found.State, found.Error)
	}
	if !strings.Contains(found.Error, "no source left") {
		t.Fatalf("error %q should say no source left", found.Error)
	}
	for _, file := range found.Enqueued {
		if strings.Contains(file.Filename, "(Live)") {
			t.Fatalf("live replacement must not be enqueued: %v", found.Enqueued)
		}
	}
}

func TestFreshPickKeepsOnlyRequestedOriginalEdition(t *testing.T) {
	// desired standard/original release; (2011 Remaster) sources offer the
	// same track titles alongside a usable original source — the plan
	// must take only the original source
	slskdFake := newFakeSlskd()
	katydFake := editionResolver("Saetia", "vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	if found.ReleaseTitle != "Saetia" {
		t.Fatalf("ReleaseTitle = %q, want the standard title", found.ReleaseTitle)
	}
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "remasterfull", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `l\SAETIA (2011 Remaster)\01 - vault.flac`, Size: 9},
			{Filename: `l\SAETIA (2011 Remaster)\02 - orbit.flac`, Size: 19},
			{Filename: `l\SAETIA (2011 Remaster)\03 - storm.flac`, Size: 29},
			{Filename: `l\SAETIA (2011 Remaster)\04 - ground.flac`, Size: 39},
		}},
		{Username: "origfull", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `o\SAETIA\01 - vault.flac`, Size: 10},
			{Filename: `o\SAETIA\02 - orbit.flac`, Size: 20},
			{Filename: `o\SAETIA\03 - storm.flac`, Size: 30},
			{Filename: `o\SAETIA\04 - ground.flac`, Size: 40},
		}},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q, want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 4 {
		t.Fatalf("enqueued %d files, want the four tracks from the original source", len(found.Enqueued))
	}
	for _, file := range found.Enqueued {
		if found.Owners[file.Filename] != "origfull" {
			t.Fatalf("file %q should belong to origfull: owners %v", file.Filename, found.Owners)
		}
	}
	if len(slskdFake.enqueued["origfull"]) != 4 {
		t.Fatalf("origfull enqueued %d files, want 4", len(slskdFake.enqueued["origfull"]))
	}
	if len(slskdFake.enqueued["remasterfull"]) != 0 {
		t.Fatalf("remastered editions must not contribute: %v", slskdFake.enqueued["remasterfull"])
	}
}

func TestFreshPickKeepsRequestedLiveMultiDisc(t *testing.T) {
	// desired live edition laid out with CD 1 / Disc 2 disc-subdirectory
	// layouts, pooled across live sources; a remastered CD-layout source
	// must never enter the pool
	slskdFake := newFakeSlskd()
	katydFake := editionResolver("Saetia (Live)", "vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "liveCD", Files: []slskd.File{
			{Filename: `l1\SAETIA (Live)\CD 1\01 - vault.flac`, Size: 9},
			{Filename: `l1\SAETIA (Live)\CD 1\02 - orbit.flac`, Size: 19},
		}},
		{Username: "liveDisc", Files: []slskd.File{
			{Filename: `l2\SAETIA (Live)\Disc 2\03 - storm.flac`, Size: 29},
			{Filename: `l2\SAETIA (Live)\Disc 2\04 - ground.flac`, Size: 39},
		}},
		{Username: "remasterCD", Files: []slskd.File{
			{Filename: `r\SAETIA (2011 Remaster)\CD 1\01 - vault.flac`, Size: 10},
			{Filename: `r\SAETIA (2011 Remaster)\Disc 2\02 - orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q, want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 4 {
		t.Fatalf("enqueued %d files, want all four live tracks", len(found.Enqueued))
	}
	for _, file := range found.Enqueued {
		if strings.Contains(file.Filename, "Remaster") || !strings.Contains(file.Filename, "(Live)") {
			t.Fatalf("unexpected file in selection: %q", file.Filename)
		}
	}
	// the pool splits the two discs across the two live lanes
	if found.Owners[`l1\SAETIA (Live)\CD 1\01 - vault.flac`] != "liveCD" ||
		found.Owners[`l1\SAETIA (Live)\CD 1\02 - orbit.flac`] != "liveCD" ||
		found.Owners[`l2\SAETIA (Live)\Disc 2\03 - storm.flac`] != "liveDisc" ||
		found.Owners[`l2\SAETIA (Live)\Disc 2\04 - ground.flac`] != "liveDisc" {
		t.Fatalf("pool lanes wrong: owners %v", found.Owners)
	}
	if len(slskdFake.enqueued["liveCD"]) != 2 || len(slskdFake.enqueued["liveDisc"]) != 2 {
		t.Fatalf("live lanes wrong: %v", slskdFake.enqueued)
	}
	if len(slskdFake.enqueued["remasterCD"]) != 0 {
		t.Fatalf("remastered disc layout must not contribute: %v", slskdFake.enqueued["remasterCD"])
	}
}

func TestFreshPickRecognizesDVDDiscDirectories(t *testing.T) {
	// a DVD 1 disc-directory layout must resolve to the album directory, not
	// be treated as the album itself: the live source is usable, and a
	// remastered source with the same layout is still rejected
	slskdFake := newFakeSlskd()
	katydFake := editionResolver("Saetia (Live)", "vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "liveDVD", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `l\SAETIA (Live)\DVD 1\01 - vault.flac`, Size: 9},
			{Filename: `l\SAETIA (Live)\DVD 1\02 - orbit.flac`, Size: 19},
		}},
		{Username: "remasterDVD", Files: []slskd.File{
			{Filename: `r\SAETIA (2011 Remaster)\DVD 1\01 - vault.flac`, Size: 10},
			{Filename: `r\SAETIA (2011 Remaster)\DVD 1\02 - orbit.flac`, Size: 20},
		}},
	}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q, want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 2 {
		t.Fatalf("enqueued %d files, want both tracks from the live DVD source", len(found.Enqueued))
	}
	for _, file := range found.Enqueued {
		if found.Owners[file.Filename] != "liveDVD" {
			t.Fatalf("file %q should belong to liveDVD: owners %v", file.Filename, found.Owners)
		}
	}
	if len(slskdFake.enqueued["liveDVD"]) != 2 {
		t.Fatalf("liveDVD enqueued %d files, want 2", len(slskdFake.enqueued["liveDVD"]))
	}
	if len(slskdFake.enqueued["remasterDVD"]) != 0 {
		t.Fatalf("remastered DVD-layout files must not enter the selection: %v", slskdFake.enqueued["remasterDVD"])
	}
}

func TestPoolBalancesBySpeed(t *testing.T) {
	// two complete flac peers, equal-sized tracks, 2:1 upload speeds:
	// the faster peer must take about twice the work, not a count-equal
	// share. Both full hosts pooled, six tracks.
	slskdFake := newFakeSlskd()
	titles := []string{"vault", "orbit", "storm", "ground", "ember", "sacred"}
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground", "ember", "sacred")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	files := func(prefix string) []slskd.File {
		list := []slskd.File{}
		for i, title := range titles {
			list = append(list, slskd.File{Filename: fmt.Sprintf(`%s\%02d - %s.flac`, prefix, i+1, title), Size: 100})
		}
		return list
	}
	search.Responses = []slskd.Response{
		{Username: "slow", UploadSpeed: 1000000, Files: files("slow")},
		{Username: "fast", UploadSpeed: 2000000, Files: files("fast")},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if len(w.Enqueued) != 6 {
		t.Fatalf("plan should cover all six tracks: %d", len(w.Enqueued))
	}
	if got := len(slskdFake.enqueued["fast"]); got != 4 {
		t.Fatalf("faster peer should carry four of six tracks: %d", got)
	}
	if got := len(slskdFake.enqueued["slow"]); got != 2 {
		t.Fatalf("slower peer should carry two of six tracks: %d", got)
	}
}

func TestPoolBalancesByBytesNotTrackCount(t *testing.T) {
	// equal speeds, deliberately unequal file sizes of equal total bytes:
	// correct allocation equalizes projected time, not file counts — one
	// peer carries a single large file, the other three small files
	slskdFake := newFakeSlskd()
	titles := []string{"vault", "orbit", "storm", "ground"}
	sizes := []int64{300, 100, 100, 100}
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	files := func(prefix string) []slskd.File {
		list := []slskd.File{}
		for i, title := range titles {
			list = append(list, slskd.File{Filename: fmt.Sprintf(`%s\%02d - %s.flac`, prefix, i+1, title), Size: sizes[i]})
		}
		return list
	}
	search.Responses = []slskd.Response{
		{Username: "apeer", UploadSpeed: 1000000, Files: files("apeer")},
		{Username: "bpeer", UploadSpeed: 1000000, Files: files("bpeer")},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if got := len(slskdFake.enqueued["apeer"]); got != 1 {
		t.Fatalf("apeer should carry the single large file: %d", got)
	}
	if got := len(slskdFake.enqueued["bpeer"]); got != 3 {
		t.Fatalf("bpeer should carry the three small files: %d", got)
	}
	fileBytes := map[string]int64{}
	fileCount := map[string]int{}
	for _, file := range w.Enqueued {
		fileBytes[w.Owners[file.Filename]] += file.Size
		fileCount[w.Owners[file.Filename]]++
	}
	if fileBytes["apeer"] != 300 || fileBytes["bpeer"] != 300 {
		t.Fatalf("projected time should equalize bytes per lane: %v", fileBytes)
	}
	if fileCount["apeer"] != 1 || fileCount["bpeer"] != 3 {
		t.Fatalf("lane shapes wrong: %v", fileCount)
	}
}

func TestPoolUnknownSpeedUsesMedianFallback(t *testing.T) {
	// one known positive speed and one unknown peer, equal-size tracks:
	// the unknown peer's effective speed falls back to the median of
	// reported speeds (the known speed), so it is treated as typical —
	// not neutral or slow — and both peers carry half of the album
	slskdFake := newFakeSlskd()
	titles := []string{"vault", "orbit", "storm", "ground", "ember", "sacred"}
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground", "ember", "sacred")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	files := func(prefix string) []slskd.File {
		list := []slskd.File{}
		for i, title := range titles {
			list = append(list, slskd.File{Filename: fmt.Sprintf(`%s\%02d - %s.flac`, prefix, i+1, title), Size: 100})
		}
		return list
	}
	search.Responses = []slskd.Response{
		{Username: "known", UploadSpeed: 2000000, Files: files("known")},
		{Username: "zed", UploadSpeed: 0, Files: files("zed")},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	if len(w.Enqueued) != 6 {
		t.Fatalf("plan should cover all six tracks: %d", len(w.Enqueued))
	}
	if got := len(slskdFake.enqueued["zed"]); got != 3 {
		t.Fatalf("unknown peer should carry exactly 3 of 6 tracks (median = known speed): %d", got)
	}
	if got := len(slskdFake.enqueued["known"]); got != 3 {
		t.Fatalf("known peer should carry exactly 3 of 6 tracks: %d", got)
	}
}

func TestFailoverPrefersLowerProjectedTime(t *testing.T) {
	// equal speeds, equal files: lanes = 4 tracks / 2 min share = 2,
	// taken from the two biggest flac contributors (fast and mid), each
	// carrying two tracks; zed owns none. After one fast track burns
	// out, zed stays idle while mid still carries two live tracks, so
	// the idle lane wins under projected time. The old track-count
	// lane-reuse policy would hand the slot to still-loaded mid, which
	// this test must rule out.
	slskdFake := newFakeSlskd()
	titles := []string{"vault", "orbit", "storm", "ground"}
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	files := func(prefix string) []slskd.File {
		list := []slskd.File{}
		for i, title := range titles {
			list = append(list, slskd.File{Filename: fmt.Sprintf(`%s\%02d - %s.flac`, prefix, i+1, title), Size: 100})
		}
		return list
	}
	search.Responses = []slskd.Response{
		{Username: "fast", UploadSpeed: 1000000, Files: files("fast")},
		{Username: "mid", UploadSpeed: 1000000, Files: files("mid")},
		{Username: "zed", UploadSpeed: 1000000, Files: files("zed")},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	// both lanes carry two tracks, zed owns nothing — the setup that
	// makes the projected-time choice and the track-count policy split
	fastPeer, midPeer, zedPeer := 0, 0, 0
	for _, f := range w.Enqueued {
		switch w.Owners[f.Filename] {
		case "fast":
			fastPeer++
		case "mid":
			midPeer++
		case "zed":
			zedPeer++
		}
	}
	if fastPeer != 2 || midPeer != 2 || zedPeer != 0 {
		t.Fatalf("setup: fast/mid/zed own %d/%d/%d tracks, want 2/2/0", fastPeer, midPeer, zedPeer)
	}
	// fast refuses one of its tracks four times; it burns out and the
	// slot must re-source
	dead := ""
	for _, f := range w.Enqueued {
		if w.Owners[f.Filename] == "fast" {
			dead = f.Filename
			break
		}
	}
	if dead == "" {
		t.Fatal("setup: fast lane owns no file")
	}
	basename := dead[strings.LastIndexAny(dead, `\/`)+1:]
	expected := `zed\` + basename
	for i := 0; i < 4; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "fast", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: dead, Size: 100, State: "Completed, Errored", Exception: strPtr("hard time limit")},
		}}}}}
		orchestrator.Tick(context.Background())
		w = find(t, orchestrator, want.ID)
	}
	if w.State != fetch.StateSearching {
		t.Fatalf("burnout should search: state %q", w.State)
	}
	// the failover round must re-source the dead slot to the idle lane
	// with the lowest projected time (zed), not to the still-loaded
	// mid lane which the old most-live-tracks preference would pick
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("failover should download: state %q err %q", w.State, w.Error)
	}
	if w.Owners[expected] != "zed" {
		t.Fatalf("dead slot should move to the idle peer zed, not still-loaded mid: owners %v", w.Owners)
	}
	if len(w.Enqueued) != 4 {
		t.Fatalf("enqueued %d, want all four tracks still planned", len(w.Enqueued))
	}
}

func TestFailoverExcludesBoundFilesFromLiveLoad(t *testing.T) {
	// completed local bytes are not pending download work: a file
	// already bound in w.Paths must not inflate its lane's live load
	// when failover picks the replacement. fast owns the dying track
	// and contributes nothing live. mid owns three files: ground and
	// orbit are pending, sacred is bound on disk. zed owns two live
	// files. Counting sacred as live would make mid project
	// (300 + 400)/1e6 vs zed's (200 + 400)/1e6 and flip the pick to
	// zed; with the binding excluded, mid projects (200 + 400)/1e6,
	// tying zed and winning the smaller-name tie-break.
	slskdFake := newFakeSlskd()
	titles := []string{"vault", "orbit", "storm", "ground", "ember", "sacred"}
	sizes := []int64{400, 100, 100, 100, 100, 100}
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground", "ember", "sacred")
	orchestrator, root := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	w := find(t, orchestrator, want.ID)
	search := slskdFake.searches[w.SearchID]
	search.IsComplete = true
	files := func(prefix string) []slskd.File {
		list := []slskd.File{}
		for i, title := range titles {
			list = append(list, slskd.File{Filename: fmt.Sprintf(`%s\%02d - %s.flac`, prefix, i+1, title), Size: sizes[i]})
		}
		return list
	}
	search.Responses = []slskd.Response{
		{Username: "fast", UploadSpeed: 1000000, Files: files("fast")},
		{Username: "mid", UploadSpeed: 1000000, Files: files("mid")},
		{Username: "zed", UploadSpeed: 1000000, Files: files("zed")},
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("state %q err %q", w.State, w.Error)
	}
	// pin the setup: fast carries vault, mid carries orbit, ground and
	// sacred, zed carries storm and ember
	if w.Owners[`fast\01 - vault.flac`] != "fast" {
		t.Fatalf("fast lane should carry vault: %v", w.Owners)
	}
	if w.Owners[`mid\02 - orbit.flac`] != "mid" || w.Owners[`mid\04 - ground.flac`] != "mid" || w.Owners[`mid\06 - sacred.flac`] != "mid" {
		t.Fatalf("mid lane should carry orbit, ground and sacred: %v", w.Owners)
	}
	if w.Owners[`zed\03 - storm.flac`] != "zed" || w.Owners[`zed\05 - ember.flac`] != "zed" {
		t.Fatalf("zed lane should carry storm and ember: %v", w.Owners)
	}
	// sacred lands on disk: it binds as completed work and must leave
	// the live-load sum
	downloads := filepath.Join(root, "downloads")
	if err := os.MkdirAll(downloads, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(downloads, "06 - sacred.flac"), make([]byte, 100), 0o644); err != nil {
		t.Fatalf("write sacred: %v", err)
	}
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.Paths[`mid\06 - sacred.flac`] == "" {
		t.Fatalf("sacred should bind once it lands on disk: %v", w.Paths)
	}
	// vault fails four times and burns out
	dead := `fast\01 - vault.flac`
	for i := 0; i < 4; i++ {
		slskdFake.downloads = []slskd.UserResponse{{Username: "fast", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: dead, Size: 400, State: "Completed, Errored", Exception: strPtr("hard time limit")},
		}}}}}
		orchestrator.Tick(context.Background())
		w = find(t, orchestrator, want.ID)
	}
	if w.State != fetch.StateSearching {
		t.Fatalf("burnout should search: state %q err %q", w.State, w.Error)
	}
	// the failover round must hand the dead slot to mid: with the
	// bound sacred excluded, mid projects (200 + 400)/1e6, tying
	// zed's (200 + 400)/1e6 and winning the smaller-name tie-break.
	// Counting sacred as live would make mid project (300 + 400)/1e6
	// and flip the pick to zed.
	orchestrator.Tick(context.Background())
	w = find(t, orchestrator, want.ID)
	if w.State != fetch.StateDownloading {
		t.Fatalf("failover should download: state %q err %q", w.State, w.Error)
	}
	if w.Owners[`mid\01 - vault.flac`] != "mid" {
		t.Fatalf("dead slot should move to mid (bound file excluded from live load): owners %v", w.Owners)
	}
	if _, got := w.Owners[`zed\01 - vault.flac`]; got {
		t.Fatalf("zed must not take the dead slot: owners %v", w.Owners)
	}
}

func TestDuplicateCopyDoesNotFillAnotherTrack(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Alpha", "Alpine")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username:          "peer",
		HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `Album\01 - Alpha.flac`, Size: 100},
			{Filename: `Album\01 - Alpha (copy).flac`, Size: 101},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateFailed {
		t.Fatalf("state = %q (%s), want failed at coverage 1/2", found.State, found.Error)
	}
	if len(slskdFake.enqueuedSeq) != 0 {
		t.Fatalf("nothing should be enqueued: %+v", slskdFake.enqueuedSeq)
	}
}

func TestDuplicateCopiesCollapseToOneSlot(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Alpha", "Beta")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username:          "peer",
		HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `Album\01 - Alpha.flac`, Size: 100},
			{Filename: `Album\01 - Alpha (copy).flac`, Size: 101},
			{Filename: `Album\02 - Beta.flac`, Size: 102},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 2 || len(slskdFake.enqueued["peer"]) != 2 {
		t.Fatalf("enqueued want=%d peer=%d, want exactly 2", len(found.Enqueued), len(slskdFake.enqueued["peer"]))
	}
	slots := map[int]bool{}
	for _, file := range found.Enqueued {
		slot, ok := found.Slots[file.Filename]
		if !ok {
			t.Fatalf("no slot for %s: %v", file.Filename, found.Slots)
		}
		slots[slot] = true
	}
	if len(slots) != 2 || !slots[0] || !slots[1] {
		t.Fatalf("slots = %v, want 0 and 1", slots)
	}
}

func TestFlacAndMp3CopiesPreferFlac(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Alpha", "Beta")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username:          "peer",
		HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `Album\01 - Alpha.flac`, Size: 100},
			{Filename: `Album\01 - Alpha.mp3`, Size: 50},
			{Filename: `Album\02 - Beta.flac`, Size: 102},
			{Filename: `Album\02 - Beta.mp3`, Size: 51},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 2 || len(slskdFake.enqueued["peer"]) != 2 {
		t.Fatalf("enqueued want=%d peer=%d, want exactly 2", len(found.Enqueued), len(slskdFake.enqueued["peer"]))
	}
	for _, file := range found.Enqueued {
		if strings.ToLower(filepath.Ext(file.Filename)) != ".flac" {
			t.Fatalf("enqueued lossy file %q, want flac", file.Filename)
		}
	}
}

func TestNoTitleDedupesCopies(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver()
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username:          "peer",
		HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `Album\01 - Alpha.flac`, Size: 100},
			{Filename: `Album\01 - Alpha.mp3`, Size: 50},
			{Filename: `Album\02 - Beta.flac`, Size: 102},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 2 || len(slskdFake.enqueued["peer"]) != 2 {
		t.Fatalf("enqueued want=%d peer=%d, want exactly 2", len(found.Enqueued), len(slskdFake.enqueued["peer"]))
	}
	for _, file := range found.Enqueued {
		if strings.ToLower(filepath.Ext(file.Filename)) != ".flac" {
			t.Fatalf("enqueued lossy file %q, want flac", file.Filename)
		}
	}
}

func TestTrackNumberAloneDoesNotMatchUnrelatedTitle(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Alpha", "Beta")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `Album\01 - Completely Different.flac`, Size: 100},
			{Filename: `Album\02 - Nothing Alike.flac`, Size: 101},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateFailed {
		t.Fatalf("state = %q (%s), want failed", found.State, found.Error)
	}
	if len(slskdFake.enqueuedSeq) != 0 {
		t.Fatalf("nothing should be enqueued: %+v", slskdFake.enqueuedSeq)
	}
}

func TestCrossScriptTrackNumberStillMatches(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("日本語", "別の曲")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `Album\01 - Romaji.flac`, Size: 100},
			{Filename: `Album\02 - Other.flac`, Size: 101},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading || len(found.Enqueued) != 2 {
		t.Fatalf("state = %q enqueued = %d (%s), want downloading with 2 files", found.State, len(found.Enqueued), found.Error)
	}
}

func TestDistinctSameTitleTracksNotDeduped(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("Intro", "Intro")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, _ := orchestrator.Add(fetch.Spec{Artist: "someartist", Album: "somealbum", Year: 0, GroupID: ""})
	orchestrator.Tick(context.Background())
	found := find(t, orchestrator, want.ID)
	search := slskdFake.searches[found.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer",
		Files: []slskd.File{
			{Filename: `Album\01 - Intro.flac`, Size: 100},
			{Filename: `Album\02 - Intro.flac`, Size: 101},
			{Filename: `Album\Intro.flac`, Size: 102},
		},
	}}
	orchestrator.Tick(context.Background())
	found = find(t, orchestrator, want.ID)
	if found.State != fetch.StateDownloading {
		t.Fatalf("state = %q (%s), want downloading", found.State, found.Error)
	}
	if len(found.Enqueued) != 2 || len(slskdFake.enqueued["peer"]) != 2 {
		t.Fatalf("enqueued want=%d peer=%d, want exactly 2", len(found.Enqueued), len(slskdFake.enqueued["peer"]))
	}
	slots := map[int]bool{}
	for _, file := range found.Enqueued {
		slot, ok := found.Slots[file.Filename]
		if !ok {
			t.Fatalf("no slot for %s", file.Filename)
		}
		if slots[slot] {
			t.Fatalf("duplicate slot %d", slot)
		}
		slots[slot] = true
	}
	if len(slots) != 2 {
		t.Fatalf("slots = %v, want two unique slots", slots)
	}
}

func TestSearchFallsBackToResolvedNames(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("One")
	katydFake.resolveGroup.Candidates[0].Artist = "Real Artist"
	katydFake.resolveGroup.Candidates[0].Title = "Real Album"
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "typed", Album: "typo", Year: 0, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	if search == nil || search.SearchText != "typed typo" {
		t.Fatalf("first search = %+v, want typed typo", search)
	}

	search.IsComplete = true
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search = slskdFake.searches[want.SearchID]
	if search == nil || search.SearchText != "Real Artist Real Album" {
		t.Fatalf("second search = %+v, want Real Artist Real Album", search)
	}
	if want.SearchAttempt != 1 {
		t.Fatalf("search attempt = %d, want 1", want.SearchAttempt)
	}

	search.IsComplete = true
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search = slskdFake.searches[want.SearchID]
	if search == nil || search.SearchText != "Real Album" {
		t.Fatalf("third search = %+v, want Real Album", search)
	}

	search.IsComplete = true
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed {
		t.Fatalf("exhausted searches should fail the want: state %q query %q error %q", want.State, want.SearchQuery, want.Error)
	}
}

func TestPartialFreshEnqueueCleansApplied(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit", "storm", "ground")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{
		{Username: "halfa", HasFreeUploadSlot: true, Files: []slskd.File{
			{Filename: `a\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `a\SAETIA\02 - orbit.flac`, Size: 19},
		}},
		{Username: "halfb", Files: []slskd.File{
			{Filename: `b\saetia\03 - storm.flac`, Size: 29},
			{Filename: `b\saetia\04 - ground.flac`, Size: 39},
		}},
	}
	slskdFake.downloads = []slskd.UserResponse{
		{Username: "halfa", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t1", Filename: `a\SAETIA\01 - vault.flac`, Size: 9, State: "Queued, Remotely"},
		}}}},
		{Username: "halfb", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
			{ID: "t2", Filename: `b\saetia\03 - storm.flac`, Size: 29, State: "Queued, Remotely"},
		}}}},
	}
	slskdFake.failEnqueue = map[string]error{
		"halfb": errors.New(`status 500: "Failed to connect to user halfb"`),
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateSearching || len(want.Enqueued) != 0 {
		t.Fatalf("partial fresh enqueue should leave the want searching empty: state %q enqueued %d error %q", want.State, len(want.Enqueued), want.Error)
	}
	removedSuccessful, removedFailed := false, false
	for _, r := range slskdFake.removed {
		if r.user == "halfa" && r.id == "t1" && r.local {
			removedSuccessful = true
		}
		if r.user == "halfb" && r.id == "t2" {
			removedFailed = true
		}
	}
	if !removedSuccessful {
		t.Fatalf("the applied transfer should be removed with local data: %+v", slskdFake.removed)
	}
	if removedFailed {
		t.Fatalf("the failed peer's un-enqueued transfer must not be removed: %+v", slskdFake.removed)
	}
}

func TestServerDownDoesNotBurnAttempts(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault", "orbit")
	orchestrator, _ := harness(t, slskdFake, katydFake)
	want, err := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	search.IsComplete = true
	search.Responses = []slskd.Response{{
		Username: "peer", HasFreeUploadSlot: true,
		Files: []slskd.File{
			{Filename: `dir\SAETIA\01 - vault.flac`, Size: 9},
			{Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19},
		},
	}}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading {
		t.Fatalf("setup: want should download: state %q error %q", want.State, want.Error)
	}
	file := `dir\SAETIA\01 - vault.flac`
	slskdFake.downloads = []slskd.UserResponse{{Username: "peer", Directories: []slskd.DirectoryResponse{{Files: []slskd.Transfer{
		{ID: "t1", Filename: file, Size: 9, State: "Completed, Errored", Exception: strPtr("Too many files")},
		{ID: "t2", Filename: `dir\SAETIA\02 - orbit.flac`, Size: 19, State: "Queued, Remotely"},
	}}}}}
	slskdFake.failEnqueue = map[string]error{"peer": fmt.Errorf(
		`POST /api/v0/transfers/downloads/peer: status 500: "The server connection must be connected and logged in to fetch user endpoint (currently: Disconnected)"`)}
	for i := 0; i < 4; i++ {
		orchestrator.Tick(context.Background())
		want = find(t, orchestrator, want.ID)
		if want.Attempts[file] != 0 {
			t.Fatalf("tick %d burned attempts during the outage: %v", i+1, want.Attempts)
		}
	}
	slskdFake.failEnqueue = nil
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateDownloading || want.Attempts[file] != 1 {
		t.Fatalf("after the outage the retry should count once: state %q attempts %v error %q", want.State, want.Attempts, want.Error)
	}
}

func TestSearchStaleUsesSearchStart(t *testing.T) {
	slskdFake := newFakeSlskd()
	katydFake := autoTitlesResolver("vault")
	dir := t.TempDir()
	store, err := fetch.OpenStore(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	orchestrator := fetch.New(store, fetch.Config{
		Slskd:        slskdFake,
		Katyd:        katydFake,
		DownloadsDir: filepath.Join(dir, "downloads"),
	})
	want, err := orchestrator.Add(fetch.Spec{Artist: "saetia", Album: "saetia", Year: 0, GroupID: ""})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	search := slskdFake.searches[want.SearchID]
	if search == nil || search.IsComplete {
		t.Fatalf("setup: want should have an incomplete search: %+v", search)
	}
	now := time.Now().UTC()
	store.Want.Wants[0].SearchSince = now.Add(-7 * time.Hour)
	store.Want.Wants[0].UpdatedAt = now
	if err := store.Save(); err != nil {
		t.Fatalf("save: %v", err)
	}
	orchestrator.Tick(context.Background())
	want = find(t, orchestrator, want.ID)
	if want.State != fetch.StateFailed || !strings.Contains(want.Error, "search stale") {
		t.Fatalf("state %q error %q, want failed with search stale", want.State, want.Error)
	}
}
