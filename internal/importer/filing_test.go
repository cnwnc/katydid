package importer

import (
	"fmt"
	"testing"

	"doppel.moe/katydid/internal/mb"
)

const (
	testArtistA = "artist-0000-0000-0000-000000000000-a"
	testArtistB = "artist-0000-0000-0000-000000000000-b"
	testArtistC = "artist-0000-0000-0000-000000000000-c"
	testArtistD = "artist-0000-0000-0000-000000000000-d"
)

func filingCredit(id, name, joinphrase string) mb.ArtistCredit {
	credit := mb.ArtistCredit{Name: name, Joinphrase: joinphrase}
	credit.Artist.ID = id
	credit.Artist.Name = name
	return credit
}

func filingTrack(position int, credits ...mb.ArtistCredit) mb.ReleaseTrack {
	return mb.ReleaseTrack{
		ID:           fmt.Sprintf("trk-%d", position),
		Position:     position,
		Number:       fmt.Sprint(position),
		Title:        fmt.Sprintf("Track %d", position),
		ArtistCredit: credits,
	}
}

func filingRelease(album []mb.ArtistCredit, tracks ...mb.ReleaseTrack) *mb.Release {
	return &mb.Release{
		ID:           "rel-filing",
		Title:        "Filing Test",
		ArtistCredit: album,
		Media: []mb.ReleaseMedia{{
			Position: 1,
			Format:   "CD",
			Tracks:   tracks,
		}},
	}
}

func filingRef(id, name string) filingArtistRef {
	return filingArtistRef{ID: id, Name: name}
}

