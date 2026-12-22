package importer

import (
	"strings"

	"golang.org/x/text/unicode/norm"

	"doppel.moe/katydid/internal/mb"
)

type filingKind string

const (
	filingArtist        filingKind = "artist"
	filingCollaboration filingKind = "collaboration"
	filingMultiple      filingKind = "multiple_artists"
	filingVarious       filingKind = "various_artists"
)

type filingArtistRef struct {
	ID   string
	Name string
}

type filingPlan struct {
	Kind    filingKind
	Artist  filingArtistRef
	Aliases []filingArtistRef
	Reason  string
}

const variousArtistsID = "89ad4ac3-39f7-470e-963a-56509c546377"

func planFiling(release *mb.Release, fallbackArtist string) filingPlan {
	if release == nil {
		return filingPlan{
			Kind:   filingArtist,
			Artist: filingArtistRef{Name: fallbackArtist},
			Reason: "no-album-credit",
		}
	}

	albumCredits := usableFilingAlbumCredits(release.ArtistCredit)
	if len(albumCredits) == 0 {
		return filingPlan{
			Kind:   filingArtist,
			Artist: filingArtistRef{Name: fallbackArtist},
			Reason: "no-album-credit",
		}
	}

	va := isVariousArtistsRelease(release)
	if len(albumCredits) == 1 && !va {
		_, union, _ := analyzeFilingTracks(release)
		return filingPlan{
			Kind:   filingArtist,
			Artist: enrichFilingArtist(albumCredits[0].artist, union),
			Reason: "album-single",
		}
	}

	if len(albumCredits) > 1 && !albumCredits[0].various && hasFeatureJoin(albumCredits) {
		common, union, _ := analyzeFilingTracks(release)
		canonical := enrichFilingArtist(albumCredits[0].artist, union)
		return filingPlan{
			Kind:    filingArtist,
			Artist:  canonical,
			Aliases: aliasesWithout(common, canonical),
			Reason:  "album-feat",
		}
	}

	common, union, analyzed := analyzeFilingTracks(release)
	switch len(common) {
	case 0:
		kind := filingMultiple
		if va {
			kind = filingVarious
		}
		reason := "no-common"
		if analyzed == 0 {
			reason = "no-tracks"
		}
		return filingPlan{Kind: kind, Reason: reason}
	case 1:
		return filingPlan{
			Kind:   filingArtist,
			Artist: common[0],
			Reason: "track-common",
		}
	default:
		if everyTrackHasAll(union, release) {
			return filingPlan{
				Kind:    filingCollaboration,
				Artist:  collectiveArtist(common),
				Aliases: append([]filingArtistRef(nil), common...),
				Reason:  "track-collaboration",
			}
		}
		kind := filingMultiple
		reason := "track-multiple"
		if va {
			kind = filingVarious
			reason = "track-various"
		}
		return filingPlan{
			Kind:    kind,
			Aliases: append([]filingArtistRef(nil), common...),
			Reason:  reason,
		}
	}
}

type filingAlbumCredit struct {
	artist     filingArtistRef
	joinphrase string
	various    bool
}

func usableFilingAlbumCredits(credits []mb.ArtistCredit) []filingAlbumCredit {
	out := []filingAlbumCredit{}
	for _, credit := range credits {
		artist := filingArtistFromCredit(credit)
		if artist.ID != "" || normalizeFilingText(artist.Name) != "" {
			out = append(out, filingAlbumCredit{
				artist:     artist,
				joinphrase: credit.Joinphrase,
				various:    isVariousArtistsCredit(credit),
			})
		}
	}
	return out
}

func filingArtistFromCredit(credit mb.ArtistCredit) filingArtistRef {
	id := strings.TrimSpace(credit.Artist.ID)
	name := credit.Artist.Name
	if strings.TrimSpace(name) == "" {
		name = credit.Name
	}
	return filingArtistRef{ID: id, Name: strings.TrimSpace(name)}
}

func normalizeFilingText(value string) string {
	value = norm.NFKC.String(value)
	value = strings.ToLower(strings.TrimSpace(value))
	return strings.Join(strings.Fields(value), " ")
}

func isFeatureJoinphrase(value string) bool {
	switch normalizeFilingText(value) {
	case "feat", "feat.", "ft", "ft.", "featuring":
		return true
	default:
		return false
	}
}

func hasFeatureJoin(credits []filingAlbumCredit) bool {
	for i := 0; i < len(credits)-1; i++ {
		if isFeatureJoinphrase(credits[i].joinphrase) {
			return true
		}
	}
	return false
}

