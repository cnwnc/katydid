package importer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	taglib "go.senan.xyz/taglib"

	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/match"
	"doppel.moe/katydid/internal/mb"
	"doppel.moe/katydid/internal/policy"
	"doppel.moe/katydid/internal/safe"
	"doppel.moe/katydid/internal/sidecar"
	"doppel.moe/katydid/internal/tags"
)

var ErrTargetExists = errors.New("target album directory already exists")
var ErrNoDecision = errors.New("no pending decision with that token")
var ErrUnmatchedFiles = errors.New("directory does not match the release")

const (
	statusImported      = "imported"
	statusNeedsDecision = "needs_decision"
	statusSkipped       = "skipped"
)

type Request struct {
	Dir     string `json:"dir"`
	Artist  string `json:"artist,omitempty"`
	Album   string `json:"album,omitempty"`
	Year    int    `json:"year,omitempty"`
	MBID    string `json:"mbid,omitempty"`
	Replace bool   `json:"replace,omitempty"`
	By      string `json:"by,omitempty"`
	Request string `json:"request,omitempty"`
}

type Decision struct {
	Token      string            `json:"token"`
	Dir        string            `json:"dir"`
	Evidence   match.Evidence    `json:"evidence"`
	Candidates []match.Candidate `json:"candidates"`
	Remap      *Remap            `json:"remap,omitempty"`
}

// Remap is the manual file-to-track pairing table for a release whose
// track list does not line up with the directory. Indexes are 1-based;
// files absent from Map are unpaired.
type Remap struct {
	Pick   int          `json:"pick"`
	Files  []RemapFile  `json:"files"`
	Tracks []RemapTrack `json:"tracks"`
	Map    map[int]int  `json:"map"`
}

type RemapFile struct {
	Index int    `json:"index"`
	File  string `json:"file"`
	Title string `json:"title"`
}

type RemapTrack struct {
	Index  int    `json:"index"`
	Number string `json:"number"`
	Title  string `json:"title"`
}

// DecideInput is one interaction with a pending decision: pick a
// candidate, add one remap pair, accept the current pairing (leaving
// unpaired files out of the import), or skip.
type DecideInput struct {
	Pick       int  `json:"pick"`
	Skip       bool `json:"skip"`
	Accept     bool `json:"accept"`
	RemapFile  int  `json:"remap_file"`
	RemapTrack int  `json:"remap_track"`
}

type Result struct {
	Status   string    `json:"status"`
	AlbumID  string    `json:"album_id,omitempty"`
	Format   string    `json:"format,omitempty"`
	Decision *Decision `json:"decision,omitempty"`
	Notes    []string  `json:"notes,omitempty"`
}

type sourceFile struct {
	path string
	base string
	ext  string
	tags tags.Tags
}

type pending struct {
	request    Request
	evidence   match.Evidence
	files      []sourceFile
	candidates []match.Candidate
	pick       int
	overrides  map[int]int
}

type Manager struct {
	index *library.Index
	mb    *mb.Client

	mu        sync.Mutex
	decisions map[string]*pending
	results   map[string]Result
}