func assertFilingAliases(t *testing.T, got, want []filingArtistRef) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("aliases: got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("alias[%d]: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestPlanFiling(t *testing.T) {
	vaAlbum := []mb.ArtistCredit{filingCredit(variousArtistsID, "Various Artists", "")}
	vaNameAlbum := []mb.ArtistCredit{filingCredit("", "various artists", "")}

	featureJoinphrases := []string{" feat. ", "FEAT", " feat ", "ft", "FT.", "featuring", "ＦＥＡＴ　"}
	for _, joinphrase := range featureJoinphrases {
		joinphrase := joinphrase
		t.Run("feature joinphrase "+joinphrase, func(t *testing.T) {
			release := filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "supercell", joinphrase),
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
			plan := planFiling(release, "fallback")
			if plan.Kind != filingArtist {
				t.Fatalf("kind: got %q, want %q", plan.Kind, filingArtist)
			}
			if plan.Artist != filingRef(testArtistA, "supercell") {
				t.Fatalf("artist: got %+v", plan.Artist)
			}
			assertFilingAliases(t, plan.Aliases, []filingArtistRef{
				filingRef(testArtistB, "Miku"),
			})
			if plan.Reason != "album-feat" {
				t.Fatalf("reason: got %q", plan.Reason)
			}
		})
	}

	cases := []struct {
		name        string
		release     *mb.Release
		fallback    string
		wantKind    filingKind
		wantArtist  filingArtistRef
		wantAliases []filingArtistRef
		wantReason  string
	}{
		{
			name: "supercell feat Miku both common",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "supercell", " feat. "),
					filingCredit(testArtistB, "Miku", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "supercell", ""),
					filingCredit(testArtistB, "Miku", ""),
				),
			),
			wantKind:    filingArtist,
			wantArtist:  filingRef(testArtistA, "supercell"),
			wantAliases: []filingArtistRef{filingRef(testArtistB, "Miku")},
			wantReason:  "album-feat",
		},
		{
			name: "A feat B where tracks A+B A+C A only has no aliases",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " feat. "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistC, "C", ""),
				),
				filingTrack(3,
					filingCredit(testArtistA, "A", ""),
				),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-feat",
		},
		{
			name: "feature guest absent from an analyzed track gets no alias",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", "feat."),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
				),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-feat",
		},
		{
			name: "feature join overrides all-track-all-artists collaboration",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", "ft"),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistA, "A", ""),
				),
			),
			wantKind:    filingArtist,
			wantArtist:  filingRef(testArtistA, "A"),
			wantAliases: []filingArtistRef{filingRef(testArtistB, "B")},
			wantReason:  "album-feat",
		},
		{
			name: "feature join on final credit is ignored",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", " feat. "),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
			),
			wantKind:    filingCollaboration,
			wantArtist:  filingRef("", "A & B"),
			wantAliases: []filingArtistRef{filingRef(testArtistA, "A"), filingRef(testArtistB, "B")},
			wantReason:  "track-collaboration",
		},
		{
			name: "feature with no credited tracks uses first canonical",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", "feat."),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-feat",
		},
		{
			name: "feature with no media uses first canonical",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", "feat."),
					filingCredit(testArtistB, "B", ""),
				},
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-feat",
		},
		{
			name: "single normal release ignores track-only guest",
			release: filingRelease(
				[]mb.ArtistCredit{filingCredit(testArtistA, "A", "")},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2, filingCredit(testArtistB, "B", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-single",
		},
		{
			name: "ordinary release preserves fallbackArtist",
			release: filingRelease(
				nil,
				filingTrack(1, filingCredit(testArtistA, "A", "")),
			),
			fallback:   "Fallback Artist",
			wantKind:   filingArtist,
			wantArtist: filingRef("", "Fallback Artist"),
			wantReason: "no-album-credit",
		},
		{
			name: "blank album credit preserves fallbackArtist",
			release: filingRelease(
				[]mb.ArtistCredit{{}},
				filingTrack(1, filingCredit(testArtistA, "A", "")),
			),
			fallback:   "Fallback Artist",
			wantKind:   filingArtist,
			wantArtist: filingRef("", "Fallback Artist"),
			wantReason: "no-album-credit",
		},
		{
			name: "album canonical artist name takes precedence over credit name",
			release: func() *mb.Release {
				credit := mb.ArtistCredit{Name: "Credit Name"}
				credit.Artist.ID = testArtistA
				credit.Artist.Name = "Canonical Name"
				return filingRelease([]mb.ArtistCredit{credit})
			}(),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Canonical Name"),
			wantReason: "album-single",
		},
		{
			name: "album credit name used when canonical artist name is empty",
			release: func() *mb.Release {
				credit := mb.ArtistCredit{Name: "Credit Only"}
				credit.Artist.ID = testArtistA
				return filingRelease([]mb.ArtistCredit{credit})
			}(),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Credit Only"),
			wantReason: "album-single",
		},
		{
			name: "A and B equal common become collaboration",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistA, "A", ""),
				),
			),
			wantKind:    filingCollaboration,
			wantArtist:  filingRef("", "A & B"),
			wantAliases: []filingArtistRef{filingRef(testArtistA, "A"), filingRef(testArtistB, "B")},
			wantReason:  "track-collaboration",
		},
		{
			name: "common subset with guests becomes multiple with common aliases",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", " & "),
					filingCredit(testArtistC, "C", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistC, "C", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistD, "D", ""),
				),
				filingTrack(3,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
			),
			wantKind:    filingMultiple,
			wantAliases: []filingArtistRef{filingRef(testArtistA, "A"), filingRef(testArtistB, "B")},
			wantReason:  "track-multiple",
		},
		{
			name: "no common artists becomes multiple",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistC, "C", ""),
				},
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistC, "C", ""),
				),
				filingTrack(3,
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistC, "C", ""),
				),
			),
			wantKind:   filingMultiple,
			wantReason: "no-common",
		},
		{
			name: "multiple album credits with no analyzed tracks becomes multiple",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1),
				filingTrack(2, filingCredit("", "   ", "")),
			),
			wantKind:   filingMultiple,
			wantReason: "no-tracks",
		},
		{
			name: "missing track credits are ignored",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1, filingCredit(testArtistA, "A", "")),
				filingTrack(2),
				filingTrack(3, filingCredit("", "", "")),
				filingTrack(4, filingCredit(testArtistA, "A", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "track-common",
		},
		{
			name: "VA first album credit with feature join skips feature override",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(variousArtistsID, "Various Artists", " feat. "),
					filingCredit(testArtistB, "Guest", ""),
				},
				filingTrack(1, filingCredit(testArtistA, "Band A", "")),
				filingTrack(2, filingCredit(testArtistA, "Band A", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "track-common",
		},
		{
			name: "VA first album credit with later feature join uses track fallback",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(variousArtistsID, "Various Artists", " & "),
					filingCredit(testArtistB, "B", " feat. "),
					filingCredit(testArtistC, "C", ""),
				},
				filingTrack(1),
			),
			wantKind:   filingVarious,
			wantReason: "no-tracks",
		},
		{
			name: "non-VA first album credit feature remains valid with later VA credit",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " feat. "),
					filingCredit(variousArtistsID, "Various Artists", ""),
				},
				filingTrack(1, filingCredit(testArtistA, "A", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "A"),
			wantReason: "album-feat",
		},
		{
			name: "ID-only album credit fills name from named track credit",
			release: func() *mb.Release {
				a := mb.ArtistCredit{}
				a.Artist.ID = testArtistA
				return filingRelease(
					[]mb.ArtistCredit{a},
					filingTrack(1, filingCredit(testArtistA, "Band A", "")),
				)
			}(),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "album-single",
		},
		{
			name: "named album credit fills ID from track credit",
			release: func() *mb.Release {
				a := mb.ArtistCredit{}
				a.Artist.Name = "Band A"
				return filingRelease(
					[]mb.ArtistCredit{a},
					filingTrack(1, filingCredit(testArtistA, "Band A", "")),
				)
			}(),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "album-single",
		},
		{
			name: "single album enrichment uses track union",
			release: func() *mb.Release {
				a := mb.ArtistCredit{}
				a.Artist.ID = testArtistA
				return filingRelease(
					[]mb.ArtistCredit{a},
					filingTrack(1,
						filingCredit(testArtistA, "Band A", ""),
						filingCredit(testArtistB, "Band B", ""),
					),
					filingTrack(2, filingCredit(testArtistB, "Band B", "")),
				)
			}(),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "album-single",
		},
		{
			name: "feature canonical enrichment uses track union and keeps common aliases",
			release: func() *mb.Release {
				a := mb.ArtistCredit{Joinphrase: " feat. "}
				a.Artist.ID = testArtistA
				return filingRelease(
					[]mb.ArtistCredit{a, filingCredit(testArtistB, "Miku", "")},
					filingTrack(1,
						filingCredit(testArtistA, "supercell", ""),
						filingCredit(testArtistB, "Miku", ""),
					),
					filingTrack(2, filingCredit(testArtistB, "Miku", "")),
				)
			}(),
			wantKind:    filingArtist,
			wantArtist:  filingRef(testArtistA, "supercell"),
			wantAliases: []filingArtistRef{filingRef(testArtistB, "Miku")},
			wantReason:  "album-feat",
		},
		{
			name: "VA release with one album credit analyzes sole common artist",
			release: filingRelease(
				vaAlbum,
				filingTrack(1, filingCredit(testArtistA, "Band A", "")),
				filingTrack(2, filingCredit(testArtistA, "Band A", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "track-common",
		},
		{
			name: "VA name fallback detects various artists release",
			release: filingRelease(
				vaNameAlbum,
				filingTrack(1, filingCredit(testArtistA, "Band A", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "track-common",
		},
		{
			name: "VA sentinel is excluded from track candidates",
			release: filingRelease(
				vaAlbum,
				filingTrack(1,
					filingCredit(variousArtistsID, "Various Artists", ""),
					filingCredit(testArtistA, "Band A", ""),
				),
				filingTrack(2,
					filingCredit(variousArtistsID, "Various Artists", ""),
					filingCredit(testArtistA, "Band A", ""),
				),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistA, "Band A"),
			wantReason: "track-common",
		},
		{
			name: "VA collaboration remains collaboration",
			release: filingRelease(
				vaAlbum,
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
			),
			wantKind:    filingCollaboration,
			wantArtist:  filingRef("", "A & B"),
			wantAliases: []filingArtistRef{filingRef(testArtistA, "A"), filingRef(testArtistB, "B")},
			wantReason:  "track-collaboration",
		},
		{
			name: "VA common subset becomes various with common aliases",
			release: filingRelease(
				vaAlbum,
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistC, "C", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistD, "D", ""),
				),
				filingTrack(3,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
			),
			wantKind:    filingVarious,
			wantAliases: []filingArtistRef{filingRef(testArtistA, "A"), filingRef(testArtistB, "B")},
			wantReason:  "track-various",
		},
		{
			name: "VA no common artists becomes various",
			release: filingRelease(
				vaAlbum,
				filingTrack(1,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistC, "C", ""),
				),
				filingTrack(3,
					filingCredit(testArtistB, "B", ""),
					filingCredit(testArtistC, "C", ""),
				),
			),
			wantKind:   filingVarious,
			wantReason: "no-common",
		},
		{
			name: "VA with no analyzed tracks becomes various",
			release: filingRelease(
				vaAlbum,
				filingTrack(1),
			),
			wantKind:   filingVarious,
			wantReason: "no-tracks",
		},
		{
			name: "stable IDs separate artists with equal normalized names",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1, filingCredit(testArtistA, "Same", "")),
				filingTrack(2, filingCredit(testArtistB, "same", "")),
			),
			wantKind:   filingMultiple,
			wantReason: "no-common",
		},
		{
			name: "normalized names fallback when IDs are absent",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit("", "A", " & "),
					filingCredit("", "B", ""),
				},
				filingTrack(1, filingCredit("", "Band A", "")),
				filingTrack(2, filingCredit("", "  band   a  ", "")),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef("", "Band A"),
			wantReason: "track-common",
		},
		{
			name: "aliases follow deterministic first-seen order",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", " & "),
					filingCredit(testArtistC, "C", ""),
				},
				filingTrack(1,
					filingCredit(testArtistC, "C", ""),
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistB, "B", ""),
				),
				filingTrack(2,
					filingCredit(testArtistC, "C", ""),
					filingCredit(testArtistA, "A", ""),
					filingCredit(testArtistD, "D", ""),
				),
			),
			wantKind:    filingMultiple,
			wantAliases: []filingArtistRef{filingRef(testArtistC, "C"), filingRef(testArtistA, "A")},
			wantReason:  "track-multiple",
		},
		{
			name: "track canonical artist name takes precedence over credit name",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1, func() mb.ArtistCredit {
					credit := mb.ArtistCredit{Name: "Credit Display"}
					credit.Artist.ID = testArtistC
					credit.Artist.Name = "Canonical Display"
					return credit
				}()),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistC, "Canonical Display"),
			wantReason: "track-common",
		},
		{
			name: "track credit name used when canonical artist name is empty",
			release: filingRelease(
				[]mb.ArtistCredit{
					filingCredit(testArtistA, "A", " & "),
					filingCredit(testArtistB, "B", ""),
				},
				filingTrack(1, func() mb.ArtistCredit {
					credit := mb.ArtistCredit{Name: "Credit Display"}
					credit.Artist.ID = testArtistC
					return credit
				}()),
			),
			wantKind:   filingArtist,
			wantArtist: filingRef(testArtistC, "Credit Display"),
			wantReason: "track-common",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := planFiling(tc.release, tc.fallback)
			if plan.Kind != tc.wantKind {
				t.Fatalf("kind: got %q, want %q (plan %+v)", plan.Kind, tc.wantKind, plan)
			}
			if plan.Artist != tc.wantArtist {
				t.Fatalf("artist: got %+v, want %+v", plan.Artist, tc.wantArtist)
			}
			assertFilingAliases(t, plan.Aliases, tc.wantAliases)
			if plan.Reason != tc.wantReason {
				t.Fatalf("reason: got %q, want %q", plan.Reason, tc.wantReason)
			}
		})
	}
}