func isVariousArtistsRelease(release *mb.Release) bool {
	for _, credit := range release.ArtistCredit {
		if isVariousArtistsCredit(credit) {
			return true
		}
	}
	return false
}

func isVariousArtistsCredit(credit mb.ArtistCredit) bool {
	id := strings.TrimSpace(credit.Artist.ID)
	if id != "" {
		return strings.EqualFold(id, variousArtistsID)
	}
	if isVariousArtistsName(credit.Artist.Name) {
		return true
	}
	return isVariousArtistsName(credit.Name)
}

func isVariousArtistsName(name string) bool {
	return normalizeFilingText(name) == "various artists"
}

func analyzeFilingTracks(release *mb.Release) (common, union []filingArtistRef, analyzed int) {
	trackSets := [][]filingArtistRef{}
	for _, track := range release.FlattenedTracks() {
		candidates := trackFilingCandidates(track)
		if len(candidates) == 0 {
			continue
		}
		analyzed++
		trackSets = append(trackSets, candidates)
		for _, candidate := range candidates {
			union = appendUniqueFilingArtist(union, candidate)
		}
	}

	if analyzed == 0 {
		return nil, nil, 0
	}

	for _, artist := range union {
		inAll := true
		for _, trackSet := range trackSets {
			if !containsFilingArtist(trackSet, artist) {
				inAll = false
				break
			}
		}
		if inAll {
			common = append(common, artist)
		}
	}
	return common, union, analyzed
}

func trackFilingCandidates(track mb.ReleaseTrack) []filingArtistRef {
	candidates := []filingArtistRef{}
	for _, credit := range track.ArtistCredit {
		if isVariousArtistsCredit(credit) {
			continue
		}
		artist := filingArtistFromCredit(credit)
		if artist.ID == "" && normalizeFilingText(artist.Name) == "" {
			continue
		}
		candidates = appendUniqueFilingArtist(candidates, artist)
	}
	return candidates
}

func everyTrackHasAll(union []filingArtistRef, release *mb.Release) bool {
	if len(union) == 0 {
		return false
	}
	found := false
	for _, track := range release.FlattenedTracks() {
		candidates := trackFilingCandidates(track)
		if len(candidates) == 0 {
			continue
		}
		found = true
		for _, artist := range union {
			if !containsFilingArtist(candidates, artist) {
				return false
			}
		}
	}
	return found
}

func appendUniqueFilingArtist(list []filingArtistRef, artist filingArtistRef) []filingArtistRef {
	for i := range list {
		if sameFilingArtist(list[i], artist) {
			if list[i].ID == "" && artist.ID != "" {
				list[i].ID = artist.ID
			}
			if list[i].Name == "" && artist.Name != "" {
				list[i].Name = artist.Name
			}
			return list
		}
	}
	return append(list, artist)
}

func containsFilingArtist(list []filingArtistRef, artist filingArtistRef) bool {
	for _, candidate := range list {
		if sameFilingArtist(candidate, artist) {
			return true
		}
	}
	return false
}

func sameFilingArtist(a, b filingArtistRef) bool {
	aID := strings.TrimSpace(a.ID)
	bID := strings.TrimSpace(b.ID)
	if aID != "" && bID != "" {
		return strings.EqualFold(aID, bID)
	}
	aName := normalizeFilingText(a.Name)
	bName := normalizeFilingText(b.Name)
	return aName != "" && aName == bName
}

func enrichFilingArtist(base filingArtistRef, candidates []filingArtistRef) filingArtistRef {
	for _, candidate := range candidates {
		if !sameFilingArtist(base, candidate) {
			continue
		}
		if base.ID == "" && candidate.ID != "" {
			base.ID = candidate.ID
		}
		if base.Name == "" && candidate.Name != "" {
			base.Name = candidate.Name
		}
	}
	return base
}

func filingArtistIdentity(artist filingArtistRef) string {
	if id := strings.ToLower(strings.TrimSpace(artist.ID)); id != "" {
		return "id:" + id
	}
	return "name:" + normalizeFilingText(artist.Name)
}

func aliasesWithout(common []filingArtistRef, canonical filingArtistRef) []filingArtistRef {
	var aliases []filingArtistRef
	for _, artist := range common {
		if !sameFilingArtist(artist, canonical) {
			aliases = append(aliases, artist)
		}
	}
	return aliases
}

func collectiveArtist(common []filingArtistRef) filingArtistRef {
	names := make([]string, 0, len(common))
	for _, artist := range common {
		if artist.Name != "" {
			names = append(names, artist.Name)
		}
	}
	return filingArtistRef{Name: strings.Join(names, " & ")}
}