// RecordedResult reports the outcome of an import request keyed by its
// Request id, for callers that drove a decision through another channel.
func (m *Manager) RecordedResult(request string) (Result, bool) {
	if request == "" {
		return Result{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	result, ok := m.results[request]
	return result, ok
}

func (m *Manager) record(request string, result Result) {
	if request == "" {
		return
	}
	if m.results == nil {
		m.results = map[string]Result{}
	}
	m.results[request] = result
}

func New(index *library.Index, client *mb.Client) *Manager {
	return &Manager{index: index, mb: client, decisions: map[string]*pending{}}
}

func (m *Manager) Import(ctx context.Context, req Request) (*Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	files, err := probeDir(req.Dir)
	if err != nil {
		return nil, err
	}
	evidence, err := buildEvidence(files, req)
	if err != nil {
		return nil, err
	}
	if req.MBID != "" {
		return m.importByMBID(ctx, req, files, evidence)
	}

	strictQuery := mb.BuildQuery(evidence.Artist, evidence.Album)
	releases, err := m.mb.SearchReleases(ctx, strictQuery)
	if err != nil {
		return nil, err
	}
	ranked := match.Rank(evidence, releases)
	if len(ranked) == 0 && evidence.Artist != "" && evidence.Album != "" {
		// a strict artist+release query can miss on spelling or
		// punctuation; retry by album title and let Rank weigh the
		// artist evidence
		releases, err = m.mb.SearchReleases(ctx, mb.BuildAlbumQuery(evidence.Album))
		if err != nil {
			return nil, err
		}
		ranked = match.Rank(evidence, releases)
	}
	if len(ranked) == 0 {
		return nil, fmt.Errorf("no musicbrainz candidates for %s - %s", evidence.Artist, evidence.Album)
	}

	notes := []string{}
	release, err := m.mb.LookupRelease(ctx, ranked[0].ReleaseID)
	if err != nil {
		return nil, err
	}
	coverage := match.Coverage(evidence.TrackTitles, release)
	// an exact track list is identity: every file title matches a
	// distinct release track and the counts agree, so name and year
	// fuzz cannot make it wrong
	perfect := coverage == 1.0 && len(evidence.TrackTitles) > 0 && len(evidence.TrackTitles) == len(release.FlattenedTracks())
	if ranked[0].Auto(evidence) || perfect {
		if coverage >= 0.8 {
			albumID, importedNotes, err := m.publish(req, release, files, nil, false)
			if err == nil {
				m.record(req.Request, Result{Status: statusImported, AlbumID: albumID, Format: formatLabel(release), Notes: importedNotes})
				return &Result{Status: statusImported, AlbumID: albumID, Format: formatLabel(release), Notes: importedNotes}, nil
			}
			if !errors.Is(err, ErrUnmatchedFiles) {
				return nil, err
			}
			notes = append(notes, fmt.Sprintf("top candidate %s - %s rejected: %v", release.Artist(), release.Title, err))
		} else {
			notes = append(notes, fmt.Sprintf("top candidate %s - %s matches by name but only %d%% of the file titles appear in its track list", release.Artist(), release.Title, int(coverage*100)))
		}
	}

	const maxCandidates = 5
	top := ranked
	if len(top) > maxCandidates {
		top = top[:maxCandidates]
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	p := &pending{request: req, evidence: evidence, files: files, candidates: top}
	m.decisions[token] = p
	return &Result{Status: statusNeedsDecision, Notes: notes, Decision: &Decision{
		Token:      token,
		Dir:        req.Dir,
		Evidence:   evidence,
		Candidates: top,
	}}, nil
}

func formatLabel(release *mb.Release) string {
	return strings.Join(match.DistinctFormats(release.Media), " + ")
}

func (m *Manager) importByMBID(ctx context.Context, req Request, files []sourceFile, evidence match.Evidence) (*Result, error) {
	release, err := m.mb.LookupRelease(ctx, req.MBID)
	if err != nil {
		return nil, fmt.Errorf("musicbrainz override %s: %w", req.MBID, err)
	}
	coverage := match.Coverage(evidence.TrackTitles, release)
	albumID, notes, err := m.publish(req, release, files, nil, false)
	if err != nil {
		return nil, err
	}
	notes = append(notes, fmt.Sprintf("musicbrainz id override, matched blind: %s - %s", release.Artist(), release.Title))
	if coverage < 0.8 {
		notes = append(notes, fmt.Sprintf("track title coverage %d%% - verify the files belong to this release", int(coverage*100)))
	}
	result := Result{Status: statusImported, AlbumID: albumID, Format: formatLabel(release), Notes: notes}
	m.record(req.Request, result)
	return &result, nil
}

func (m *Manager) Decide(ctx context.Context, token string, in DecideInput) (*Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.decisions[token]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoDecision, token)
	}
	if in.Skip {
		delete(m.decisions, token)
		m.record(p.request.Request, Result{Status: statusSkipped})
		return &Result{Status: statusSkipped}, nil
	}
	savedPick := p.pick
	savedOverrides := cloneOverrides(p.overrides)
	restore := func() {
		p.pick = savedPick
		p.overrides = savedOverrides
	}

	if in.Pick != 0 {
		if in.Pick < 1 || in.Pick > len(p.candidates) {
			return nil, fmt.Errorf("pick %d out of range 1..%d", in.Pick, len(p.candidates))
		}
		p.pick = in.Pick
		p.overrides = nil
	}
	if p.pick == 0 {
		return nil, errors.New("no candidate picked for this decision yet")
	}

	if in.RemapFile != 0 {
		if in.RemapTrack == 0 {
			restore()
			return nil, errors.New("remap needs a file index and a track index")
		}
		if p.overrides == nil {
			p.overrides = map[int]int{}
		}
		// a track belongs to one file: the newest claim supersedes
		for other, otherTrack := range p.overrides {
			if otherTrack == in.RemapTrack {
				delete(p.overrides, other)
			}
		}
		p.overrides[in.RemapFile] = in.RemapTrack
	}

	release, err := m.mb.LookupRelease(ctx, p.candidates[p.pick-1].ReleaseID)
	if err != nil {
		restore()
		return nil, err
	}

	ordered := orderFiles(p.files)
	pairing, unpaired, err := pairFiles(ordered, release, p.overrides)
	if err != nil {
		restore()
		return nil, err
	}

	if len(unpaired) > 0 && !in.Accept {
		return m.remapResult(ctx, token, p, release, pairing, unpaired)
	}

	albumID, notes, err := m.publish(p.request, release, p.files, p.overrides, in.Accept)
	if err != nil {
		restore()
		return nil, err
	}
	delete(m.decisions, token)
	result := Result{Status: statusImported, AlbumID: albumID, Format: formatLabel(release), Notes: notes}
	m.record(p.request.Request, result)
	return &result, nil
}

// remapResult keeps the decision open and reports the file-to-track
// table plus which other candidates would accept the files unchanged.
func (m *Manager) remapResult(ctx context.Context, token string, p *pending, release *mb.Release, pairing map[int]int, unpaired []int) (*Result, error) {
	notes := []string{
		fmt.Sprintf("%s - %s leaves %d of %d files unplaced", release.Artist(), release.Title, len(unpaired), len(p.files)),
	}
	ordered := orderFiles(p.files)
	for _, fileIndex := range unpaired {
		notes = append(notes, fmt.Sprintf("no place for %q", ordered[fileIndex-1].base))
	}

	pickedID := p.candidates[p.pick-1].ReleaseID
	pairableCount := 0
	reordered := make([]match.Candidate, 0, len(p.candidates))
	failed := make([]match.Candidate, 0, len(p.candidates))
	for i, candidate := range p.candidates {
		candidate.Pairable = false
		if i+1 == p.pick {
			failed = append(failed, candidate)
			continue
		}
		other, err := m.mb.LookupRelease(ctx, candidate.ReleaseID)
		if err == nil && filesPair(p.files, other) {
			candidate.Pairable = true
			pairableCount++
			reordered = append(reordered, candidate)
			continue
		}
		failed = append(failed, candidate)
	}
	reordered = append(reordered, failed...)
	for i := range reordered {
		reordered[i].Number = i + 1
		if reordered[i].ReleaseID == pickedID {
			p.pick = i + 1
		}
	}
	p.candidates = reordered
	if pairableCount > 0 {
		notes = append(notes, fmt.Sprintf("%d other candidate(s) accept these files unchanged (marked * below)", pairableCount))
	}
	notes = append(notes, "reassign with \"kat decide <token> remap <file> <track>\", accept with \"kat decide <token> done\"; unpaired files are left out of the import")

	return &Result{Status: statusNeedsDecision, Notes: notes, Decision: &Decision{
		Token:      token,
		Dir:        p.request.Dir,
		Evidence:   p.evidence,
		Candidates: reordered,
		Remap:      buildRemap(p.pick, ordered, release, pairing),
	}}, nil
}

// buildRemap renders the pairing table shown to the user.
func buildRemap(pick int, ordered []sourceFile, release *mb.Release, pairing map[int]int) *Remap {
	table := &Remap{Pick: pick, Map: map[int]int{}}
	for i, file := range ordered {
		table.Files = append(table.Files, RemapFile{
			Index: i + 1,
			File:  file.base,
			Title: firstNonEmpty(file.tags.Title, match.TitleFromFilename(file.base)),
		})
	}
	for i, track := range release.FlattenedTracks() {
		table.Tracks = append(table.Tracks, RemapTrack{Index: i + 1, Number: track.Number, Title: track.Title})
	}
	for fileIndex, trackIndex := range pairing {
		table.Map[fileIndex] = trackIndex
	}
	return table
}

// Resolve ranks musicbrainz candidates for a bare specifier (no files). Used
// by the fetcher to choose what to search soulseek for; the import gate runs
// later with real evidence.
// Resolve ranks musicbrainz candidates for a bare specifier (no files).
// Fuzzy specifiers resolve release GROUPS (an album and its single share
// a title; the type tiebreak separates them); groupID resolves the
// releases inside one group; mbid pins an exact release.
func (m *Manager) Resolve(ctx context.Context, artist, album string, year int, mbid string, groupID string, limit int) ([]match.Candidate, error) {
	if mbid == "" && groupID == "" && (artist == "" || album == "") {
		return nil, errors.New("artist and album are required")
	}
	limit = clampResolveLimit(limit)
	evidence := match.Evidence{Artist: artist, Album: album, Year: year}

	if mbid != "" {
		release, err := m.mb.LookupRelease(ctx, mbid)
		if err != nil {
			return nil, err
		}
		ranked := match.Rank(evidence, []mb.SearchRelease{searchFromRelease(release)})
		if len(ranked) > 0 {
			ranked[0].TrackTitles = releaseTrackTitles(release)
		}
		return ranked, nil
	}

	if groupID != "" {
		return m.resolveGroup(ctx, evidence, groupID, limit)
	}

	groupQuery := mb.BuildGroupQuery(artist, album)
	groups, err := m.mb.SearchReleaseGroups(ctx, groupQuery)
	if err != nil {
		return nil, err
	}
	hits := make([]mb.SearchRelease, 0, len(groups))
	for _, group := range groups {
		hits = append(hits, groupToSearch(group))
	}
	ranked := match.Rank(evidence, hits)
	if len(ranked) == 0 && album != "" {
		albumQuery := mb.BuildGroupAlbumQuery(album)
		if albumQuery != groupQuery {
			groups, err = m.mb.SearchReleaseGroups(ctx, albumQuery)
			if err != nil {
				return nil, err
			}
			hits = make([]mb.SearchRelease, 0, len(groups))
			for _, group := range groups {
				hits = append(hits, groupToSearch(group))
			}
			ranked = match.Rank(evidence, hits)
		}
	}
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked, nil
}

// clampResolveLimit caps a caller-supplied candidate cap; zero or less
// means the default.
func clampResolveLimit(limit int) int {
	const defaultLimit = 5
	const maxLimit = 25
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

// resolveGroup ranks a group's releases; the group is already trusted,
// so the release list is only ordered (oldest first, then format).
func (m *Manager) resolveGroup(ctx context.Context, evidence match.Evidence, groupID string, limit int) ([]match.Candidate, error) {
	releases, err := m.mb.GroupReleases(ctx, groupID)
	if err != nil {
		return nil, err
	}
	kept := make([]mb.SearchRelease, 0, len(releases))
	for _, release := range releases {
		if release.Status == "Bootleg" || release.Status == "Promotion" {
			continue
		}
		release.ReleaseGroup = nil
		kept = append(kept, release)
	}
	ranked := match.Rank(evidence, kept)
	if len(ranked) == 0 {
		return nil, fmt.Errorf("release group %s has no usable releases", groupID)
	}
	ranked[0].GroupID = groupID
	// the fetcher verifies soulseek results against the release track
	// list, so the chosen release carries its titles (best effort)
	if release, err := m.mb.LookupRelease(ctx, ranked[0].ReleaseID); err == nil {
		ranked[0].TrackTitles = releaseTrackTitles(release)
	}
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked, nil
}

// groupToSearch adapts a release group hit to the release-shaped
// candidate scorer; the group id doubles as the candidate id.
func groupToSearch(group mb.SearchReleaseGroup) mb.SearchRelease {
	search := mb.SearchRelease{
		ID:           group.ID,
		Score:        group.Score,
		Title:        group.Title,
		Date:         group.FirstReleaseDate,
		ArtistCredit: group.ArtistCredit,
	}
	search.ReleaseGroup = &struct {
		ID          string `json:"id"`
		Title       string `json:"title"`
		PrimaryType string `json:"primary-type"`
	}{ID: group.ID, Title: group.Title, PrimaryType: group.PrimaryType}
	return search
}

// releaseTrackTitles lists a release track titles in release order.
func releaseTrackTitles(release *mb.Release) []string {
	titles := []string{}
	for _, track := range release.FlattenedTracks() {
		titles = append(titles, track.Title)
	}
	return titles
}

func searchFromRelease(release *mb.Release) mb.SearchRelease {
	search := mb.SearchRelease{
		ID:           release.ID,
		Score:        100,
		Title:        release.Title,
		Status:       release.Status,
		Date:         release.Date,
		ArtistCredit: release.ArtistCredit,
	}
	if release.ReleaseGroup != nil {
		search.ReleaseGroup = &struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			PrimaryType string `json:"primary-type"`
		}{ID: release.ReleaseGroup.ID, Title: release.Title, PrimaryType: release.ReleaseGroup.PrimaryType}
	}
	for _, medium := range release.Media {
		search.TrackCount += medium.TrackCount
	}
	if search.TrackCount == 0 {
		search.TrackCount = len(release.FlattenedTracks())
	}
	return search
}

func (m *Manager) Decisions() []Decision {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Decision{}
	for token, p := range m.decisions {
		out = append(out, Decision{Token: token, Dir: p.request.Dir, Evidence: p.evidence, Candidates: p.candidates})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Token < out[j].Token })
	return out
}

