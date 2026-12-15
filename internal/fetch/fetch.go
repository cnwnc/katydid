// Package fetch drives slskd downloads into katydid imports.
package fetch

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"doppel.moe/katydid/internal/api"
	"doppel.moe/katydid/internal/importer"
	"doppel.moe/katydid/internal/library"
	"doppel.moe/katydid/internal/match"
	"doppel.moe/katydid/internal/slskd"
)

const schema = 1

const (
	StateQueued       = "queued"
	StateNeedsRelease = "needs_release"
	StateSearching    = "searching"
	StateDownloading  = "downloading"
	StateNeedsPick    = "needs_decision"
	StateImported     = "imported"
	StateSkipped      = "skipped"
	StateFailed       = "failed"
)

var audioExtensions = map[string]bool{
	".flac": true, ".mp3": true, ".m4a": true, ".ogg": true,
	".opus": true, ".wav": true, ".wma": true, ".aiff": true, ".aif": true,
}

// staleAfter bounds how long a want may sit in searching or downloading
// without observable progress before the orchestrator fails it.
const staleAfter = 6 * time.Hour

type Want struct {
	ID          string   `json:"id"`
	Artist      string   `json:"artist"`
	Album       string   `json:"album"`
	Year        int      `json:"year,omitempty"`
	MBID        string   `json:"mbid,omitempty"`
	TrackCount  int      `json:"track_count,omitempty"`
	TrackTitles []string `json:"track_titles,omitempty"`
	GroupID     string   `json:"group_id,omitempty"`
	// ReleaseArtist and ReleaseTitle are the musicbrainz names once
	// resolved; Artist and Album stay as typed, since soulseek folders
	// often match the typed (romanized) spelling better
	ReleaseArtist string    `json:"release_artist,omitempty"`
	ReleaseTitle  string    `json:"release_title,omitempty"`
	ReleaseID     string    `json:"release_id,omitempty"`
	State         string    `json:"state"`
	Error         string    `json:"error,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	SearchAttempt int       `json:"search_attempt,omitempty"`
	SearchQuery   string    `json:"search_query,omitempty"`
	SearchSince   time.Time `json:"search_since,omitempty"`

	Candidates []match.Candidate `json:"candidates,omitempty"`
	SearchID   string            `json:"search_id,omitempty"`
	Peer       string            `json:"peer,omitempty"`
	RemoteDir  string            `json:"remote_dir,omitempty"`
	Enqueued   []slskd.File      `json:"enqueued,omitempty"`
	// Paths binds each enqueued remote file to its local location once
	// the transfer is seen finished; StagingDir is the assembled handoff
	// directory (symlinks) katyd imports from.
	Paths         map[string]string `json:"paths,omitempty"`
	StagingDir    string            `json:"staging_dir,omitempty"`
	Downloaded    int               `json:"downloaded,omitempty"`
	DecisionToken string            `json:"decision_token,omitempty"`
	ExcludedPeers []string          `json:"excluded_peers,omitempty"`
	// Owners maps each enqueued remote file to the peer it is fetched
	// from: single-host wants carry one owner for everything, pooled
	// wants split the album across peers. Slots maps each file to its
	// track index so failover can re-source one slot without re-picking
	// the album. Attempts and Excluded track failures per file, so a
	// dead (file, peer) pair hands that one slot to another peer.
	Owners    map[string]string `json:"owners,omitempty"`
	Slots     map[string]int    `json:"slots,omitempty"`
	Excluded  map[string]string `json:"excluded,omitempty"`
	BindSince time.Time         `json:"bind_since,omitempty"`
	AlbumID   string            `json:"album_id,omitempty"`
	Attempts  map[string]int    `json:"attempts,omitempty"`
	Notes     []string          `json:"notes,omitempty"`
	// Per-peer stall tracking: PeerSince anchors each owner's first
	// enqueue, PeerProgress is the last tick that showed movement (a
	// transfer leaving Queued, or the reported queue position
	// dropping), PeerPlace remembers the best position seen so a
	// stalled front of the queue is distinguishable from a moving one.
	PeerSince    map[string]time.Time `json:"peer_since,omitempty"`
	PeerProgress map[string]time.Time `json:"peer_progress,omitempty"`
	PeerPlace    map[string]int64     `json:"peer_place,omitempty"`
	// PeerBytes is the last observed byte total per owner: movement
	// means the total grew, never a merely non-Queued transfer row.
	PeerBytes map[string]int64 `json:"peer_bytes,omitempty"`
	// SlotDead records, per track slot, every owner that burned out
	// its attempts there. Re-sources skip those pairs entirely, so a
	// slot cannot ping-pong between the same peer and file forever.
	SlotDead map[int][]string `json:"slot_dead,omitempty"`
	// Abandoned collects every (file, peer) pair this want gave up on
	// or dropped: no slot owns the name anymore, but complete or
	// partial copies may still sit in the downloads tree, so purge
	// sweeps them by name.
	Abandoned []slskd.File `json:"abandoned,omitempty"`
}

// Version is the git revision the flake builds stamp in via ldflags;
// "dev" in tests and go run.
var Version = "dev"

// Katyd is the slice of the katyd client the orchestrator needs.
type Katyd interface {
	Resolve(artist, album string, year int, mbid string) (api.ResolveResponse, error)
	ResolveGroup(group string) (api.ResolveResponse, error)
	Import(req importer.Request) (importer.Result, error)
	Albums(query library.Query) (api.AlbumsResponse, error)
	Decide(token string, in importer.DecideInput) (importer.Result, error)
	RecordedResult(request string) (importer.Result, bool)
}

// Slskd is the slice of the slskd client the orchestrator needs.
type Slskd interface {
	CreateSearch(ctx context.Context, req slskd.SearchRequest) (*slskd.Search, error)
	Search(ctx context.Context, id string, includeResponses bool) (*slskd.Search, error)
	DeleteSearch(ctx context.Context, id string) error
	EnqueueDownloads(ctx context.Context, username string, files []slskd.File) error
	RemoveDownload(ctx context.Context, username, id string, remove bool) error
	Downloads(ctx context.Context) ([]slskd.UserResponse, error)
}

type Config struct {
	Slskd        Slskd
	Katyd        Katyd
	DownloadsDir string
	// BindRetry bounds how long a want waits for downloaded files to
	// turn up on disk before failing; zero means staleAfter.
	BindRetry time.Duration
	// ExpireNeedsDecision and ExpireTerminal bound how long parked
	// decisions and finished wants (and their downloads) linger; zero
	// means the package defaults.
	ExpireNeedsDecision time.Duration
	ExpireTerminal      time.Duration
	// BlacklistAfter is how many drops put a peer on the in-memory
	// blacklist, skipping it in every future pick; zero means 2.
	BlacklistAfter int
	// StallAfter is how long an owner may show zero progress before
	// its unbound files fail over to another peer; zero means the
	// package default.
	StallAfter time.Duration
}

// Store persists wants as a single atomically written JSON document; the
// queue is small and wants change together, so one file keeps consistency
// trivial. It is truth, not a cache.
type Store struct {
	path string
	mu   sync.Mutex
	Want struct {
		Schema int    `json:"schema"`
		Wants  []Want `json:"wants"`
	}
}

func OpenStore(path string) (*Store, error) {
	store := &Store{path: path}
	store.Want.Schema = schema
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, &store.Want); err != nil {
		return nil, fmt.Errorf("parse state %s: %w", path, err)
	}
	if store.Want.Schema != schema {
		return nil, fmt.Errorf("state %s has schema %d, want %d", path, store.Want.Schema, schema)
	}
	return store, nil
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	encoded, err := json.MarshalIndent(s.Want, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	temp := s.path + ".tmp"
	if err := os.WriteFile(temp, encoded, 0o644); err != nil {
		return fmt.Errorf("write state %s: %w", temp, err)
	}
	if err := os.Rename(temp, s.path); err != nil {
		return fmt.Errorf("replace state %s: %w", s.path, err)
	}
	return nil
}

func (s *Store) put(updated Want) {
	for i, want := range s.Want.Wants {
		if want.ID == updated.ID {
			updated.UpdatedAt = time.Now().UTC()
			s.Want.Wants[i] = updated
			return
		}
	}
}

type Orchestrator struct {
	store *Store
	cfg   Config
	mu    sync.Mutex
	// strikes counts whole-peer drops per username. In memory only: a
	// restart gives everyone a clean slate. Guarded by mu.
	strikes map[string]int
}

// defaultBlacklistAfter is the drop count after which a peer is skipped
// in all future picks.
const defaultBlacklistAfter = 2

func New(store *Store, cfg Config) *Orchestrator {
	return &Orchestrator{store: store, cfg: cfg, strikes: map[string]int{}}
}

// blacklistAfter reports the configured drop count for blacklisting.
func (o *Orchestrator) blacklistAfter() int {
	if o.cfg.BlacklistAfter > 0 {
		return o.cfg.BlacklistAfter
	}
	return defaultBlacklistAfter
}

// strike records a whole-peer drop; once a peer accumulates the
// blacklist threshold it is skipped in every future pick across all
// wants. Callers run under mu.
func (o *Orchestrator) strike(peer string) {
	if peer == "" {
		return
	}
	o.strikes[peer]++
	if o.strikes[peer] == o.blacklistAfter() {
		fmt.Fprintf(os.Stderr, "fetchd: peer %s blacklisted after %d drops\n", peer, o.strikes[peer])
	}
}

// forgive clears a peer's strikes: a successful transfer outweighs a
// bad night. Blocked peers never deliver, so they stay listed.
func (o *Orchestrator) forgive(peer string) {
	if peer == "" {
		return
	}
	delete(o.strikes, peer)
}

// blacklisted lists currently blacklisted usernames. Callers run under
// mu.
func (o *Orchestrator) blacklisted() []string {
	out := []string{}
	for peer, count := range o.strikes {
		if count >= o.blacklistAfter() {
			out = append(out, peer)
		}
	}
	sort.Strings(out)
	return out
}

// Spec queues what to fetch: the typed specifier as entered, plus the
// musicbrainz names and a pinned group or release when the caller (the
// bot) already resolved them.
type Spec struct {
	Artist        string
	Album         string
	Year          int
	MBID          string
	GroupID       string
	ReleaseArtist string
	ReleaseTitle  string
}

// Add records a new want. A non-empty GroupID pins the release group and
// skips the group search. Resolution happens on the next tick.
func cloneSlice[T any](in []T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	copy(out, in)
	return out
}

func cloneMap[K comparable, V any](in map[K]V) map[K]V {
	if in == nil {
		return nil
	}
	out := make(map[K]V, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func cloneWant(w Want) Want {
	out := w
	out.TrackTitles = cloneSlice(w.TrackTitles)
	if w.Candidates != nil {
		out.Candidates = make([]match.Candidate, len(w.Candidates))
		for i, candidate := range w.Candidates {
			out.Candidates[i] = candidate
			out.Candidates[i].TrackTitles = cloneSlice(candidate.TrackTitles)
			out.Candidates[i].Formats = cloneSlice(candidate.Formats)
		}
	}
	out.Enqueued = cloneSlice(w.Enqueued)
	out.Abandoned = cloneSlice(w.Abandoned)
	out.ExcludedPeers = cloneSlice(w.ExcludedPeers)
	out.Notes = cloneSlice(w.Notes)
	out.Paths = cloneMap(w.Paths)
	out.Owners = cloneMap(w.Owners)
	out.Excluded = cloneMap(w.Excluded)
	out.Slots = cloneMap(w.Slots)
	out.Attempts = cloneMap(w.Attempts)
	out.PeerSince = cloneMap(w.PeerSince)
	out.PeerProgress = cloneMap(w.PeerProgress)
	out.PeerPlace = cloneMap(w.PeerPlace)
	out.PeerBytes = cloneMap(w.PeerBytes)
	if w.SlotDead != nil {
		out.SlotDead = make(map[int][]string, len(w.SlotDead))
		for slot, peers := range w.SlotDead {
			out.SlotDead[slot] = cloneSlice(peers)
		}
	}
	return out
}

func (o *Orchestrator) snapshotLocked() []Want {
	out := make([]Want, len(o.store.Want.Wants))
	for i, want := range o.store.Want.Wants {
		out[i] = cloneWant(want)
	}
	return out
}

func (o *Orchestrator) snapshot() []Want {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.snapshotLocked()
}

func (o *Orchestrator) byIDLocked(id string) (Want, bool) {
	for _, want := range o.store.Want.Wants {
		if want.ID == id {
			return cloneWant(want), true
		}
	}
	return Want{}, false
}

func (o *Orchestrator) Add(spec Spec) (Want, error) {
	if spec.Artist == "" || spec.Album == "" {
		return Want{}, errors.New("artist and album are required")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now().UTC()
	want := Want{
		ID:            newID(),
		Artist:        spec.Artist,
		Album:         spec.Album,
		Year:          spec.Year,
		MBID:          spec.MBID,
		GroupID:       spec.GroupID,
		ReleaseArtist: spec.ReleaseArtist,
		ReleaseTitle:  spec.ReleaseTitle,
		ReleaseID:     spec.MBID,
		State:         StateQueued,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	o.store.Want.Wants = append(o.store.Want.Wants, want)
	if err := o.store.Save(); err != nil {
		o.store.Want.Wants = o.store.Want.Wants[:len(o.store.Want.Wants)-1]
		return Want{}, err
	}
	return want, nil
}

// Wants returns all wants, oldest first.
func (o *Orchestrator) Wants() []Want {
	return o.snapshot()
}

// Want returns one want by id.
func (o *Orchestrator) Want(id string) (Want, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.byIDLocked(id)
}

// Decide resolves either a needs_release want (pick into its stored
// candidates) or a needs_decision want (passthrough to katyd).
func (o *Orchestrator) Decide(ctx context.Context, id string, pick int, skip bool) (Want, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	want, ok := o.byIDLocked(id)
	if !ok {
		return Want{}, fmt.Errorf("no want with id %s", id)
	}
	switch want.State {
	case StateNeedsRelease:
		if skip {
			want.State = StateSkipped
			o.store.put(want)
			return want, o.store.Save()
		}
		if pick < 1 || pick > len(want.Candidates) {
			return Want{}, fmt.Errorf("pick %d out of range 1..%d", pick, len(want.Candidates))
		}
		// the picked candidate is a release group; resolve it to its
		// oldest release before searching
		want.GroupID = want.Candidates[pick-1].ReleaseID
		want.Candidates = nil
		if err := o.applyGroupRelease(ctx, &want); err != nil {
			want.State = StateFailed
			want.Error = err.Error()
		}
		o.store.put(want)
		if err := o.store.Save(); err != nil {
			return Want{}, err
		}
		return want, nil
	case StateNeedsPick:
		result, err := o.cfg.Katyd.Decide(want.DecisionToken, importer.DecideInput{Pick: pick, Skip: skip})
		if err != nil {
			return Want{}, err
		}
		return o.absorbResultLocked(want, result)
	default:
		return Want{}, fmt.Errorf("want %s is %s, not awaiting a decision", id, want.State)
	}
}

// Remove deletes a terminal want. Non-terminal wants must be decided first.
func (o *Orchestrator) Remove(id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	want, ok := o.byIDLocked(id)
	if !ok {
		return fmt.Errorf("no want with id %s", id)
	}
	switch want.State {
	case StateImported, StateSkipped, StateFailed:
	default:
		return fmt.Errorf("want %s is %s; only terminal wants can be removed", id, want.State)
	}
	kept := o.store.Want.Wants[:0]
	for _, candidate := range o.store.Want.Wants {
		if candidate.ID != id {
			kept = append(kept, candidate)
			continue
		}
		dropStaging(&candidate)
	}
	o.store.Want.Wants = kept
	return o.store.Save()
}

// Cancel force-fails a want in any active state: the operator decided
// this download will never finish (stalled peer, dead queue). Files
// bound to the want are purged and the want lands in failed, where
// Remove or the reaper cleans it up. Terminal wants are refused; those
// are Remove's business.
func (o *Orchestrator) Cancel(id string) (Want, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	want, ok := o.byIDLocked(id)
	if !ok {
		return Want{}, fmt.Errorf("no want with id %s", id)
	}
	switch want.State {
	case StateImported, StateSkipped, StateFailed:
		return Want{}, fmt.Errorf("want %s is already %s", id, want.State)
	}
	// withWant's error path, inlined: it locks mu, which cancel holds
	o.stopSearch(&want)
	o.purgeDownloads(&want)
	want.State = StateFailed
	want.Error = "cancelled by operator"
	want.Notes = append(want.Notes, "cancelled by operator")
	o.store.put(want)
	if err := o.store.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "fetchd: persist state: %v\n", err)
	}
	updated, ok := o.byIDLocked(id)
	if !ok {
		return Want{}, fmt.Errorf("no want with id %s", id)
	}
	return updated, nil
}

// Tick advances every active want by one step. The daemon calls it on a
// ticker; tests call it directly.
func (o *Orchestrator) Tick(ctx context.Context) {
	for _, want := range o.snapshot() {
		switch want.State {
		case StateQueued:
			o.resolve(ctx, want)
		case StateSearching:
			o.pollSearch(ctx, want)
		case StateDownloading:
			o.pollTransfers(ctx, want)
		case StateNeedsPick:
			o.reconcileDecision(ctx, want)
		case StateNeedsRelease, StateImported, StateSkipped, StateFailed:
		}
	}
	o.reap()
}

// reap times out parked decisions and deletes finished wants together
// with their downloads: on a tmpfs downloads tree the files are ram,
// so nothing may linger.
func (o *Orchestrator) reap() {
	decision, terminal := o.cfg.ExpireNeedsDecision, o.cfg.ExpireTerminal
	if decision == 0 {
		decision = defaultExpireNeedsDecision
	}
	if terminal == 0 {
		terminal = defaultExpireTerminal
	}
	for _, want := range o.snapshot() {
		switch want.State {
		case StateNeedsPick:
			if time.Since(want.UpdatedAt) <= decision {
				continue
			}
			o.withWant(want, func(w *Want) error {
				w.State = StateFailed
				w.Error = fmt.Sprintf("needs a decision, expired after %s (token %s); re-add with /addalbum", decision, want.DecisionToken)
				o.purgeDownloads(w)
				return nil
			})
		case StateImported, StateSkipped, StateFailed:
			if time.Since(want.UpdatedAt) <= terminal {
				continue
			}
			_ = o.Remove(want.ID)
		}
	}
}

const (
	defaultExpireNeedsDecision = 24 * time.Hour
	defaultExpireTerminal      = 2 * time.Hour
)

func (o *Orchestrator) withWant(want Want, mutate func(*Want) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	current, ok := o.byIDLocked(want.ID)
	if !ok {
		return
	}
	if current.State != want.State {
		return
	}
	if err := mutate(&current); err != nil {
		current.State = StateFailed
		current.Error = err.Error()
		o.stopSearch(&current)
		o.purgeDownloads(&current)
	}
	o.store.put(current)
	if err := o.store.Save(); err != nil {
		fmt.Fprintf(os.Stderr, "fetchd: persist state: %v\n", err)
	}
}

func (o *Orchestrator) resolve(ctx context.Context, want Want) {
	if want.MBID == "" && want.GroupID != "" {
		// the group is pinned; the group search is skipped entirely
		o.withWant(want, func(w *Want) error {
			return o.applyGroupRelease(ctx, w)
		})
		return
	}
	response, err := o.cfg.Katyd.Resolve(want.Artist, want.Album, want.Year, want.MBID)
	o.withWant(want, func(w *Want) error {
		if err != nil {
			return fmt.Errorf("resolve: %w", err)
		}
		if len(response.Candidates) == 0 {
			return errors.New("no musicbrainz candidates")
		}
		if want.MBID != "" {
			// an exact release was requested; nothing to disambiguate
			w.GroupID = response.Candidates[0].GroupID
			w.ReleaseArtist, w.ReleaseTitle = response.Candidates[0].Artist, response.Candidates[0].Title
			w.ReleaseID = want.MBID
			w.TrackCount = response.Candidates[0].TrackCount
			w.TrackTitles = response.Candidates[0].TrackTitles
			w.Candidates = nil
			if o.alreadyOwned(w) {
				w.State = StateImported
				return nil
			}
			return o.beginSearch(ctx, w)
		}
		if response.Auto {
			// the top release group is trusted; default to its oldest
			// release (remasters and deluxes want an explicit mbid)
			w.GroupID = response.Candidates[0].ReleaseID
			return o.applyGroupRelease(ctx, w)
		}
		w.Candidates = response.Candidates
		w.State = StateNeedsRelease
		return nil
	})
}

// applyGroupRelease resolves the chosen release group to its oldest
// release and stores its shape for the source picker.
func (o *Orchestrator) applyGroupRelease(ctx context.Context, w *Want) error {
	releases, err := o.cfg.Katyd.ResolveGroup(w.GroupID)
	if err != nil {
		return fmt.Errorf("resolve group: %w", err)
	}
	if len(releases.Candidates) == 0 {
		return fmt.Errorf("release group %s has no releases", w.GroupID)
	}
	w.ReleaseArtist, w.ReleaseTitle = releases.Candidates[0].Artist, releases.Candidates[0].Title
	w.ReleaseID = releases.Candidates[0].ReleaseID
	w.TrackCount = releases.Candidates[0].TrackCount
	w.TrackTitles = releases.Candidates[0].TrackTitles
	w.Candidates = nil
	if o.alreadyOwned(w) {
		w.State = StateImported
		return nil
	}
	return o.beginSearch(ctx, w)
}

// alreadyOwned short-circuits a want whose release is already in the
// library: re-downloading the same release id adds nothing. A failed
// library listing fails open and fetches as usual. The share link is
// still minted by the bot, which looks the album up by release id in
// navidrome.
func (o *Orchestrator) alreadyOwned(w *Want) bool {
	if w.ReleaseID == "" {
		return false
	}
	albums, err := o.cfg.Katyd.Albums(library.Query{})
	if err != nil {
		return false
	}
	for _, album := range albums.Albums {
		if !strings.EqualFold(album.Meta.ReleaseID, w.ReleaseID) {
			continue
		}
		w.AlbumID = album.ID
		w.Notes = append(w.Notes, "already in the library as "+album.ID+"; nothing downloaded")
		return true
	}
	return false
}

func searchQueries(w *Want) []string {
	raw := []string{w.Artist + " " + w.Album}
	if w.ReleaseArtist != "" || w.ReleaseTitle != "" {
		raw = append(raw, w.ReleaseArtist+" "+w.ReleaseTitle)
	}
	if w.ReleaseTitle != "" {
		raw = append(raw, w.ReleaseTitle)
		if w.ReleaseArtist == "" {
			raw = append(raw, w.Artist+" "+w.ReleaseTitle)
		}
	}
	queries := []string{}
	seen := map[string]bool{}
	for _, candidate := range raw {
		query := strings.Join(strings.Fields(candidate), " ")
		if query == "" {
			continue
		}
		key := strings.ToLower(query)
		if seen[key] {
			continue
		}
		seen[key] = true
		queries = append(queries, query)
	}
	return queries
}

func (o *Orchestrator) beginSearch(ctx context.Context, want *Want) error {
	queries := searchQueries(want)
	if len(queries) == 0 {
		return errors.New("no search query")
	}
	attempt := want.SearchAttempt
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(queries) {
		attempt = len(queries) - 1
	}
	query := queries[attempt]
	want.SearchQuery = query
	want.SearchSince = time.Now().UTC()
	search, err := o.cfg.Slskd.CreateSearch(ctx, slskd.SearchRequest{
		SearchText: query,
		FileLimit:  500,
	})
	if err != nil {
		return fmt.Errorf("create search: %w", err)
	}
	want.SearchID = search.ID
	want.State = StateSearching
	return nil
}

func (o *Orchestrator) retrySearch(ctx context.Context, w *Want) (bool, error) {
	queries := searchQueries(w)
	if len(w.Enqueued) > 0 || w.SearchAttempt+1 >= len(queries) {
		return false, nil
	}
	o.stopSearch(w)
	w.SearchAttempt++
	w.Notes = append(w.Notes, fmt.Sprintf("no usable sources, retrying search as %q", queries[w.SearchAttempt]))
	err := o.beginSearch(ctx, w)
	return true, err
}

func (o *Orchestrator) pollSearch(ctx context.Context, want Want) {
	search, err := o.cfg.Slskd.Search(ctx, want.SearchID, true)
	if err != nil {
		// slskd lost the search (retention, restart); a want with
		// live slots needs a new search to fail over into, not a
		// failure
		o.withWant(want, func(w *Want) error {
			if len(w.Enqueued) == 0 {
				return fmt.Errorf("poll search: %w", err)
			}
			w.SearchID = ""
			return o.beginSearch(ctx, w)
		})
		return
	}
	o.withWant(want, func(w *Want) error {
		if !search.IsComplete {
			since := w.SearchSince
			if since.IsZero() {
				since = w.UpdatedAt
			}
			if time.Since(since) > staleAfter {
				return errors.New("search stale")
			}
			return nil
		}
		var pick pickAssignments
		if len(w.Enqueued) == 0 {
			black := o.blacklisted()
			fresh, err := pickSource(search, w.TrackTitles, w.TrackCount, append(append([]string{}, w.ExcludedPeers...), black...), desiredEdition(w))
			if err != nil && len(black) > 0 {
				// starvation: a blacklisted peer beats a want that
				// can never be fulfilled; retry unfiltered
				fresh, err = pickSource(search, w.TrackTitles, w.TrackCount, nil, desiredEdition(w))
				if err == nil {
					w.Notes = append(w.Notes, "blacklist yielded: only blacklisted peer(s) had files")
				}
			}
			if err != nil {
				if retried, retryErr := o.retrySearch(ctx, w); retried {
					return retryErr
				}
				if len(w.ExcludedPeers) > 0 {
					return fmt.Errorf("no other peer after dropping %s: %w", strings.Join(w.ExcludedPeers, ", "), err)
				}
				return err
			}
			pick = fresh
		} else {
			// failover round: only the slots whose (file, peer) pair died
			// need re-sourcing; everything bound or healthy is untouched
			black := o.blacklisted()
			var err error
			pick, err = failoverPlan(w, search, black)
			if err != nil {
				return err
			}
			// a dead slot with no candidate left can never recover:
			// fail loud instead of dropping the track quietly
			unplanned := func(p pickAssignments) int {
				dead, planned := map[int]bool{}, map[int]bool{}
				for _, file := range w.Enqueued {
					if _, isDead := w.Excluded[file.Filename]; isDead {
						dead[w.Slots[file.Filename]] = true
					}
				}
				for _, idx := range p.slots {
					planned[idx] = true
				}
				missing := 0
				for idx := range dead {
					if !planned[idx] {
						missing++
					}
				}
				return missing
			}
			missing := unplanned(pick)
			if missing > 0 && len(black) > 0 {
				// starvation: a blacklisted peer beats a dead track
				pick, err = failoverPlan(w, search, nil)
				if err != nil {
					return err
				}
				if unplanned(pick) == 0 {
					missing = 0
					w.Notes = append(w.Notes, "blacklist yielded: only blacklisted peer(s) had files")
				}
			}
			if missing > 0 {
				return fmt.Errorf("no source left for %d track(s) after peers failed", missing)
			}
		}
		// grouped per owner: a pool enqueues one batch per peer
		batches := map[string][]slskd.File{}
		for _, file := range pick.plan {
			batches[pick.owners[file.Filename]] = append(batches[pick.owners[file.Filename]], file)
		}
		applied := []slskd.File{}
		for peer, files := range batches {
			if err := o.cfg.Slskd.EnqueueDownloads(ctx, peer, files); err != nil {
				if slskd.ServerDown(err) {
					// slskd lost its own soulseek server link: no peer is
					// at fault, no batch can land, and burning the pool
					// over it fails healthy wants wholesale. Hold the plan
					// and retry when the connection returns
					noteOnce(w, "enqueue paused: slskd server disconnected")
					return nil
				}
				// slskd cannot reach the peer; that is not a dead
				// want: the peer is out of future picks and whatever
				// it carried re-sources next round
				w.ExcludedPeers = append(w.ExcludedPeers, peer)
				o.strike(peer)
				w.Notes = append(w.Notes, fmt.Sprintf("enqueue to %s failed, peer dropped: %v", peer, err))
				continue
			}
			applied = append(applied, files...)
		}
		if len(applied) < len(pick.plan) {
			if len(w.Enqueued) == 0 {
				for _, file := range applied {
					recordAbandoned(w, file.Filename, file.Size)
				}
				o.purgeDownloads(w)
				return nil
			}
			// a failover round keeps its dead files flagged and
			// re-sources them next tick from the remaining peers
			w.State = StateSearching
			return nil
		}
		if len(w.Enqueued) == 0 {
			w.Owners = pick.owners
			w.Slots = pick.slots
			w.Enqueued = pick.plan
		} else {
			// swap dead files for their re-sourced replacements; their
			// stale owner/slot entries go with them
			live := map[string]bool{}
			for _, file := range w.Enqueued {
				if _, dead := w.Excluded[file.Filename]; !dead {
					live[file.Filename] = true
				}
			}
			keptNames := map[string]bool{}
			kept := w.Enqueued[:0]
			for _, file := range w.Enqueued {
				if keptNames[file.Filename] {
					// one name, one slot: duplicate generations from
					// earlier plans go before they wedge the count
					continue
				}
				keptNames[file.Filename] = true
				if live[file.Filename] {
					kept = append(kept, file)
				} else {
					delete(w.Owners, file.Filename)
					delete(w.Slots, file.Filename)
					// the pair history lives on the slot, not the file:
					// stale per-file entries must go with the name they
					// described, or they darken a future same-named copy
					delete(w.Excluded, file.Filename)
					delete(w.Attempts, file.Filename)
				}
			}
			for _, file := range pick.plan {
				if keptNames[file.Filename] {
					continue
				}
				keptNames[file.Filename] = true
				kept = append(kept, file)
				w.Owners[file.Filename] = pick.owners[file.Filename]
				w.Slots[file.Filename] = pick.slots[file.Filename]
			}
			w.Enqueued = kept
		}
		// fresh owners get a stall clock; returning ones keep theirs
		now := time.Now().UTC()
		for _, owner := range w.Owners {
			if _, seen := w.PeerSince[owner]; !seen {
				if w.PeerSince == nil {
					w.PeerSince = map[string]time.Time{}
				}
				if w.PeerProgress == nil {
					w.PeerProgress = map[string]time.Time{}
				}
				w.PeerSince[owner] = now
				w.PeerProgress[owner] = now
			}
		}
		// display peer: the first owner
		w.Peer = ""
		for _, file := range w.Enqueued {
			w.Peer = w.Owners[file.Filename]
			break
		}
		w.RemoteDir = remoteParent(w.Enqueued[0].Filename)
		w.State = StateDownloading
		// pooling is worth one note at plan time only; failover churn
		// already notes each moved file
		if len(w.Enqueued) == len(pick.plan) && len(batches) > 1 {
			w.Notes = append(w.Notes, fmt.Sprintf("pooling %d peers, ~%d tracks each", len(batches), len(pick.plan)/len(batches)))
		}
		return nil
	})
}

// failoverPlan re-sources the want's dead slots from the finished
// search: for each enqueued file marked dead in Excluded, find another
// peer offering the same track index, preferring the peer with the
// lowest projected completion time and refusing lossy substitutes for
// a flac slot.
func failoverPlan(w *Want, search *slskd.Search, blacklisted []string) (pickAssignments, error) {
	type candidate struct {
		peer string
		file slskd.File
		id   sourceCandidate
	}
	// every peer's reported upload speed, with a common fallback (the
	// median of reported speeds) for peers that never report one; peers
	// with no positive reports at all split evenly on a neutral speed
	reported := map[string]int64{}
	reports := []int64{}
	for _, response := range search.Responses {
		reported[response.Username] = response.UploadSpeed
		if response.UploadSpeed > 0 {
			reports = append(reports, response.UploadSpeed)
		}
	}
	fallback := medianSpeed(reports)
	// live load per peer, weighted by file bytes: a peer carrying more
	// pending-download bytes projects slower for the same candidate.
	// Files already bound to local paths are done work, not pending
	// download: they do not count.
	liveLoad := map[string]int64{}
	for _, live := range w.Enqueued {
		if _, bound := w.Paths[live.Filename]; bound {
			continue
		}
		if owner, ok := w.Owners[live.Filename]; ok && !liveFileDead(w, live.Filename) {
			liveLoad[owner] += fileWeight(live)
		}
	}
	// projected completion time of adding one candidate to a lane: bytes
	// over effective speed
	project := func(peer string, file slskd.File) float64 {
		return float64(liveLoad[peer]+fileWeight(file)) / float64(effectiveSpeed(reported[peer], fallback))
	}
	desired := desiredEdition(w)
	perIndex := map[int][]candidate{}
	// a candidate whose exact file already serves this want cannot be
	// a replacement: planning it leaves the live slot double-booked
	// under one name and wedges the staging count check
	liveName := map[string]bool{}
	liveFiles := []slskd.File{}
	for _, file := range w.Enqueued {
		if _, dead := w.Excluded[file.Filename]; !dead {
			liveName[file.Filename] = true
			liveFiles = append(liveFiles, file)
		}
	}
	liveSources := analyzeSources(liveFiles)
	for _, response := range search.Responses {
		excludedPeer := false
		for _, peer := range append(append([]string{}, w.ExcludedPeers...), blacklisted...) {
			if peer == response.Username {
				excludedPeer = true
				break
			}
		}
		if excludedPeer {
			continue
		}
		files := []slskd.File{}
		for _, file := range response.Files {
			if file.IsLocked || !audioExtensions[strings.ToLower(filepath.Ext(remoteName(file.Filename)))] {
				continue
			}
			if fileEdition(file) != desired {
				continue
			}
			files = append(files, file)
		}
		assigned, _ := assignTracks(files, w.TrackTitles)
		for _, c := range assigned {
			perIndex[c.slot] = append(perIndex[c.slot], candidate{peer: response.Username, file: c.file, id: c})
		}
	}
	plan := pickAssignments{owners: map[string]string{}, slots: map[string]int{}}
	for _, file := range w.Enqueued {
		deadPeer, dead := w.Excluded[file.Filename]
		if !dead {
			continue
		}
		index, known := w.Slots[file.Filename]
		if !known {
			return plan, fmt.Errorf("no recorded slot for %s; cannot fail over", remoteName(file.Filename))
		}
		options := []candidate{}
		flac := []candidate{}
		// every peer that ever burned out on this slot is off the
		// table, not just the latest one: without the history a
		// re-source ping-pongs between the same tired pairs
		burned := map[string]bool{}
		for _, peer := range w.SlotDead[index] {
			burned[peer] = true
		}
		burned[deadPeer] = true
		for _, c := range perIndex[index] {
			if burned[c.peer] || liveName[c.file.Filename] {
				continue
			}
			duplicate := false
			for _, live := range liveSources {
				if sameSource(c.id, live) {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			options = append(options, c)
			if strings.EqualFold(filepath.Ext(remoteName(c.file.Filename)), ".flac") {
				flac = append(flac, c)
			}
		}
		// flac slots stay flac: a lossy stand-in breaks the pool purity
		if len(flac) > 0 {
			options = flac
		}
		if len(options) == 0 {
			continue
		}
		// prefer the peer whose projected completion time dips lowest:
		// least live load over effective speed for this candidate;
		// ties keep the smaller peer name
		chosen := options[0]
		bestProjected := project(chosen.peer, chosen.file)
		for _, c := range options[1:] {
			projected := project(c.peer, c.file)
			if projected < bestProjected || (projected == bestProjected && c.peer < chosen.peer) {
				chosen = c
				bestProjected = projected
			}
		}
		if _, dup := plan.owners[chosen.file.Filename]; dup {
			// one file cannot carry two slots in the same plan
			continue
		}
		plan.plan = append(plan.plan, chosen.file)
		plan.owners[chosen.file.Filename] = chosen.peer
		plan.slots[chosen.file.Filename] = index
	}
	if len(plan.plan) == 0 {
		return plan, nil
	}
	sort.Slice(plan.plan, func(i, j int) bool {
		return remoteName(plan.plan[i].Filename) < remoteName(plan.plan[j].Filename)
	})
	return plan, nil
}

// maxDownloadRetries bounds how often a failed transfer is re-enqueued
// before the peer is dropped; maxPeers bounds how many peers a want
// tries before it fails.
const (
	maxDownloadRetries = 3
	maxPeers           = 5
)

// defaultStallAfter is how long a peer may show zero progress before
// its unbound files are handed to another peer.
const defaultStallAfter = 10 * time.Minute

// dropStalledPeers fails over owners that never started anything: an
// owner whose transfers all still sit Queued — or never appeared in
// the list at all (enqueued and then cancelled by hand in the slskd
// UI) — with no reported queue movement for StallAfter is skipped for
// this want's remaining files, struck like any other drop, and the
// want goes back to searching. Files already bound from disk are
// never touched.
func (o *Orchestrator) dropStalledPeers(ctx context.Context, w *Want, byOwner map[string]map[string]slskd.Transfer) error {
	stall := o.cfg.StallAfter
	if stall == 0 {
		stall = defaultStallAfter
	}
	now := time.Now().UTC()
	// every owner still carrying unbound files is a stall candidate,
	// including owners whose transfers vanished from the list entirely
	candidates := map[string]bool{}
	for _, file := range w.Enqueued {
		if _, bound := w.Paths[file.Filename]; bound {
			continue
		}
		owner := w.Owners[file.Filename]
		if owner == "" {
			owner = w.Peer
		}
		if owner != "" {
			candidates[owner] = true
		}
	}
	dropped := []string{}
	for owner := range candidates {
		files := byOwner[owner]
		deadline, known := w.PeerProgress[owner]
		if !known {
			// first sight after enqueue or after an upgrade: start
			// the clock instead of judging with no baseline
			if w.PeerProgress == nil {
				w.PeerProgress = map[string]time.Time{}
			}
			w.PeerProgress[owner] = now
			continue
		}
		// movement is observable progress only: bytes actually flowing
		// or a queue position climbing. A row that merely left the
		// queue (Initializing, Transferring marooned at frozen bytes)
		// is not progress — those rows never time out inside slskd, and
		// counting them as movement resets the stall clock forever
		bytestotal := int64(0)
		moving := false
		for _, transfer := range files {
			bytestotal += transfer.BytesTransferred
			if transfer.PlaceInQueue != nil {
				place := *transfer.PlaceInQueue
				if last, ok := w.PeerPlace[owner]; !ok || place < last {
					if w.PeerPlace == nil {
						w.PeerPlace = map[string]int64{}
					}
					w.PeerPlace[owner] = place
					moving = true
				}
			}
		}
		if w.PeerBytes == nil {
			w.PeerBytes = map[string]int64{}
		}
		if last, ok := w.PeerBytes[owner]; ok && bytestotal > last {
			moving = true
		}
		w.PeerBytes[owner] = bytestotal
		if moving {
			w.PeerProgress[owner] = now
			continue
		}
		if now.Sub(deadline) < stall {
			continue
		}
		count := 0
		if w.Excluded == nil {
			w.Excluded = map[string]string{}
		}
		succeeded := map[string]bool{}
		for _, transfer := range files {
			if slskd.TransferSucceeded(transfer.State) {
				succeeded[transfer.Filename] = true
			}
		}
		for _, file := range w.Enqueued {
			fileOwner := w.Owners[file.Filename]
			if fileOwner == "" {
				fileOwner = w.Peer
			}
			if fileOwner != owner {
				continue
			}
			if _, bound := w.Paths[file.Filename]; bound {
				continue
			}
			if succeeded[file.Filename] {
				continue
			}
			if _, dead := w.Excluded[file.Filename]; dead {
				continue
			}
			w.Excluded[file.Filename] = owner
			count++
		}
		if count == 0 {
			continue
		}
		// the stalled owner's remaining transfers are dead weight: a
		// queued zombie could revive later over a tree purge already
		// swept, so they and their partial data go now
		enqueued := map[string]bool{}
		for _, file := range w.Enqueued {
			enqueued[file.Filename] = true
		}
		for _, transfer := range byOwner[owner] {
			if _, bound := w.Paths[transfer.Filename]; bound {
				continue
			}
			if slskd.TransferSucceeded(transfer.State) && enqueued[transfer.Filename] {
				continue
			}
			o.abandonTransfer(ctx, w, owner, transfer)
		}
		o.strike(owner)
		dropped = append(dropped, fmt.Sprintf("%s (%d file(s) never started in %s)", owner, count, now.Sub(deadline).Round(time.Second)))
	}
	if len(dropped) == 0 {
		return nil
	}
	w.Notes = append(w.Notes, "stalled peer dropped: "+strings.Join(dropped, "; "))
	if burnedPeerCount(w) >= maxPeers {
		missing := len(w.Enqueued) - len(w.Paths)
		return fmt.Errorf("gave up after %d file(s) exhausted their peers; %d track(s) unsourced", len(w.Excluded), missing)
	}
	w.State = StateSearching
	return nil
}

func (o *Orchestrator) pollTransfers(ctx context.Context, want Want) {
	users, err := o.cfg.Slskd.Downloads(ctx)
	o.withWant(want, func(w *Want) error {
		if err != nil {
			return fmt.Errorf("poll transfers: %w", err)
		}
		// transfers are matched per owning peer: in a pool, peer A's
		// copy of a filename has nothing to do with peer B's
		byOwner := map[string]map[string]slskd.Transfer{}
		for _, user := range users {
			for _, directory := range user.Directories {
				for _, transfer := range directory.Files {
					owner := w.Owners[transfer.Filename]
					if owner == "" {
						owner = w.Peer
					}
					if owner != user.Username {
						continue
					}
					if byOwner[owner] == nil {
						byOwner[owner] = map[string]slskd.Transfer{}
					}
					// re-enqueued files appear twice; the newest entry wins
					if existing, ok := byOwner[owner][transfer.Filename]; ok && existing.RequestedAt.After(transfer.RequestedAt.Time) {
						continue
					}
					byOwner[owner][transfer.Filename] = transfer
				}
			}
		}
		failed := []slskd.Transfer{}
		// migration heal: a duplicate enqueued name double-books a slot
		// and wedges the staging count check (old failovers could plan
		// them), and exclusions for names no longer enqueued can never
		// be swapped out — they only darken the maxPeers budget
		{
			enq := map[string]bool{}
			kept := w.Enqueued[:0]
			for _, file := range w.Enqueued {
				if enq[file.Filename] {
					continue
				}
				enq[file.Filename] = true
				kept = append(kept, file)
			}
			w.Enqueued = kept
			for name := range w.Excluded {
				if !enq[name] {
					delete(w.Excluded, name)
				}
			}
		}
		for _, file := range w.Enqueued {
			owner := w.Owners[file.Filename]
			if owner == "" {
				owner = w.Peer
			}
			transfer, visible := byOwner[owner][file.Filename]
			if !visible {
				continue
			}
			switch {
			case slskd.TransferSucceeded(transfer.State):
				delete(w.Attempts, file.Filename)
				// a delivered file outweighs past drops
				o.forgive(owner)
			case slskd.TransferFailed(transfer.State):
				// a file already bound from disk is done, whatever the
				// transfer list still claims about it
				if _, bound := w.Paths[file.Filename]; !bound {
					failed = append(failed, transfer)
				}
			}
		}
		if err := o.dropStalledPeers(ctx, w, byOwner); err != nil {
			return err
		}
		// disk truth first: files on disk bind and import even when
		// slskd's queue is jammed, was cleared, or still reports errors
		if err := o.bindPaths(w); err != nil {
			return err
		}
		w.Downloaded = len(w.Paths)
		if w.StagingDir == "" && len(failed) > 0 {
			// a whole-album refusal with nothing staged is a blocked
			// peer: switch immediately instead of re-asking it
			wholeRefusal := len(w.Paths) == 0 && len(failed) == len(w.Enqueued)
			oneOwner := true
			for _, transfer := range failed {
				owner := w.Owners[transfer.Filename]
				if owner == "" {
					owner = w.Peer
				}
				if owner != w.Owners[failed[0].Filename] && w.Owners[failed[0].Filename] != "" {
					oneOwner = false
					break
				}
			}
			if wholeRefusal && oneOwner {
				summary := failureSummary(failed, len(w.Enqueued))
				return o.switchPeer(ctx, w, summary, failed)
			}
			if w.Attempts == nil {
				w.Attempts = map[string]int{}
			}
			retry := []slskd.File{}
			perFile := []string{}
			for _, transfer := range failed {
				w.Attempts[transfer.Filename]++
				file := slskd.File{Filename: transfer.Filename, Size: transfer.Size}
				if attempts := w.Attempts[transfer.Filename]; attempts > maxDownloadRetries {
					// per-file failover: mark this file off-limits for its
					// owner and record the burned pair on the slot so a
					// re-source can never hand the same track to the same
					// peer again; the rest of the pool is untouched
					owner := w.Owners[transfer.Filename]
					if owner == "" {
						owner = w.Peer
					}
					if w.SlotDead == nil {
						w.SlotDead = map[int][]string{}
					}
					if slot, ok := w.Slots[transfer.Filename]; ok && !containsPeer(w.SlotDead[slot], owner) {
						w.SlotDead[slot] = append(w.SlotDead[slot], owner)
					}
					if w.Excluded == nil {
						w.Excluded = map[string]string{}
					}
					if w.Excluded[transfer.Filename] == "" {
						w.Excluded[transfer.Filename] = owner
						w.Notes = append(w.Notes, fmt.Sprintf("file %s given up on %s: %s", remoteName(transfer.Filename), owner, failureReason(transfer)))
					}
					// the retired pair's transfer and its partial bits go at
					// once: a queued zombie could otherwise revive over a
					// re-swept tree later
					o.abandonTransfer(ctx, w, owner, transfer)
					continue
				}
				retry = append(retry, file)
				perFile = append(perFile, fmt.Sprintf("%s: %s", remoteName(transfer.Filename), failureReason(transfer)))
			}
			if len(retry) > 0 {
				batches := map[string][]slskd.File{}
				for _, file := range retry {
					owner := w.Owners[file.Filename]
					if owner == "" {
						owner = w.Peer
					}
					batches[owner] = append(batches[owner], file)
				}
				// an enqueue error means slskd cannot reach the peer
				// right now, not a dead want: the transfers stay
				// failed, so the next tick retries, and the attempts
				// bound then fails the file over to another peer
				retried, broken := []string{}, []string{}
				for peer, files := range batches {
					if err := o.cfg.Slskd.EnqueueDownloads(ctx, peer, files); err != nil {
						if slskd.ServerDown(err) {
							// our server link, not the peer: hold instead of
							// marking the batch broken
							noteOnce(w, "re-enqueue paused: slskd server disconnected")
							for _, file := range files {
								if w.Attempts[file.Filename] > 0 {
									w.Attempts[file.Filename]--
								}
							}
							continue
						}
						broken = append(broken, fmt.Sprintf("%s: %v", peer, err))
						continue
					}
					retried = append(retried, peer)
				}
				if len(retried) > 0 {
					w.Notes = append(w.Notes, "re-enqueued "+strings.Join(perFile, "; "))
				}
				if len(broken) > 0 {
					w.Notes = append(w.Notes, "re-enqueue failed, will retry: "+strings.Join(broken, "; "))
				}
			}
			if burnedPeerCount(w) >= maxPeers {
				// every slot has burned through its peers
				missing := len(w.Enqueued) - len(w.Paths)
				return fmt.Errorf("gave up after %d file(s) exhausted their peers; %d track(s) unsourced", len(w.Excluded), missing)
			}
			if len(retry) == 0 && len(w.Excluded) > 0 {
				// some slots need a new peer: back to the search for a
				// failover round (bound files are untouched)
				w.State = StateSearching
				return nil
			}
			return nil
		}
		if w.StagingDir == "" {
			// a dead file whose transfer vanished from slskd's view has
			// nothing left to fail next tick: without a nudge the want
			// idles in downloading until the bind window gives up on
			// its healthy files too
			if w.State != StateDownloading {
				// a stall drop or peer switch already moved the want
				// this tick; re-driving it here would double-retire
				// the transfers it just handled
				return nil
			}
			for _, file := range w.Enqueued {
				if _, bound := w.Paths[file.Filename]; bound {
					continue
				}
				if _, dead := w.Excluded[file.Filename]; !dead {
					continue
				}
				owner := w.Owners[file.Filename]
				if owner == "" {
					owner = w.Peer
				}
				recordAbandoned(w, file.Filename, file.Size)
				if transfer, visible := byOwner[owner][file.Filename]; visible && !slskd.TransferSucceeded(transfer.State) {
					o.abandonTransfer(ctx, w, owner, transfer)
				}
				w.State = StateSearching
				return nil
			}
			return nil
		}
		req := importer.Request{
			Dir:     w.StagingDir,
			By:      "fetchd",
			Request: w.ID,
		}
		if w.ReleaseID != "" {
			// the release was resolved and the files were picked against
			// its track list, so import must not re-guess identity from
			// soulseek file tags
			req.MBID = w.ReleaseID
		}
		result, err := o.cfg.Katyd.Import(req)
		if err != nil {
			return fmt.Errorf("import %s: %w", w.StagingDir, err)
		}
		return o.absorbResult(w, result)
	})
}

// switchPeer drops the current peer and goes back to source picking,
// reusing the finished search when slskd still has it. A want with
// staged files never switches: switching re-picks a different peer's
// directory and the staged files are bound to slots already, so the
// want holds instead and keeps retrying the rest on this peer.
func (o *Orchestrator) switchPeer(ctx context.Context, w *Want, reason string, dead []slskd.Transfer) error {
	if len(w.Paths) > 0 {
		w.Notes = append(w.Notes, fmt.Sprintf("peer %s failed but %d file(s) already staged; holding", w.Peer, len(w.Paths)))
		return nil
	}
	// the dropped peer's transfers stop here together with their
	// partial data: a queued zombie could otherwise revive over a
	// tree that the next failed pick already swept
	for _, transfer := range dead {
		owner := w.Owners[transfer.Filename]
		if owner == "" {
			owner = w.Peer
		}
		o.abandonTransfer(ctx, w, owner, transfer)
	}
	dropped := w.Peer
	w.ExcludedPeers = append(w.ExcludedPeers, dropped)
	o.strike(dropped)
	w.Notes = append(w.Notes, fmt.Sprintf("dropped peer %s: %s", dropped, reason))
	o.purgeDownloads(w)
	w.Peer, w.RemoteDir, w.Enqueued, w.Attempts, w.Downloaded = "", "", nil, nil, 0
	w.BindSince = time.Time{}
	if len(w.ExcludedPeers) >= maxPeers {
		return fmt.Errorf("gave up after %d peers, last %s: %s", len(w.ExcludedPeers), dropped, reason)
	}
	if w.SearchID != "" {
		if _, err := o.cfg.Slskd.Search(ctx, w.SearchID, false); err == nil {
			w.State = StateSearching
			return nil
		}
	}
	return o.beginSearch(ctx, w)
}

// liveFileDead reports whether a want's file is marked for failover.
func liveFileDead(w *Want, filename string) bool {
	_, dead := w.Excluded[filename]
	return dead
}

func burnedPeerCount(w *Want) int {
	peers := map[string]bool{}
	for _, peer := range w.Excluded {
		if peer != "" {
			peers[peer] = true
		}
	}
	return len(peers)
}

// containsPeer reports whether the list already records the peer.
func containsPeer(peers []string, peer string) bool {
	for _, existing := range peers {
		if existing == peer {
			return true
		}
	}
	return false
}

// failureReason extracts a transfer's exception, defaulting sensibly.
func failureReason(transfer slskd.Transfer) string {
	if transfer.Exception != nil && *transfer.Exception != "" {
		return *transfer.Exception
	}
	return "unknown reason"
}

// failureSummary condenses failed transfers by reason: "3 of 12 transfers
// failed: File not shared. x3".
func failureSummary(failed []slskd.Transfer, total int) string {
	counts := map[string]int{}
	for _, transfer := range failed {
		reason := "unknown reason"
		if transfer.Exception != nil && *transfer.Exception != "" {
			reason = *transfer.Exception
		}
		counts[reason]++
	}
	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s x%d", reason, counts[reason]))
	}
	return fmt.Sprintf("%d of %d transfers failed: %s", len(failed), total, strings.Join(parts, ", "))
}

// reconcileDecision picks up decisions resolved through another client;
// the kat cli talks to katyd directly, and the outcome is recorded under
// the want id.
func (o *Orchestrator) reconcileDecision(ctx context.Context, want Want) {
	result, found := o.cfg.Katyd.RecordedResult(want.ID)
	if !found {
		return
	}
	o.withWant(want, func(w *Want) error {
		if err := o.absorbResult(w, result); err != nil {
			return err
		}
		w.Notes = append(w.Notes, "decision resolved outside fetchd")
		w.DecisionToken = ""
		return nil
	})
}

// bindPaths resolves the local path of every enqueued file: slots stay
// bound to the specific path they were found at, so a later re-download
// for a different peer cannot mix copies. Ambiguous matches fail loud;
// missing files retry until the bind window closes, since slskd can
// mark a transfer complete a beat before the file is settled.
func (o *Orchestrator) bindPaths(w *Want) error {
	// bindings made before a reboot (tmpfs wipes the tree) dangle;
	// drop them so the slots re-bind or fail by name
	for name, path := range w.Paths {
		if _, err := os.Stat(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "fetchd: stat bound file %s: %v\n", path, err)
				continue
			}
			delete(w.Paths, name)
			w.Notes = append(w.Notes, "downloaded file vanished: "+filepath.Base(path)+"; rebinding")
		}
	}
	missing := []string{}
	ambiguous := []string{}
	found := map[string]string{}
	// one inventory walk: exact binding first, then a loose second
	// pass for names that differ only in unicode trivia
	type diskFile struct {
		name string
		size int64
		path string
	}
	inventory := []diskFile{}
	err := filepath.WalkDir(o.cfg.DownloadsDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			// a not-yet-existing downloads tree holds nothing; that
			// is the normal state before any download lands
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		inventory = append(inventory, diskFile{name: entry.Name(), size: info.Size(), path: path})
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan downloads %s: %w", o.cfg.DownloadsDir, err)
	}
	for _, file := range w.Enqueued {
		name := filepath.Base(remoteName(file.Filename))
		if _, bound := w.Paths[file.Filename]; bound {
			continue
		}
		var matches []string
		for _, disk := range inventory {
			if disk.size == file.Size && strings.EqualFold(disk.name, name) {
				matches = append(matches, disk.path)
			}
		}
		if len(matches) == 0 {
			// peers differ in unicode trivia that renders identically:
			// composed vs decomposed dakuten, fullwidth parens, NBSP.
			// A same-size same-extension file whose folded name is
			// nearly identical is the same download; uniqueness is
			// required so a size collision cannot bind the wrong file
			folded := foldName(name)
			ext := strings.ToLower(filepath.Ext(name))
			for _, disk := range inventory {
				if disk.size != file.Size || !strings.EqualFold(filepath.Ext(disk.name), ext) {
					continue
				}
				if match.Similarity(folded, foldName(disk.name)) >= 0.8 {
					matches = append(matches, disk.path)
				}
			}
			// slskd renames a completed download that collides with an
			// existing file by inserting _<digits> before the
			// extension; identical size makes it the same bytes
			for _, disk := range inventory {
				if disk.size != file.Size || !strings.EqualFold(filepath.Ext(disk.name), ext) {
					continue
				}
				stripped := diskInfix.ReplaceAllString(disk.name, "$1$2")
				if !strings.EqualFold(stripped, name) {
					continue
				}
				dup := false
				for _, existing := range matches {
					if existing == disk.path {
						dup = true
						break
					}
				}
				if !dup {
					matches = append(matches, disk.path)
				}
			}
			if len(matches) > 1 {
				ambiguous = append(ambiguous, fmt.Sprintf("%s found at %s and %s", name, matches[0], matches[1]))
				continue
			}
		}
		switch {
		case len(matches) == 1:
			found[file.Filename] = matches[0]
		case len(matches) > 1:
			ambiguous = append(ambiguous, fmt.Sprintf("%s found at %s and %s", name, matches[0], matches[1]))
		default:
			missing = append(missing, fmt.Sprintf("%s (%d bytes)", name, file.Size))
		}
	}
	if len(ambiguous) > 0 {
		return fmt.Errorf("duplicate downloads, delete the stale copy: %s", strings.Join(ambiguous, "; "))
	}
	// found slots bind immediately and permanently, even while others
	// are still in flight
	if len(found) > 0 {
		if w.Paths == nil {
			w.Paths = map[string]string{}
		}
		for name, path := range found {
			w.Paths[name] = path
		}
	}
	if len(missing) > 0 {
		retry := o.cfg.BindRetry
		if retry == 0 {
			retry = staleAfter
		}
		// the window anchors on the first missing observation: UpdatedAt
		// refreshes every poll and would never let it close
		if w.BindSince.IsZero() {
			w.BindSince = time.Now().UTC()
			return nil
		}
		if time.Since(w.BindSince) > retry {
			return fmt.Errorf("%d of %d downloaded files never turned up on disk after %s: %s", len(missing), len(w.Enqueued), retry, strings.Join(missing, ", "))
		}
		return nil
	}
	w.BindSince = time.Time{}
	if len(w.Paths) < len(w.Enqueued) {
		return nil
	}
	stage, err := stageFiles(w.Paths, w.Enqueued)
	if err != nil {
		return err
	}
	w.StagingDir = stage
	return nil
}

// diskInfix strips slskd's collision rename: name_<digits>.ext was
// completed as name.ext.
var diskInfix = regexp.MustCompile(`^(.*)_[0-9]+(\.[^.]+)$`)

// foldName reduces a filename to its comparable skeleton: fullwidth
// forms to ASCII, NBSP and ideographic space to space, lowercased.
// Composed-vs-decomposed trivia is left for match.Similarity, whose
// normalize applies NFC — a decomposed dakuten composes there, so the
// pair compares identical instead of a mark short.
func foldName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 0xFF01 && r <= 0xFF5E:
			r -= 0xFEE0
		case r == 0x3000 || r == 0x00A0:
			r = ' '
		}
		b.WriteRune(r)
	}
	return strings.ToLower(b.String())
}

// stageFiles assembles the handoff directory: one symlink per bound
// file, katyd follows them when it copies into the library. Basename
// collisions (multi-disc reuses) get a numeric infix like slskd's own.
func stageFiles(paths map[string]string, enqueued []slskd.File) (string, error) {
	stage, err := os.MkdirTemp("", "katydid-fetchd-*")
	if err != nil {
		return "", fmt.Errorf("create staging dir: %w", err)
	}
	used := map[string]bool{}
	for _, file := range enqueued {
		base := filepath.Base(remoteName(file.Filename))
		number := 1
		for used[base] {
			ext := filepath.Ext(base)
			stem := strings.TrimSuffix(base, ext)
			base = fmt.Sprintf("%s.%d%s", stem, number, ext)
			number++
		}
		used[base] = true
		if err := os.Symlink(paths[file.Filename], filepath.Join(stage, base)); err != nil {
			os.RemoveAll(stage)
			return "", fmt.Errorf("stage %s: %w", base, err)
		}
	}
	return stage, nil
}

// dropStaging removes a want's handoff directory once nothing needs it.
func dropStaging(w *Want) {
	if w.StagingDir != "" {
		os.RemoveAll(w.StagingDir)
		w.StagingDir = ""
	}
}

// purgeDownloads deletes the files a finished want downloaded, any
// stray or partial copies it abandoned on the way (renamed
// collisions, vanished transfers, .incomplete remainders), download
// directories it emptied, and its staging dir. Files still referenced
// by an active want survive, and only names this want carried are
// ever matched — never a directory wholesale, because slskd users
// may keep unrelated downloads there.
func (o *Orchestrator) purgeDownloads(w *Want) {
	shared := map[string]bool{}
	claimed := map[string]bool{}
	for _, other := range o.snapshotLocked() {
		if other.ID == w.ID {
			continue
		}
		switch other.State {
		case StateImported, StateSkipped, StateFailed:
		default:
			for _, path := range other.Paths {
				shared[path] = true
			}
			for _, file := range other.Enqueued {
				claimed[foldName(filepath.Base(remoteName(file.Filename)))] = true
			}
		}
	}
	dirs := map[string]bool{}
	for _, path := range w.Paths {
		if shared[path] {
			continue
		}
		if err := os.Remove(path); err == nil {
			dirs[filepath.Dir(path)] = true
		} else if !os.IsNotExist(err) {
			// a purge that cannot delete is how a tmpfs tree fills up
			// unnoticed; it must be loud
			fmt.Fprintf(os.Stderr, "fetchd: purge %s: %v\n", path, err)
		}
	}
	// the sweep: every name this want ever carried — enqueued or
	// abandoned — owns any leftover copy on disk, at any size, since
	// partials do not bind and renamed collisions do not match
	swept, freed := 0, int64(0)
	names := map[string]bool{}
	for _, file := range w.Enqueued {
		names[foldName(filepath.Base(remoteName(file.Filename)))] = true
	}
	for _, file := range w.Abandoned {
		names[foldName(filepath.Base(remoteName(file.Filename)))] = true
	}
	if len(names) > 0 {
		if err := filepath.WalkDir(o.cfg.DownloadsDir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if entry.IsDir() || shared[path] {
				return nil
			}
			base := entry.Name()
			if strings.EqualFold(filepath.Ext(base), ".incomplete") {
				base = strings.TrimSuffix(base, filepath.Ext(base))
			}
			folded := foldName(diskInfix.ReplaceAllString(base, "$1$2"))
			// a partial-stage or renamed copy only differs in unicode
			// trivia: the same loose pass binding uses decides it
			if !names[folded] {
				ext := filepath.Ext(base)
				matched := false
				for name := range names {
					if match.Similarity(name, folded) >= 0.8 && strings.EqualFold(filepath.Ext(name), ext) {
						matched = true
						break
					}
				}
				if !matched {
					return nil
				}
			}
			// a live want still waiting on a same-named file owns it
			if claimed[folded] {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr, "fetchd: sweep %s: %v\n", path, err)
				return nil
			}
			swept++
			freed += info.Size()
			dirs[filepath.Dir(path)] = true
			return nil
		}); err != nil {
			fmt.Fprintf(os.Stderr, "fetchd: sweep %s: %v\n", w.ID, err)
		}
	}
	for dir := range dirs {
		for dir != o.cfg.DownloadsDir && strings.HasPrefix(dir, o.cfg.DownloadsDir) {
			if err := os.Remove(dir); err != nil {
				// a directory holding unrelated or other wants' files is
				// not a leak; anything else must be loud
				if !os.IsNotExist(err) && !errors.Is(err, syscall.ENOTEMPTY) {
					fmt.Fprintf(os.Stderr, "fetchd: purge dir %s: %v\n", dir, err)
				}
				break
			}
			dir = filepath.Dir(dir)
		}
	}
	dropStaging(w)
	w.Paths = nil
	o.abandonLiveTransfers(w)
	w.Abandoned = nil
	if swept > 0 {
		w.Notes = append(w.Notes, fmt.Sprintf("swept %d stray download file(s), %s", swept, humanBytes(freed)))
	}
}

// abandonLiveTransfers removes the want's remaining slskd transfer
// entries together with their partial data: a transfer left queued
// when a want dies can still complete days later, littering a tree
// that purge already swept. Transfers other active wants hold are
// never touched.
func (o *Orchestrator) abandonLiveTransfers(w *Want) {
	if len(w.Enqueued) == 0 && len(w.Abandoned) == 0 {
		return
	}
	names := map[string]bool{}
	for _, file := range w.Enqueued {
		names[file.Filename] = true
	}
	for _, file := range w.Abandoned {
		names[file.Filename] = true
	}
	live := map[string]bool{}
	for _, other := range o.snapshotLocked() {
		if other.ID == w.ID {
			continue
		}
		switch other.State {
		case StateImported, StateSkipped, StateFailed:
		default:
			for filename, owner := range other.Owners {
				live[owner+"\x00"+filename] = true
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	users, err := o.cfg.Slskd.Downloads(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fetchd: abandon transfers %s: %v\n", w.ID, err)
		return
	}
	removed := 0
	for _, user := range users {
		for _, directory := range user.Directories {
			for _, transfer := range directory.Files {
				if !names[transfer.Filename] || live[user.Username+"\x00"+transfer.Filename] {
					continue
				}
				if err := o.cfg.Slskd.RemoveDownload(ctx, user.Username, transfer.ID, true); err == nil {
					removed++
				}
			}
		}
	}
	if removed > 0 {
		w.Notes = append(w.Notes, fmt.Sprintf("dropped %d queued transfer(s)", removed))
	}
}

// abandonTransfer retires a (file, peer) pair: its slskd entry and
// partial data are freed right away, and the name joins the sweep
// set for the terminal purge.
func (o *Orchestrator) abandonTransfer(ctx context.Context, w *Want, owner string, transfer slskd.Transfer) {
	recordAbandoned(w, transfer.Filename, transfer.Size)
	if transfer.ID == "" {
		return
	}
	if err := o.cfg.Slskd.RemoveDownload(ctx, owner, transfer.ID, true); err != nil && !slskd.ServerDown(err) {
		fmt.Fprintf(os.Stderr, "fetchd: abandon transfer %s from %s: %v\n", remoteName(transfer.Filename), owner, err)
	}
}

// recordAbandoned adds a file to the want's sweep set: no slot owns
// the name anymore, so any copy left on disk is a stray.
func recordAbandoned(w *Want, filename string, size int64) {
	for _, file := range w.Abandoned {
		if file.Filename == filename {
			return
		}
	}
	w.Abandoned = append(w.Abandoned, slskd.File{Filename: filename, Size: size})
}

// noteOnce appends a note unless it would repeat the previous one:
// ticking loops (slskd down, enqueue retries) would otherwise bloat
// state a note at a time.
func noteOnce(w *Want, note string) {
	if len(w.Notes) > 0 && w.Notes[len(w.Notes)-1] == note {
		return
	}
	w.Notes = append(w.Notes, note)
}

// humanBytes renders a byte count for notes and the viewer.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// DownloadsBytes sums the downloads tree: on the tmpfs mount it is
// ram the queue is spending, and the viewer surfaces it so leaks are
// visible at a glance.
func (o *Orchestrator) DownloadsBytes() int64 {
	var total int64
	_ = filepath.WalkDir(o.cfg.DownloadsDir, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// albumDirOf handles the album directory of one remote file: the nearest
// directory component, or the parent when that component is a disc
// subdirectory ("CD 1", "Disc 2", ...). A bare filename has no album
// evidence, so it reads as empty.
func albumDirOf(path string) string {
	parts := pathSeparator.Split(path, -1)
	if len(parts) < 2 {
		return ""
	}
	dirs := parts[:len(parts)-1]
	last := dirs[len(dirs)-1]
	if isAlbumDiscDir(last) {
		if len(dirs) == 1 {
			return ""
		}
		return dirs[len(dirs)-2]
	}
	return last
}

var pathSeparator = regexp.MustCompile(`[\\/]`)

// isDiscMarker reports whether a directory component names a disc
// subdirectory of a multi-disc release.
func isDiscMarker(component string) bool {
	_, ok := parseDiscMarker(component)
	return ok
}

// isAlbumDiscDir also recognizes volume directories, which name a disc
// subdirectory for album-directory purposes but do not identify a disc in
// track numbering.
func isAlbumDiscDir(component string) bool {
	trimmed := strings.TrimSpace(component)
	return isDiscMarker(trimmed) || volumeDirRe.MatchString(trimmed)
}

// pathDisc returns the nearest disc number from the parent directories of a
// path, or 0 when no directory component names a disc.
func pathDisc(path string) int {
	parts := pathSeparator.Split(path, -1)
	if len(parts) < 2 {
		return 0
	}
	dirs := parts[:len(parts)-1]
	for i := len(dirs) - 1; i >= 0; i-- {
		component := strings.TrimSpace(dirs[i])
		n, ok := parseDiscMarker(component)
		if ok && n > 0 {
			return n
		}
	}
	return 0
}

var discPrefixRe = regexp.MustCompile(`(?i)^(cd|disc|disk|dvd)s?([\s._-]*)(.+)$`)
var volumeDirRe = regexp.MustCompile(`(?i)^volumes?[\s._-]*\d+$`)
var romanNumeralRe = regexp.MustCompile(`(?i)^M{0,4}(CM|CD|D?C{0,3})(XC|XL|L?X{0,3})(IX|IV|V?I{0,3})$`)

var discNumberWords = map[string]int{
	"one":   1,
	"two":   2,
	"three": 3,
	"four":  4,
	"five":  5,
	"six":   6,
	"seven": 7,
	"eight": 8,
	"nine":  9,
	"ten":   10,
}

// parseDiscMarker extracts a disc number from a directory component such as
// "CD1", "CD I", "Disc One", "Disc 1 of 2", "DVD 2" or "CD-A".
func parseDiscMarker(component string) (int, bool) {
	match := discPrefixRe.FindStringSubmatch(strings.TrimSpace(component))
	if match == nil {
		return 0, false
	}
	separator := match[2]
	rest := strings.ToLower(strings.TrimSpace(match[3]))
	if separator == "" && (rest == "" || rest[0] < '0' || rest[0] > '9') {
		return 0, false
	}
	if idx := strings.Index(rest, " of "); idx >= 0 {
		total := strings.TrimSpace(rest[idx+4:])
		if !allDigits(total) {
			return 0, false
		}
		rest = strings.TrimSpace(rest[:idx])
	}
	if rest == "" {
		return 0, false
	}
	if allDigits(rest) {
		n := 0
		for _, r := range rest {
			n = n*10 + int(r-'0')
		}
		if n > 0 {
			return n, true
		}
		return 0, false
	}
	if n, ok := discNumberWords[rest]; ok {
		return n, true
	}
	if n := parseRomanNumeral(rest); n > 0 && n <= 20 {
		return n, true
	}
	if len(rest) == 1 && rest[0] >= 'a' && rest[0] <= 'd' {
		return int(rest[0]-'a') + 1, true
	}
	return 0, false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func parseRomanNumeral(s string) int {
	upper := strings.ToUpper(s)
	if upper == "" || !romanNumeralRe.MatchString(upper) {
		return 0
	}
	values := map[byte]int{'I': 1, 'V': 5, 'X': 10, 'L': 50, 'C': 100, 'D': 500, 'M': 1000}
	total := 0
	for i := 0; i < len(upper); i++ {
		value := values[upper[i]]
		if i+1 < len(upper) && values[upper[i+1]] > value {
			total -= value
			continue
		}
		total += value
	}
	return total
}

// editionSignature reduces a title or directory to a stable signature over
// the explicit variant markers it contains: live, remaster(ed), deluxe,
// expanded, anniversary and special edition. Unmarked text classifies as
// "original"; years and other free tokens never match.
func editionSignature(text string) string {
	tokens := editionTokens(text)
	found := map[string]bool{}
	hasSpecial := false
	for _, token := range tokens {
		switch {
		case token == "live":
			found["live"] = true
		case strings.HasPrefix(token, "remaster"):
			found["remaster"] = true
		case token == "deluxe":
			found["deluxe"] = true
		case token == "expanded":
			found["expanded"] = true
		case token == "anniversary":
			found["anniversary"] = true
		case token == "special":
			hasSpecial = true
		}
	}
	if hasSpecial {
		found["special edition"] = true
	}
	if len(found) == 0 {
		return "original"
	}
	keys := make([]string, 0, len(found))
	for key := range found {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, "|")
}

func editionTokens(text string) []string {
	var builder strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			builder.WriteRune(r)
			continue
		}
		builder.WriteByte(' ')
	}
	return strings.Fields(builder.String())
}

// fileEdition classifies one remote file's album directory; the artist or
// root path components around it are never inspected.
func fileEdition(file slskd.File) string {
	return editionSignature(albumDirOf(file.Filename))
}

// desiredEdition is the requested release edition: the resolved
// ReleaseTitle, or the typed album as the fallback.
func desiredEdition(w *Want) string {
	if w.ReleaseTitle != "" {
		return editionSignature(w.ReleaseTitle)
	}
	return editionSignature(w.Album)
}

// pickSource chooses the peer directory that best matches the release.
// minCoverage is the fraction of the release track list a peer's files
// must plausibly cover before anything is downloaded; below it the want
// fails instead of pulling partial or tribute junk.
const minCoverage = 0.6

type sourceCandidate struct {
	file  slskd.File
	title string
	track int
	disc  int
	norm  string
	slot  int
	sim   float64
}

func analyzeSources(files []slskd.File) []sourceCandidate {
	cands := make([]sourceCandidate, 0, len(files))
	for _, file := range files {
		title, track, disc := match.ParseFilenameDisc(file.Filename)
		if disc == 0 {
			disc = pathDisc(file.Filename)
		}
		cands = append(cands, sourceCandidate{
			file:  file,
			title: title,
			track: track,
			disc:  disc,
			norm:  match.Normalize(title),
			slot:  -1,
		})
	}
	return cands
}

func copyBaseNorm(c sourceCandidate) string {
	title := strings.TrimSpace(c.title)
	if !strings.HasSuffix(strings.ToLower(title), "(copy)") {
		return c.norm
	}
	return match.Normalize(strings.TrimSpace(title[:len(title)-len("(copy)")]))
}

func sameSource(a, b sourceCandidate) bool {
	if a.norm == "" || b.norm == "" {
		return false
	}
	sameDisc := a.disc == 0 || b.disc == 0 || a.disc == b.disc
	sameTrack := a.track > 0 && a.track == b.track && sameDisc
	sim := match.Similarity(a.title, b.title)
	if sameTrack && sim >= 0.75 {
		return true
	}
	baseA, baseB := copyBaseNorm(a), copyBaseNorm(b)
	sameNorm := a.norm == b.norm || (baseA != "" && baseA == baseB)
	if sameDisc && sameNorm && (a.track == 0 || b.track == 0 || sameTrack) {
		return true
	}
	return sameDisc && sim >= 0.9 && (a.track == 0 || b.track == 0 || sameTrack)
}

func rootHasPositiveDisc(root int, cands []sourceCandidate, find func(int) int) bool {
	for i := range cands {
		if cands[i].disc > 0 && find(i) == root {
			return true
		}
	}
	return false
}

func rootHasTracked(root int, cands []sourceCandidate, find func(int) int) bool {
	for i := range cands {
		if cands[i].track > 0 && find(i) == root {
			return true
		}
	}
	return false
}

func componentDisc(root int, cands []sourceCandidate, find func(int) int) int {
	disc := 0
	for i := range cands {
		if find(i) != root || cands[i].disc <= 0 {
			continue
		}
		if disc != 0 && cands[i].disc != disc {
			return -1
		}
		disc = cands[i].disc
	}
	return disc
}

func compatWithDisc(z, p sourceCandidate, disc int, compat func(a, b sourceCandidate) bool) bool {
	if disc > 0 {
		z.disc = disc
	}
	return compat(z, p)
}

func compatibleComponentDiscs(a, b int, cands []sourceCandidate, find func(int) int) bool {
	da := componentDisc(a, cands, find)
	db := componentDisc(b, cands, find)
	if da < 0 || db < 0 {
		return false
	}
	return da == 0 || db == 0 || da == db
}

// attachDiscLocal unions compatible members of one bucket within each disc,
// then attaches each disc-0 component to a positive-disc component only when
// exactly one positive-disc component is compatible with it.
func attachDiscLocal(idxs []int, cands []sourceCandidate, compat func(a, b sourceCandidate) bool, find func(int) int, union func(a, b int)) {
	if len(idxs) == 0 {
		return
	}
	byDisc := map[int][]int{}
	for _, idx := range idxs {
		disc := cands[idx].disc
		byDisc[disc] = append(byDisc[disc], idx)
	}
	for _, members := range byDisc {
		for i := 0; i < len(members); i++ {
			for j := i + 1; j < len(members); j++ {
				if compat(cands[members[i]], cands[members[j]]) {
					union(members[i], members[j])
				}
			}
		}
	}
	zero := byDisc[0]
	if len(zero) == 0 {
		return
	}
	positiveRoots := map[int][]int{}
	for disc, members := range byDisc {
		if disc <= 0 {
			continue
		}
		for _, idx := range members {
			root := find(idx)
			positiveRoots[root] = append(positiveRoots[root], idx)
		}
	}
	if len(positiveRoots) == 0 {
		return
	}
	zeroGroups := map[int][]int{}
	for _, idx := range zero {
		root := find(idx)
		zeroGroups[root] = append(zeroGroups[root], idx)
	}
	for root, members := range zeroGroups {
		if _, attached := positiveRoots[root]; attached {
			continue
		}
		if rootHasPositiveDisc(root, cands, find) {
			continue
		}
		compatRoots := map[int]int{}
		for _, z := range members {
			for proot, pmembers := range positiveRoots {
				if !compatibleComponentDiscs(root, proot, cands, find) {
					continue
				}
				for _, p := range pmembers {
					if compat(cands[z], cands[p]) {
						compatRoots[proot] = p
						break
					}
				}
			}
		}
		if len(compatRoots) != 1 {
			continue
		}
		for _, p := range compatRoots {
			union(members[0], p)
		}
	}
}

func trigramCounts(s string) map[string]int {
	out := map[string]int{}
	runes := []rune(" " + s + " ")
	if len(runes) < 3 {
		return out
	}
	for i := 0; i+3 <= len(runes); i++ {
		out[string(runes[i:i+3])]++
	}
	return out
}

func trigramDice(a, b string) float64 {
	if a == b {
		return 1
	}
	ca, cb := trigramCounts(a), trigramCounts(b)
	totalA, totalB, shared := 0, 0, 0
	for gram, n := range ca {
		totalA += n
		if m := cb[gram]; m > 0 {
			if n < m {
				shared += n
			} else {
				shared += m
			}
		}
	}
	for _, n := range cb {
		totalB += n
	}
	if totalA+totalB == 0 {
		return 0
	}
	return 2 * float64(shared) / float64(totalA+totalB)
}

func dedupeSources(cands []sourceCandidate) []sourceCandidate {
	parent := make([]int, len(cands))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}

	normBuckets := map[string][]int{}
	for i, c := range cands {
		if c.norm == "" {
			continue
		}
		normBuckets[c.norm] = append(normBuckets[c.norm], i)
	}
	for _, idxs := range normBuckets {
		trackZero := []int{}
		byTrack := map[int][]int{}
		for _, idx := range idxs {
			if cands[idx].track == 0 {
				trackZero = append(trackZero, idx)
				continue
			}
			byTrack[cands[idx].track] = append(byTrack[cands[idx].track], idx)
		}
		attachDiscLocal(trackZero, cands, sameSource, find, union)
		positiveRoots := map[int]bool{}
		for _, members := range byTrack {
			attachDiscLocal(members, cands, sameSource, find, union)
			for _, idx := range members {
				positiveRoots[find(idx)] = true
			}
		}
		for _, z := range trackZero {
			if positiveRoots[find(z)] {
				continue
			}
			disc := componentDisc(find(z), cands, find)
			if disc < 0 {
				continue
			}
			compatRoots := map[int]int{}
			for _, members := range byTrack {
				for _, idx := range members {
					if !compatibleComponentDiscs(find(z), find(idx), cands, find) {
						continue
					}
					if compatWithDisc(cands[z], cands[idx], disc, sameSource) {
						compatRoots[find(idx)] = idx
					}
				}
			}
			if len(compatRoots) == 1 {
				for _, idx := range compatRoots {
					union(z, idx)
				}
			}
		}
	}

	trackBuckets := map[int][]int{}
	for i, c := range cands {
		if c.track > 0 {
			trackBuckets[c.track] = append(trackBuckets[c.track], i)
		}
	}
	for _, idxs := range trackBuckets {
		attachDiscLocal(idxs, cands, sameSource, find, union)
	}

	trackless := []int{}
	tracked := []int{}
	for i, c := range cands {
		if c.track > 0 {
			tracked = append(tracked, i)
			continue
		}
		if c.norm != "" {
			trackless = append(trackless, i)
		}
	}
	tracklessCompat := func(a, b sourceCandidate) bool {
		if sameSource(a, b) {
			return true
		}
		if a.norm == "" || b.norm == "" {
			return false
		}
		return trigramDice(a.norm, b.norm) >= 0.9
	}
	attachDiscLocal(trackless, cands, tracklessCompat, find, union)
	tracklessTrackedCompat := func(a, b sourceCandidate) bool {
		if sameSource(a, b) {
			return true
		}
		if a.disc != 0 && b.disc != 0 && a.disc != b.disc {
			return false
		}
		if a.track > 0 && b.track > 0 {
			return false
		}
		if a.norm == "" || b.norm == "" {
			return false
		}
		return trigramDice(a.norm, b.norm) >= 0.9
	}
	for _, z := range trackless {
		if rootHasTracked(find(z), cands, find) {
			continue
		}
		disc := componentDisc(find(z), cands, find)
		if disc < 0 {
			continue
		}
		compatRoots := map[int]int{}
		for _, idx := range tracked {
			if !compatibleComponentDiscs(find(z), find(idx), cands, find) {
				continue
			}
			if compatWithDisc(cands[z], cands[idx], disc, tracklessTrackedCompat) {
				compatRoots[find(idx)] = idx
			}
		}
		if len(compatRoots) == 1 {
			for _, idx := range compatRoots {
				union(z, idx)
			}
		}
	}

	groups := map[int][]sourceCandidate{}
	for i, c := range cands {
		root := find(i)
		groups[root] = append(groups[root], c)
	}
	preferred := func(a, b sourceCandidate) bool {
		aFlac := strings.EqualFold(filepath.Ext(remoteName(a.file.Filename)), ".flac")
		bFlac := strings.EqualFold(filepath.Ext(remoteName(b.file.Filename)), ".flac")
		if aFlac != bFlac {
			return aFlac
		}
		if (a.track > 0) != (b.track > 0) {
			return a.track > 0
		}
		if (a.disc > 0) != (b.disc > 0) {
			return a.disc > 0
		}
		if a.file.Size != b.file.Size {
			return a.file.Size > b.file.Size
		}
		return a.file.Filename < b.file.Filename
	}
	reps := make([]sourceCandidate, 0, len(groups))
	for _, group := range groups {
		best := group[0]
		for _, c := range group[1:] {
			if preferred(c, best) {
				best = c
			}
		}
		reps = append(reps, best)
	}
	sort.Slice(reps, func(i, j int) bool {
		return reps[i].file.Filename < reps[j].file.Filename
	})
	return reps
}

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

func discTrackOffsets(cands []sourceCandidate, titleCount int) (map[int]int, bool) {
	maxTrack := map[int]int{}
	for _, c := range cands {
		if c.disc <= 0 || c.track <= 0 {
			continue
		}
		if c.track > maxTrack[c.disc] {
			maxTrack[c.disc] = c.track
		}
	}
	if len(maxTrack) == 0 {
		return nil, false
	}
	discs := make([]int, 0, len(maxTrack))
	for disc := range maxTrack {
		discs = append(discs, disc)
	}
	sort.Ints(discs)
	for i := 1; i < len(discs); i++ {
		if discs[i] != discs[i-1]+1 {
			return nil, false
		}
	}
	if discs[0] > 1 {
		// the missing discs could sit before or after the observed
		// ones, so their flattened positions are unknown
		return nil, false
	}
	sum := 0
	for _, disc := range discs {
		sum += maxTrack[disc]
	}
	if sum != titleCount {
		return nil, false
	}
	offset := 0
	offsets := make(map[int]int, len(discs))
	for _, disc := range discs {
		offsets[disc] = offset
		offset += maxTrack[disc]
	}
	return offsets, true
}

func flattenedTrack(c sourceCandidate, offsets map[int]int, known bool) (int, bool) {
	if c.track <= 0 {
		return 0, false
	}
	if !known {
		if c.disc <= 1 {
			return c.track, true
		}
		return 0, false
	}
	if c.disc <= 1 {
		return c.track, true
	}
	offset, ok := offsets[c.disc]
	if !ok {
		return 0, false
	}
	return offset + c.track, true
}

func assignTracks(files []slskd.File, titles []string) ([]sourceCandidate, float64) {
	cands := analyzeSources(files)
	reps := dedupeSources(cands)
	if len(titles) == 0 {
		sort.Slice(reps, func(i, j int) bool {
			return reps[i].file.Filename < reps[j].file.Filename
		})
		for i := range reps {
			reps[i].slot = i
		}
		return reps, 1.0
	}
	offsets, offsetsKnown := discTrackOffsets(cands, len(titles))
	type pair struct {
		rep   int
		title int
		sim   float64
		score float64
	}
	pairs := []pair{}
	for i, rep := range reps {
		flat, hasFlat := flattenedTrack(rep, offsets, offsetsKnown)
		for ti, title := range titles {
			sim := match.Similarity(rep.title, title)
			trackMatch := hasFlat && flat == ti+1
			crossScript := !match.ComparableTitles(rep.title, title) && hasLetter(rep.title) && hasLetter(title)
			allowed := sim >= match.FileTitleSim ||
				(trackMatch && rep.norm != "" && (crossScript || sim >= match.PairTitleSim))
			if !allowed {
				continue
			}
			score := sim
			if trackMatch {
				score += 0.15
				if score > 1 {
					score = 1
				}
			}
			pairs = append(pairs, pair{rep: i, title: ti, sim: sim, score: score})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].score != pairs[j].score {
			return pairs[i].score > pairs[j].score
		}
		if pairs[i].sim != pairs[j].sim {
			return pairs[i].sim > pairs[j].sim
		}
		fi := reps[pairs[i].rep].file.Filename
		fj := reps[pairs[j].rep].file.Filename
		if fi != fj {
			return fi < fj
		}
		return pairs[i].title < pairs[j].title
	})
	usedRep := make([]bool, len(reps))
	usedTitle := make([]bool, len(titles))
	assigned := []sourceCandidate{}
	for _, p := range pairs {
		if usedRep[p.rep] || usedTitle[p.title] {
			continue
		}
		usedRep[p.rep] = true
		usedTitle[p.title] = true
		c := reps[p.rep]
		c.slot = p.title
		c.sim = p.sim
		assigned = append(assigned, c)
	}
	sort.Slice(assigned, func(i, j int) bool {
		if assigned[i].slot != assigned[j].slot {
			return assigned[i].slot < assigned[j].slot
		}
		return assigned[i].file.Filename < assigned[j].file.Filename
	})
	return assigned, float64(len(assigned)) / float64(len(titles))
}

func assignedFiles(assigned []sourceCandidate) []slskd.File {
	files := make([]slskd.File, 0, len(assigned))
	for _, c := range assigned {
		files = append(files, c.file)
	}
	return files
}

func assignedSlots(assigned []sourceCandidate) map[string]int {
	slots := map[string]int{}
	for _, c := range assigned {
		slots[c.file.Filename] = c.slot
	}
	return slots
}

// pickAssignments is the outcome of source picking: the files to
// download, which peer serves each, and each file's track index.
type pickAssignments struct {
	plan   []slskd.File
	owners map[string]string
	slots  map[string]int
}

// maxPoolLanes caps how many peers share one want: more lanes than
// this buy little and lean hard on the network's goodwill.
// minPoolShare rejects pools where a lane would carry fewer than two
// tracks on average: pooling single songs leans on peers for nothing.
const (
	maxPoolLanes = 4
	minPoolShare = 2
)

// offer is one peer's response, scored for source picking.
type offer struct {
	peer        string
	score       float64
	coverage    float64
	files       []slskd.File
	flac        []slskd.File
	slots       map[string]int
	uploadSpeed int64
}

// pickSource chooses the peer whose files best cover the release track
// list (falling back to count heuristics when titles are unknown) and
// returns only the files that plausibly belong to the release. When a
// set of all-flac peers covers the whole album, the files are split
// across them (up to maxPoolLanes) for parallel downloads; lossy
// formats never pool, since mp3 bitrates vary wildly per source while
// flac is flac.
func pickSource(search *slskd.Search, titles []string, trackCount int, excluded []string, desired string) (pickAssignments, error) {
	skip := map[string]bool{}
	for _, peer := range excluded {
		skip[peer] = true
	}
	var offers []offer
	for _, response := range search.Responses {
		if skip[response.Username] {
			continue
		}
		files := []slskd.File{}
		for _, file := range response.Files {
			if file.IsLocked || !audioExtensions[strings.ToLower(filepath.Ext(remoteName(file.Filename)))] {
				continue
			}
			if fileEdition(file) != desired {
				continue
			}
			files = append(files, file)
		}
		if len(files) == 0 {
			continue
		}
		choice := offer{peer: response.Username, uploadSpeed: response.UploadSpeed}
		if len(titles) > 0 {
			assigned, cov := assignTracks(files, titles)
			choice.files = assignedFiles(assigned)
			choice.slots = assignedSlots(assigned)
			choice.coverage = cov
			choice.score = cov
		} else {
			assigned, _ := assignTracks(files, nil)
			choice.files = assignedFiles(assigned)
			choice.slots = assignedSlots(assigned)
			if trackCount > 0 {
				delta := len(choice.files) - trackCount
				if delta < 0 {
					delta = 0 - delta
				}
				choice.coverage = float64(len(choice.files)) / float64(trackCount)
				choice.score = 1.0 - float64(delta)/float64(trackCount)
			} else {
				choice.coverage = 1
				choice.score = 0.5
			}
		}
		for _, file := range choice.files {
			if strings.EqualFold(filepath.Ext(remoteName(file.Filename)), ".flac") {
				choice.flac = append(choice.flac, file)
			}
		}
		if len(choice.files) > 0 {
			choice.score += 0.2 * float64(len(choice.flac)) / float64(len(choice.files))
		}
		if response.HasFreeUploadSlot {
			choice.score += 0.1
		}
		if response.QueueLength < 100 {
			choice.score += 0.05
		}
		offers = append(offers, choice)
	}
	if len(offers) == 0 {
		return pickAssignments{}, errors.New("no usable audio files in any response")
	}
	sort.Slice(offers, func(i, j int) bool {
		if offers[i].score != offers[j].score {
			return offers[i].score > offers[j].score
		}
		return offers[i].peer < offers[j].peer
	})

	if len(titles) > 0 {
		// pooling is the point when flac peers are plentiful: peer
		// upload caps the download, not our link, so splitting the
		// album across lanes moves more bytes per second than any
		// single host could. Lanes are capped, not the complete host:
		// a full host joins like everyone else and carries whatever
		// the projected-time assignment wins, which is more than a
		// lane's share.
		if plan, err := assembleFlacPool(offers, titles); err == nil {
			return plan, nil
		}
	}

	best := offers[0]
	if len(titles) > 0 && best.coverage < minCoverage {
		return pickAssignments{}, fmt.Errorf("best peer %s covers only %d%% of the %d release tracks; nothing downloaded", best.peer, int(best.coverage*100), len(titles))
	}
	sort.Slice(best.files, func(i, j int) bool {
		return remoteName(best.files[i].Filename) < remoteName(best.files[j].Filename)
	})
	owners := map[string]string{}
	for _, file := range best.files {
		owners[file.Filename] = best.peer
	}
	return pickAssignments{plan: best.files, owners: owners, slots: best.slots}, nil
}

// fileWeight gives one file an assignment weight: its size when positive,
// otherwise a safe nonzero weight so a sizeless file still counts a little.
func fileWeight(file slskd.File) int64 {
	if file.Size > 0 {
		return file.Size
	}
	return 1
}

// medianSpeed returns the middle value of a nonempty list of positive
// speeds, or 0 when none were reported.
func medianSpeed(speeds []int64) int64 {
	if len(speeds) == 0 {
		return 0
	}
	sorted := make([]int64, len(speeds))
	copy(sorted, speeds)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// effectiveSpeed resolves a peer's upload speed: the reported value when
// positive, otherwise the common fallback, otherwise a neutral 1 so
// unknown peers split evenly.
func effectiveSpeed(reported, fallback int64) int64 {
	if reported > 0 {
		return reported
	}
	if fallback > 0 {
		return fallback
	}
	return 1
}

// assembleFlacPool splits the album across all-flac sources when no
// single host covers it and their union does: offers are taken
// biggest-flac-first so lanes fill with large contributors, capped at
// maxPoolLanes. Any gap, or a pool whose lanes would average fewer
// than minPoolShare tracks, falls back to single-host picking.
// Work is assigned by projected completion time — bytes over effective
// upload speed — not by track count, so a peer reporting twice another's
// speed carries about twice the bytes.
func assembleFlacPool(offers []offer, titles []string) (pickAssignments, error) {
	if len(offers) < 2 {
		return pickAssignments{}, errors.New("pool needs multiple peers")
	}
	byFlac := make([]offer, len(offers))
	copy(byFlac, offers)
	sort.SliceStable(byFlac, func(i, j int) bool {
		return len(byFlac[i].flac) > len(byFlac[j].flac)
	})
	plan := []slskd.File{}
	owners := map[string]string{}
	slots := map[string]int{}
	// lane count up front: capped by maxPoolLanes and by the min share
	// (a lane poolable at ~minPoolShare tracks each). Lanes are the
	// biggest flac contributors; each track goes to the feasible lane
	// whose projected completion time dips lowest once the file lands
	// there. A complete host joins like every other lane and carries
	// what that assignment wins, which can exceed its share.
	lanes := len(titles) / minPoolShare
	if lanes > maxPoolLanes {
		lanes = maxPoolLanes
	}
	if lanes > len(byFlac) {
		lanes = len(byFlac)
	}
	if lanes < 2 {
		return pickAssignments{}, errors.New("pool too small for a split")
	}
	byFlac = byFlac[:lanes]
	// effective upload speed per lane: the reported value when positive,
	// otherwise the median of the lanes' positive reports (a common
	// fallback), otherwise a neutral 1 so unknown peers split evenly
	speeds := make([]int64, len(byFlac))
	reports := []int64{}
	for _, lane := range byFlac {
		if lane.uploadSpeed > 0 {
			reports = append(reports, lane.uploadSpeed)
		}
	}
	fallback := medianSpeed(reports)
	for i, lane := range byFlac {
		speeds[i] = effectiveSpeed(lane.uploadSpeed, fallback)
	}
	bySlot := make([]map[int]slskd.File, len(byFlac))
	for i, lane := range byFlac {
		assigned, _ := assignTracks(lane.flac, titles)
		laneSlots := map[int]slskd.File{}
		laneSim := map[int]float64{}
		for _, c := range assigned {
			if _, exists := laneSlots[c.slot]; exists && c.sim <= laneSim[c.slot] {
				continue
			}
			laneSlots[c.slot] = c.file
			laneSim[c.slot] = c.sim
		}
		bySlot[i] = laneSlots
	}
	assigned := make([]int64, len(byFlac))
	for idx := range titles {
		pick := -1
		bestProjected := 0.0
		var chosen slskd.File
		for i := range byFlac {
			candidate, ok := bySlot[i][idx]
			if !ok {
				continue
			}
			projected := float64(assigned[i]+fileWeight(candidate)) / float64(speeds[i])
			if pick < 0 || projected < bestProjected {
				pick = i
				bestProjected = projected
				chosen = candidate
			}
		}
		if pick < 0 {
			return pickAssignments{}, fmt.Errorf("no flac peer covers track %d", idx+1)
		}
		plan = append(plan, chosen)
		owners[chosen.Filename] = byFlac[pick].peer
		slots[chosen.Filename] = idx
		assigned[pick] += fileWeight(chosen)
	}
	if len(plan) < len(titles) {
		return pickAssignments{}, fmt.Errorf("flac pool covers %d of %d tracks", len(plan), len(titles))
	}
	lanesUsed := map[string]bool{}
	for _, peer := range owners {
		lanesUsed[peer] = true
	}
	if len(lanesUsed) < 2 {
		return pickAssignments{}, fmt.Errorf("flac pool collapsed to %d lane", len(lanesUsed))
	}
	sort.Slice(plan, func(i, j int) bool {
		return remoteName(plan[i].Filename) < remoteName(plan[j].Filename)
	})
	return pickAssignments{plan: plan, owners: owners, slots: slots}, nil
}

// remoteParent and remoteName handle soulseek backslash paths portably.
func remoteParent(path string) string {
	if index := strings.LastIndexAny(path, `/\`); index >= 0 {
		return path[:index]
	}
	return path
}

func remoteName(path string) string {
	if index := strings.LastIndexAny(path, `/\`); index >= 0 {
		return path[index+1:]
	}
	return path
}

func (o *Orchestrator) absorbResultLocked(want Want, result importer.Result) (Want, error) {
	err := o.absorbResult(&want, result)
	o.store.put(want)
	if saveErr := o.store.Save(); err == nil && saveErr != nil {
		err = saveErr
	}
	return want, err
}

func (o *Orchestrator) absorbResult(want *Want, result importer.Result) error {
	switch result.Status {
	case "imported":
		want.State = StateImported
		want.AlbumID = result.AlbumID
		want.DecisionToken = ""
		o.purgeDownloads(want)
	case "needs_decision":
		if result.Decision == nil {
			return errors.New("katyd returned needs_decision without a token")
		}
		// the staged files must survive until the decision resolves
		want.State = StateNeedsPick
		want.DecisionToken = result.Decision.Token
	case "skipped":
		want.State = StateSkipped
		want.DecisionToken = ""
		o.purgeDownloads(want)
	default:
		return fmt.Errorf("unexpected import status %q", result.Status)
	}
	return nil
}

func (o *Orchestrator) stopSearch(want *Want) {
	if want.SearchID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := o.cfg.Slskd.DeleteSearch(ctx, want.SearchID); err != nil && !slskd.ServerDown(err) {
		fmt.Fprintf(os.Stderr, "fetchd: delete search %s: %v\n", want.SearchID, err)
	}
	want.SearchID = ""
}

func newID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		panic("fetch: rand: " + err.Error())
	}
	return hex.EncodeToString(raw)
}