func TestIsVariousArtistsCredit(t *testing.T) {
	tests := []struct {
		name   string
		credit mb.ArtistCredit
		want   bool
	}{
		{
			name: "sentinel ID with unrelated name",
			credit: func() mb.ArtistCredit {
				c := filingCredit(variousArtistsID, "Compilation", "")
				return c
			}(),
			want: true,
		},
		{
			name: "explicit non-VA ID ignores VA artist name",
			credit: func() mb.ArtistCredit {
				c := filingCredit(testArtistA, "Various Artists", "")
				return c
			}(),
			want: false,
		},
		{
			name: "explicit non-VA ID ignores VA credit name",
			credit: func() mb.ArtistCredit {
				c := mb.ArtistCredit{Name: "Various Artists"}
				c.Artist.ID = testArtistA
				return c
			}(),
			want: false,
		},
		{
			name: "normalized fullwidth artist name",
			credit: func() mb.ArtistCredit {
				c := mb.ArtistCredit{}
				c.Artist.Name = "　ＶＡＲＩＯＵＳ　ＡＲＴＩＳＴＳ　"
				return c
			}(),
			want: true,
		},
		{
			name: "normalized credit name fallback",
			credit: func() mb.ArtistCredit {
				c := mb.ArtistCredit{Name: "  various   artists  "}
				return c
			}(),
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVariousArtistsCredit(tt.credit); got != tt.want {
				t.Fatalf("isVariousArtistsCredit = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPlanFilingNilRelease(t *testing.T) {
	plan := planFiling(nil, "Fallback Artist")
	if plan.Kind != filingArtist || plan.Artist.Name != "Fallback Artist" || len(plan.Aliases) != 0 {
		t.Fatalf("plan: got %+v", plan)
	}
}