func buildEvidence(files []sourceFile, req Request) (match.Evidence, error) {
	evidence := match.Evidence{
		Artist: modalValue(files, func(t tags.Tags) string { return firstString(t.AlbumArtists, t.Artists) }),
		Album:  modalValue(files, func(t tags.Tags) string { return t.Album }),
		Year:   modalYear(files),
	}
	if req.Artist != "" {
		evidence.Artist = req.Artist
	}
	if req.Album != "" {
		evidence.Album = req.Album
	}
	if req.Year != 0 {
		evidence.Year = req.Year
	}
	if evidence.Artist == "" && evidence.Album == "" {
		return evidence, fmt.Errorf("no artist or album tags in %s; provide -artist and -album hints", firstNonEmpty(req.Dir, "the source dir"))
	}
	evidence.TrackCount = len(files)
	evidence.TrackTitles = make([]string, 0, len(files))
	for _, file := range sortFiles(files) {
		title := file.tags.Title
		if title == "" {
			title = match.TitleFromFilename(file.base)
		}
		evidence.TrackTitles = append(evidence.TrackTitles, title)
	}
	return evidence, nil
}

func firstString(values []string, fallback []string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	for _, v := range fallback {
		if v != "" {
			return v
		}
	}
	return ""
}

func modalValue(files []sourceFile, pick func(tags.Tags) string) string {
	counts := map[string]int{}
	for _, file := range files {
		if value := strings.TrimSpace(pick(file.tags)); value != "" {
			counts[value]++
		}
	}
	best, bestCount := "", 0
	for value, count := range counts {
		if count > bestCount || (count == bestCount && value < best) {
			best, bestCount = value, count
		}
	}
	return best
}

func modalYear(files []sourceFile) int {
	counts := map[int]int{}
	for _, file := range files {
		if file.tags.Year != 0 {
			counts[file.tags.Year]++
		}
	}
	best, bestCount := 0, 0
	for year, count := range counts {
		if count > bestCount || (count == bestCount && year > best) {
			best, bestCount = year, count
		}
	}
	return best
}

func sortFiles(files []sourceFile) []sourceFile {
	out := make([]sourceFile, len(files))
	copy(out, files)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].tags, out[j].tags
		if a.DiscNumber != b.DiscNumber {
			return a.DiscNumber < b.DiscNumber
		}
		if a.TrackNumber != b.TrackNumber {
			return a.TrackNumber < b.TrackNumber
		}
		return out[i].base < out[j].base
	})
	return out
}

func (m *Manager) publish(req Request, release *mb.Release, files []sourceFile, overrides map[int]int, allowDrop bool) (albumID string, notes []string, err error) {
	root := m.index.Root()
	cfg, err := policy.Ensure(root)
	if err != nil {
		return "", nil, err
	}
	pol, err := cfg.Policy("")
	if err != nil {
		return "", nil, err
	}

	albumArtist := release.Artist()
	if albumArtist == "" {
		albumArtist = firstNonEmpty(req.Artist, "Unknown Artist")
	}
	year := match.YearOf(release.Date)
	if year == 0 {
		year = modalYear(files)
		notes = append(notes, fmt.Sprintf("release has no date, used file year %d", year))
	}
	albumTitle := release.Title

	plan := planFiling(release, albumArtist)
	dir, aliasPlans, err := planAlbumDirs(pol, plan, albumTitle, year)
	if err != nil {
		return "", nil, err
	}
	albumID = dir
	target := filepath.Join(root, albumID)

	targetInfo, targetErr := os.Lstat(target)
	if targetErr == nil && !req.Replace {
		return "", nil, fmt.Errorf("%w: %s (use replace to overwrite)", ErrTargetExists, albumID)
	}
	if targetErr != nil && !errors.Is(targetErr, os.ErrNotExist) {
		return "", nil, fmt.Errorf("inspect target album directory: %w", targetErr)
	}
	replaced := false
	previousAliases := []sidecar.Alias{}
	if targetErr == nil {
		if targetInfo.Mode()&os.ModeSymlink != 0 || !targetInfo.IsDir() {
			return "", nil, fmt.Errorf("refusing to replace non-directory album target %s", albumID)
		}
		replaced = true
		if old, err := sidecar.Load(target); err == nil && old.Filing != nil {
			previousAliases = append(previousAliases, old.Filing.Aliases...)
		}
	}

	stage := filepath.Join(root, ".staging", fmt.Sprintf("%d-%s", time.Now().UnixNano(), safe.Name(albumTitle, "album")))
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return "", nil, fmt.Errorf("create staging dir: %w", err)
	}
	defer os.RemoveAll(stage)

	ordered := orderFiles(files)
	pairing, unpaired, err := pairFiles(ordered, release, overrides)
	if err != nil {
		return "", nil, err
	}
	if len(unpaired) > 0 && !allowDrop {
		names := []string{}
		for _, fileIndex := range unpaired {
			names = append(names, ordered[fileIndex-1].base)
		}
		return "", nil, fmt.Errorf("%w: %d of %d files have no place in %s - %s: %s", ErrUnmatchedFiles, len(unpaired), len(ordered), release.Artist(), release.Title, strings.Join(names, ", "))
	}

	flattened := release.FlattenedTracks()
	mediumOf := mediumPositions(release)
	tracks := make([]sidecar.Track, 0, len(pairing))
	copied := make([]stagedFile, 0, len(pairing))
	titleChanges := []string{}
	for i, file := range ordered {
		trackIndex, ok := pairing[i+1]
		if !ok {
			continue
		}
		dest := filepath.Join(stage, file.base)
		if err := copyFile(file.path, dest); err != nil {
			return "", nil, err
		}
		copied = append(copied, stagedFile{base: file.base, ext: file.ext, tags: file.tags})
		releaseTrack := flattened[trackIndex-1]
		oldTitle := firstNonEmpty(file.tags.Title, match.TitleFromFilename(file.base))
		if match.Similarity(oldTitle, releaseTrack.Title) < 1.0 {
			titleChanges = append(titleChanges, fmt.Sprintf("title: %s -> %s", oldTitle, releaseTrack.Title))
		}
		tracks = append(tracks, trackFromRelease(file, releaseTrack, mediumAt(mediumOf, trackIndex-1)))
	}
	if len(unpaired) > 0 {
		names := []string{}
		for _, fileIndex := range unpaired {
			names = append(names, ordered[fileIndex-1].base)
		}
		notes = append(notes, fmt.Sprintf("left out %d file(s) not part of the release: %s", len(unpaired), strings.Join(names, ", ")))
	}
	notes = append(notes, titleChanges...)

	sc := &sidecar.Album{
		Album:       albumTitle,
		AlbumArtist: albumArtist,
		Year:        year,
		Provenance: sidecar.Provenance{
			Imported: time.Now().UTC(),
			By:       firstNonEmpty(req.By, "cli"),
			Request:  req.Request,
			Origin:   sidecar.Origin{Path: req.Dir},
		},
		Tracks: tracks,
	}
	sc.MusicBrainz.ReleaseID = release.ID
	if release.ReleaseGroup != nil {
		sc.MusicBrainz.ReleaseGroupID = release.ReleaseGroup.ID
	}
	sc.MusicBrainz.Date = release.Date
	sc.Filing = &sidecar.Filing{
		Kind:       string(plan.Kind),
		ArtistID:   plan.Artist.ID,
		ArtistName: plan.Artist.Name,
		Reason:     plan.Reason,
	}
	sc.Label = firstLabel(release)
	sc.CatalogNumber = firstCatalogNumber(release)
	sc.AlbumArtists = distinctOr(mb.CreditList(release.ArtistCredit), []string{albumArtist})
	sc.AlbumArtistSort = mb.SortName(release.ArtistCredit)
	sc.OriginalDate = release.OriginalDate()
	sc.ReleaseType = release.ReleaseType()
	sc.Compilation = release.IsCompilation()
	sc.Genres = release.TopGenres(1)
	if len(sc.Genres) == 0 {
		if genre := modalGenre(files); genre != "" {
			sc.Genres = []string{genre}
		}
	}

	renamed, err := applyTagsAndNames(stage, sc, pol, copied)
	if err != nil {
		return "", nil, err
	}
	notes = append(notes, renamed...)

	if err := sidecar.Save(stage, sc); err != nil {
		return "", nil, err
	}

	if replaced {
		if err := trash(root, target); err != nil {
			return "", nil, err
		}
		notes = append(notes, "previous album moved to .trash")
	}
	if err := ensureAliasParent(root, albumID); err != nil {
		return "", nil, fmt.Errorf("create canonical parent: %w", err)
	}
	if err := os.Rename(stage, target); err != nil {
		if replaced {
			if rerr := restoreFromTrash(root, target); rerr != nil {
				return "", nil, fmt.Errorf("publish %s: %v (restore also failed: %v)", target, err, rerr)
			}
		}
		return "", nil, fmt.Errorf("publish %s: %w", target, err)
	}
	actualAliases, aliasNotes := reconcileAliasesWithResults(root, albumID, previousAliases, aliasPlans)
	notes = append(notes, aliasNotes...)
	sc.Filing.Aliases = actualAliases
	if err := sidecar.Save(target, sc); err != nil {
		notes = append(notes, fmt.Sprintf("save alias metadata: %v", err))
	}
	if err := m.index.RescanDir(albumID); err != nil {
		return "", nil, fmt.Errorf("rescan %s after import: %w", albumID, err)
	}
	return albumID, notes, nil
}

// restoreFromTrash moves the most recent trash entry for a target back
// into place. It is the safety net for a failed publish-after-trash.
func restoreFromTrash(root, target string) error {
	entries, err := os.ReadDir(filepath.Join(root, ".trash"))
	if err != nil {
		return err
	}
	suffix := "-" + filepath.Base(target)
	bestName, bestTime := "", int64(-1)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), suffix) {
			continue
		}
		prefix := strings.TrimSuffix(entry.Name(), suffix)
		nanos, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || nanos <= bestTime {
			continue
		}
		bestName, bestTime = entry.Name(), nanos
	}
	if bestName == "" {
		return fmt.Errorf("no trash entry for %s", filepath.Base(target))
	}
	return os.Rename(filepath.Join(root, ".trash", bestName), target)
}

func firstLabel(release *mb.Release) string {
	for _, info := range release.LabelInfo {
		if info.Label != nil && info.Label.Name != "" {
			return info.Label.Name
		}
	}
	return ""
}

func firstCatalogNumber(release *mb.Release) string {
	for _, info := range release.LabelInfo {
		if info.CatalogNumber != "" {
			return info.CatalogNumber
		}
	}
	return ""
}

// applyTagsAndNames renames staged files to the policy template, writes the
// policy payload into each file's tags, and records both in the sidecar.
// Track totals are per disc on multi-disc albums and album-wide otherwise.
func applyTagsAndNames(stage string, sc *sidecar.Album, pol policy.Policy, staged []stagedFile) ([]string, error) {
	notes := []string{}
	discTotal := 0
	perDisc := map[int]int{}
	for _, track := range sc.Tracks {
		if track.Disc > discTotal {
			discTotal = track.Disc
		}
		perDisc[track.Disc]++
	}
	exts := map[string]string{}
	for _, file := range staged {
		exts[file.base] = file.ext
	}

	used := map[string]bool{}
	for _, file := range staged {
		used[file.base] = true
	}
	files := make([]string, 0, len(sc.Tracks))
	payloads := make([]map[string][]string, 0, len(sc.Tracks))

	for i := range sc.Tracks {
		track := &sc.Tracks[i]
		ext := filepath.Ext(track.File)
		if ext == "" {
			ext = exts[track.File]
		}
		trackTotal := len(sc.Tracks)
		if discTotal > 1 {
			trackTotal = perDisc[track.Disc]
		}
		payload := payloadForTrack(sc, track, pol, trackTotal, discTotal)

		planned, err := policy.PlanFilename(pol, track.Disc, track.Track, track.Title, ext, discTotal)
		if err != nil {
			return nil, fmt.Errorf("plan filename for %s: %w", track.File, err)
		}
		if planned != track.File && used[planned] {
			notes = append(notes, fmt.Sprintf("kept original name %s (planned name taken)", track.File))
			planned = track.File
		}
		if planned != track.File {
			if err := os.Rename(filepath.Join(stage, track.File), filepath.Join(stage, planned)); err != nil {
				return nil, fmt.Errorf("rename %s to %s: %w", track.File, planned, err)
			}
			track.File = planned
		}
		used[planned] = true

		path := filepath.Join(stage, track.File)
		if err := taglib.WriteTags(path, payload, taglib.Clear); err != nil {
			return nil, fmt.Errorf("write tags %s: %w", path, err)
		}
		track.Tags = payload
		files = append(files, track.File)
		payloads = append(payloads, payload)
	}

	sc.TagState = &sidecar.TagState{
		Policy:    pol.Name,
		Applied:   time.Now().UTC(),
		StateHash: policy.HashTracks(files, payloads),
	}
	return notes, nil
}

// payloadForTrack builds the full raw tag map for one track from the album
// metadata, then runs it through the policy. The result is the exact payload
// written into the file.
func payloadForTrack(sc *sidecar.Album, track *sidecar.Track, pol policy.Policy, trackTotal, discTotal int) map[string][]string {
	artistDisplay := firstNonEmpty(track.Artist, sc.AlbumArtist)
	artists := track.Artists
	if len(artists) == 0 {
		artists = []string{artistDisplay}
	}
	raw := map[string][]string{
		"TITLE":       {track.Title},
		"ARTIST":      {artistDisplay},
		"ARTISTS":     artists,
		"ALBUMARTIST": {sc.AlbumArtist},
		"ALBUM":       {sc.Album},
		"TRACKNUMBER": {strconv.Itoa(track.Track)},
		"TRACKTOTAL":  {strconv.Itoa(trackTotal)},
		"DATE":        {firstNonEmpty(sc.MusicBrainz.Date, strconv.Itoa(sc.Year))},
	}
	if discTotal > 1 {
		raw["DISCNUMBER"] = []string{strconv.Itoa(track.Disc)}
		raw["DISCTOTAL"] = []string{strconv.Itoa(discTotal)}
	}
	if sc.AlbumArtistSort != "" {
		raw["ALBUMARTISTSORT"] = []string{sc.AlbumArtistSort}
	}
	if track.ArtistSort != "" {
		raw["ARTISTSORT"] = []string{track.ArtistSort}
	}
	if len(sc.Genres) > 0 {
		raw["GENRE"] = sc.Genres
	}
	if sc.OriginalDate != "" {
		raw["ORIGINALDATE"] = []string{sc.OriginalDate}
		raw["ORIGINALYEAR"] = []string{sc.OriginalDate[:minInt(4, len(sc.OriginalDate))]}
	}
	if sc.ReleaseType != "" {
		raw["RELEASETYPE"] = []string{sc.ReleaseType}
	}
	if sc.Compilation {
		raw["COMPILATION"] = []string{"1"}
	}
	if sc.MusicBrainz.ReleaseID != "" {
		raw["MUSICBRAINZ_ALBUMID"] = []string{sc.MusicBrainz.ReleaseID}
	}
	if sc.MusicBrainz.ReleaseGroupID != "" {
		raw["MUSICBRAINZ_RELEASEGROUPID"] = []string{sc.MusicBrainz.ReleaseGroupID}
	}
	if track.RecordingID != "" {
		raw["MUSICBRAINZ_TRACKID"] = []string{track.RecordingID}
	}
	if track.ReleaseTrackID != "" {
		raw["MUSICBRAINZ_RELEASETRACKID"] = []string{track.ReleaseTrackID}
	}
	if sc.Label != "" {
		raw["LABEL"] = []string{sc.Label}
	}
	if sc.CatalogNumber != "" {
		raw["CATALOGNUMBER"] = []string{sc.CatalogNumber}
	}
	payload := policy.Apply(pol, raw)
	return payload
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type stagedFile struct {
	base string
	ext  string
	tags tags.Tags
}

func probeDir(dir string) ([]sourceFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read dir %s: %w", dir, err)
	}
	files := []sourceFile{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		base := entry.Name()
		ext := filepath.Ext(base)
		if !library.IsAudio(base) {
			if library.IsAudio(base + sniffedExt(filepath.Join(dir, base))) {
				ext = sniffedExt(filepath.Join(dir, base))
			} else {
				continue
			}
		}
		fileTags, err := tags.Read(filepath.Join(dir, base))
		if err != nil {
			return nil, fmt.Errorf("read tags %s: %w", filepath.Join(dir, base), err)
		}
		files = append(files, sourceFile{path: filepath.Join(dir, base), base: base, ext: ext, tags: fileTags})
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no audio files in %s", dir)
	}
	return files, nil
}

// sniffedExt identifies an audio file by content when the name carries no
// usable extension. Returns "" when the bytes are unrecognized.
func sniffedExt(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()

	header := make([]byte, 12)
	read, err := file.Read(header)
	if err != nil || read < 4 {
		return ""
	}
	switch {
	case string(header[0:4]) == "fLaC":
		return ".flac"
	case string(header[0:3]) == "ID3":
		return ".mp3"
	case string(header[0:4]) == "OggS":
		return ".ogg"
	case string(header[4:8]) == "ftyp":
		return ".m4a"
	case string(header[0:4]) == "RIFF" && read >= 12 && string(header[8:12]) == "WAVE":
		return ".wav"
	}
	return ""
}

func copyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open %s: %w", src, err)
	}
	defer in.Close()
	out, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("create %s: %w", dest, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dest)
		return fmt.Errorf("copy %s to %s: %w", src, dest, err)
	}
	if err := out.Close(); err != nil {
		os.Remove(dest)
		return fmt.Errorf("close %s: %w", dest, err)
	}
	return nil
}

// orderFiles returns the files in canonical pairing order: disc, track
// number, then name.
func orderFiles(files []sourceFile) []sourceFile {
	ordered := make([]sourceFile, len(files))
	copy(ordered, files)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].tags, ordered[j].tags
		if a.DiscNumber != b.DiscNumber {
			return a.DiscNumber < b.DiscNumber
		}
		if a.TrackNumber != b.TrackNumber {
			return a.TrackNumber < b.TrackNumber
		}
		return ordered[i].base < ordered[j].base
	})
	return ordered
}

func cloneOverrides(overrides map[int]int) map[int]int {
	if overrides == nil {
		return nil
	}
	out := make(map[int]int, len(overrides))
	for fileIndex, trackIndex := range overrides {
		out[fileIndex] = trackIndex
	}
	return out
}

// pairFiles assigns files to release tracks. Overrides (1-based file
// index to 1-based track index) are applied first and may steal tracks
// from the greedy pass; the rest match by disc/track number, then title
// similarity. A number match must still agree on title: releases in a
// group often drop or add tracks, so trusting numbers alone labels a
// whole album one position off. Unpaired files are reported, never an
// error.
func pairFiles(ordered []sourceFile, release *mb.Release, overrides map[int]int) (map[int]int, []int, error) {
	tracks := release.FlattenedTracks()
	pairing := map[int]int{}
	for fileIndex, trackIndex := range overrides {
		if fileIndex < 1 || fileIndex > len(ordered) {
			return nil, nil, fmt.Errorf("remap file index %d out of range 1..%d", fileIndex, len(ordered))
		}
		if trackIndex < 1 || trackIndex > len(tracks) {
			return nil, nil, fmt.Errorf("remap track index %d out of range 1..%d", trackIndex, len(tracks))
		}
		if prev, ok := pairing[fileIndex]; ok && prev != trackIndex {
			return nil, nil, fmt.Errorf("remap assigns file %d to both track %d and %d", fileIndex, prev, trackIndex)
		}
		pairing[fileIndex] = trackIndex
	}
	claimed := map[int]bool{}
	for _, trackIndex := range pairing {
		if claimed[trackIndex] {
			return nil, nil, fmt.Errorf("remap assigns track %d to more than one file", trackIndex)
		}
		claimed[trackIndex] = true
	}

	mediumOf := mediumPositions(release)
	used := make([]bool, len(tracks))
	for _, trackIndex := range pairing {
		used[trackIndex-1] = true
	}

	unpaired := []int{}
	for i, file := range ordered {
		fileIndex := i + 1
		if _, forced := pairing[fileIndex]; forced {
			continue
		}
		fileTitle := firstNonEmpty(file.tags.Title, match.TitleFromFilename(file.base))
		index := -1
		if file.tags.DiscNumber != 0 && file.tags.TrackNumber != 0 {
			for j, track := range tracks {
				if !used[j] && mediumAt(mediumOf, j) == file.tags.DiscNumber && track.Position == file.tags.TrackNumber {
					// numbers align even when a release in the
					// group dropped a track, so a number match
					// is only trusted when the title agrees or
					// carries no signal at all
					if sim := match.Similarity(fileTitle, track.Title); sim >= match.PairTitleSim || !match.ComparableTitles(fileTitle, track.Title) {
						index = j
					}
					break
				}
			}
		}
		if index < 0 {
			best, bestSim := -1, 0.0
			for j, track := range tracks {
				if used[j] {
					continue
				}
				if sim := match.Similarity(fileTitle, track.Title); sim > bestSim {
					best, bestSim = j, sim
				}
			}
			if bestSim >= match.FileTitleSim {
				index = best
			}
		}
		if index < 0 {
			unpaired = append(unpaired, fileIndex)
			continue
		}
		used[index] = true
		pairing[fileIndex] = index + 1
	}
	return pairing, unpaired, nil
}

// filesPair reports whether the directory's files would pair cleanly
// onto the release, without staging or copying anything.
func filesPair(files []sourceFile, release *mb.Release) bool {
	_, unpaired, err := pairFiles(orderFiles(files), release, nil)
	return err == nil && len(unpaired) == 0
}

// RetagResult reports one album's retag outcome.
type RetagResult struct {
	AlbumID string   `json:"album_id"`
	Notes   []string `json:"notes,omitempty"`
	Error   string   `json:"error,omitempty"`
}

func (m *Manager) Retag(albumID, policyName string) RetagResult {
	m.mu.Lock()
	defer m.mu.Unlock()

	root := m.index.Root()
	result := RetagResult{AlbumID: albumID}

	cfg, err := policy.Ensure(root)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	pol, err := cfg.Policy(policyName)
	if err != nil {
		result.Error = err.Error()
		return result
	}

	dir := filepath.Join(root, albumID)
	sc, err := sidecar.Load(dir)
	if err != nil {
		result.Error = fmt.Sprintf("load sidecar: %v", err)
		return result
	}

	stage := filepath.Join(root, ".staging", fmt.Sprintf("retag-%d-%s", time.Now().UnixNano(), safe.Name(sc.Album, "album")))
	if err := os.MkdirAll(stage, 0o755); err != nil {
		result.Error = fmt.Sprintf("create staging dir: %v", err)
		return result
	}
	defer os.RemoveAll(stage)

	for _, track := range sc.Tracks {
		if err := copyFile(filepath.Join(dir, track.File), filepath.Join(stage, track.File)); err != nil {
			result.Error = err.Error()
			return result
		}
	}
	for _, entry := range []string{"cover.jpg", "cover.png"} {
		if _, err := os.Stat(filepath.Join(dir, entry)); err == nil {
			if err := copyFile(filepath.Join(dir, entry), filepath.Join(stage, entry)); err != nil {
				result.Error = err.Error()
				return result
			}
		}
	}

	discTotal := 0
	perDisc := map[int]int{}
	for _, track := range sc.Tracks {
		if track.Disc > discTotal {
			discTotal = track.Disc
		}
		perDisc[track.Disc]++
	}

	notes := []string{}
	used := map[string]bool{}
	for _, track := range sc.Tracks {
		used[track.File] = true
	}
	files := make([]string, 0, len(sc.Tracks))
	payloads := make([]map[string][]string, 0, len(sc.Tracks))
	for i := range sc.Tracks {
		track := &sc.Tracks[i]
		trackTotal := len(sc.Tracks)
		if discTotal > 1 {
			trackTotal = perDisc[track.Disc]
		}
		payload := payloadForTrack(sc, track, pol, trackTotal, discTotal)

		planned, err := policy.PlanFilename(pol, track.Disc, track.Track, track.Title, filepath.Ext(track.File), discTotal)
		if err != nil {
			result.Error = fmt.Sprintf("plan filename for %s: %v", track.File, err)
			return result
		}
		if planned != track.File && used[planned] {
			notes = append(notes, fmt.Sprintf("kept original name %s (planned name taken)", track.File))
			planned = track.File
		}
		if planned != track.File {
			if err := os.Rename(filepath.Join(stage, track.File), filepath.Join(stage, planned)); err != nil {
				result.Error = fmt.Sprintf("rename %s: %v", track.File, err)
				return result
			}
			track.File = planned
		}
		used[planned] = true

		path := filepath.Join(stage, track.File)
		if err := taglib.WriteTags(path, payload, taglib.Clear); err != nil {
			result.Error = fmt.Sprintf("write tags %s: %v", track.File, err)
			return result
		}
		track.Tags = payload
		files = append(files, track.File)
		payloads = append(payloads, payload)
	}

	sc.TagState = &sidecar.TagState{
		Policy:    pol.Name,
		Applied:   time.Now().UTC(),
		StateHash: policy.HashTracks(files, payloads),
	}
	if err := sidecar.Save(stage, sc); err != nil {
		result.Error = fmt.Sprintf("save sidecar: %v", err)
		return result
	}

	if err := trash(root, dir); err != nil {
		result.Error = fmt.Sprintf("trash old album: %v", err)
		return result
	}
	if err := os.Rename(stage, dir); err != nil {
		if rerr := restoreFromTrash(root, dir); rerr != nil {
			result.Error = fmt.Sprintf("publish %s: %v (restore also failed: %v)", dir, err, rerr)
			return result
		}
		result.Error = fmt.Sprintf("publish %s: %v", dir, err)
		return result
	}
	if err := m.index.RescanDir(albumID); err != nil {
		result.Error = fmt.Sprintf("rescan: %v", err)
		return result
	}
	result.Notes = notes
	return result
}

// RetagAll retags every sidecar-backed album and skips pending ones.
func (m *Manager) RetagAll(policyName string) []RetagResult {
	results := []RetagResult{}
	for _, album := range m.index.Albums(library.Query{}) {
		if album.Pending {
			results = append(results, RetagResult{AlbumID: album.ID, Error: "pending import, skipped"})
			continue
		}
		results = append(results, m.Retag(album.ID, policyName))
	}
	return results
}

func trackFromRelease(file sourceFile, releaseTrack mb.ReleaseTrack, disc int) sidecar.Track {
	credit := mb.CreditName(releaseTrack.ArtistCredit)
	if credit == "" {
		credit = firstNonEmpty(file.tags.Artists...)
	}
	return sidecar.Track{
		File:           file.base,
		Title:          releaseTrack.Title,
		Track:          releaseTrack.Position,
		Disc:           disc,
		LengthSeconds:  trackLength(releaseTrack, file),
		Artist:         credit,
		ArtistSort:     mb.SortName(releaseTrack.ArtistCredit),
		Artists:        firstNonEmptyList(mb.CreditList(releaseTrack.ArtistCredit), trackArtistsFromTags(file)),
		RecordingID:    releaseTrack.Recording.ID,
		ReleaseTrackID: releaseTrack.ID,
	}
}

func firstNonEmptyList(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func mediumPositions(release *mb.Release) []int {
	positions := []int{}
	media := make([]mb.ReleaseMedia, len(release.Media))
	copy(media, release.Media)
	sort.Slice(media, func(i, j int) bool { return media[i].Position < media[j].Position })
	for _, medium := range media {
		for i := 0; i < len(medium.Tracks); i++ {
			positions = append(positions, medium.Position)
		}
	}
	return positions
}

func mediumAt(positions []int, index int) int {
	if index < 0 || index >= len(positions) {
		return 0
	}
	return positions[index]
}

func trackLength(track mb.ReleaseTrack, file sourceFile) float64 {
	if track.Length > 0 {
		return float64(track.Length) / 1000
	}
	return file.tags.LengthSeconds
}

func trash(root, target string) error {
	trashDir := filepath.Join(root, ".trash")
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		return fmt.Errorf("create trash dir: %w", err)
	}
	dest := filepath.Join(trashDir, fmt.Sprintf("%d-%s", time.Now().UnixNano(), filepath.Base(target)))
	if err := os.Rename(target, dest); err != nil {
		return fmt.Errorf("move %s to trash: %w", target, err)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func newToken() (string, error) {
	bytes := make([]byte, 8)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

func distinctOr(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func modalGenre(files []sourceFile) string {
	return modalValue(files, func(t tags.Tags) string {
		for _, genre := range t.Genres {
			if strings.TrimSpace(genre) != "" {
				return strings.TrimSpace(genre)
			}
		}
		return ""
	})
}

func trackArtistsFromTags(file sourceFile) []string {
	if len(file.tags.Artists) > 0 {
		return file.tags.Artists
	}
	if len(file.tags.AlbumArtists) > 0 {
		return file.tags.AlbumArtists
	}
	return nil
}
