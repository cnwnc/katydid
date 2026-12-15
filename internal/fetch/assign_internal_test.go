package fetch

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"doppel.moe/katydid/internal/slskd"
)

func TestDedupeSourcesLargeResponse(t *testing.T) {
	files := make([]slskd.File, 0, 302)
	titles := make([]string, 0, 151)
	for n := 1; n <= 150; n++ {
		title := fmt.Sprintf("Title %03d", n)
		titles = append(titles, title)
		files = append(files,
			slskd.File{Filename: fmt.Sprintf(`Album\%02d - %s.flac`, n, title), Size: int64(1000 + n)},
			slskd.File{Filename: fmt.Sprintf(`Album\%02d - %s (copy).flac`, n, title), Size: int64(1000 + n)},
		)
	}
	assigned, _ := assignTracks(files, titles)
	if len(assigned) != 150 {
		t.Fatalf("assigned = %d, want 150", len(assigned))
	}
	seenSlots := map[int]bool{}
	for _, candidate := range assigned {
		if seenSlots[candidate.slot] {
			t.Fatalf("duplicate slot %d", candidate.slot)
		}
		seenSlots[candidate.slot] = true
		if strings.ToLower(filepath.Ext(candidate.file.Filename)) != ".flac" {
			t.Fatalf("assigned file = %s, want flac", candidate.file.Filename)
		}
	}

	bonusTitles := append(append([]string{}, titles...), "Bonus")
	bonusFiles := append(append([]slskd.File{}, files...),
		slskd.File{Filename: `Album\Bonus.flac`, Size: 2000},
		slskd.File{Filename: `Album\01 - Bonus.flac`, Size: 2001},
	)
	bonusAssigned, _ := assignTracks(bonusFiles, bonusTitles)
	if len(bonusAssigned) != len(bonusTitles) {
		t.Fatalf("bonus assigned = %d, want %d", len(bonusAssigned), len(bonusTitles))
	}
	bonusSlots := map[string]int{}
	for _, candidate := range bonusAssigned {
		bonusSlots[candidate.file.Filename] = candidate.slot
	}
	title001Assigned := false
	for _, candidate := range bonusAssigned {
		if candidate.slot == 0 {
			title001Assigned = true
		}
	}
	if !title001Assigned {
		t.Fatal("Title 001 lost its slot to the bonus track")
	}
	_, lowerAssigned := bonusSlots[`Album\Bonus.flac`]
	_, trackedAssigned := bonusSlots[`Album\01 - Bonus.flac`]
	if lowerAssigned == trackedAssigned {
		t.Fatalf("bonus pair assigned lower=%v tracked=%v, want exactly one", lowerAssigned, trackedAssigned)
	}
}

func TestNumericTitlesDoNotMatchByTrackNumber(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\01 - 789.flac`, Size: 100},
		{Filename: `Album\02 - 012.flac`, Size: 101},
	}
	assigned, _ := assignTracks(files, []string{"123", "456"})
	if len(assigned) != 0 {
		t.Fatalf("assigned = %d, want 0 for unrelated numeric titles", len(assigned))
	}
}

func TestDiscTracksDoNotDedupe(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\1-01 - Intro.flac`, Size: 100},
		{Filename: `Album\2-01 - Intro.flac`, Size: 101},
	}
	reps := dedupeSources(analyzeSources(files))
	if len(reps) != 2 {
		t.Fatalf("reps = %d, want 2", len(reps))
	}
	assigned, _ := assignTracks(files, []string{"Intro", "Outro"})
	if len(assigned) != 2 {
		t.Fatalf("assigned = %d, want 2", len(assigned))
	}
	slots := map[int]bool{}
	for _, candidate := range assigned {
		if slots[candidate.slot] {
			t.Fatalf("duplicate slot %d", candidate.slot)
		}
		slots[candidate.slot] = true
	}
}

func TestDiscDirectoriesDoNotDedupe(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\CD1\01 - Intro.flac`, Size: 100},
		{Filename: `Album\CD2\01 - Intro.flac`, Size: 101},
	}
	assigned, _ := assignTracks(files, []string{"Intro", "Intro"})
	if len(assigned) != 2 {
		t.Fatalf("assigned = %d, want 2", len(assigned))
	}
	seenSlots := map[int]bool{}
	names := map[string]bool{}
	for _, candidate := range assigned {
		if seenSlots[candidate.slot] {
			t.Fatalf("duplicate slot %d", candidate.slot)
		}
		seenSlots[candidate.slot] = true
		names[candidate.file.Filename] = true
	}
	if len(seenSlots) != 2 || !names[`Album\CD1\01 - Intro.flac`] || !names[`Album\CD2\01 - Intro.flac`] {
		t.Fatalf("assigned = %+v, want both disc files on unique slots", assigned)
	}
}

func TestTracklessDiscDirectoriesDoNotDedupe(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\CD1\Intro.flac`, Size: 100},
		{Filename: `Album\CD2\Intro.flac`, Size: 101},
	}
	assigned, _ := assignTracks(files, []string{"Intro", "Intro"})
	if len(assigned) != 2 {
		t.Fatalf("assigned = %d, want 2", len(assigned))
	}
	seenSlots := map[int]bool{}
	names := map[string]bool{}
	for _, candidate := range assigned {
		if seenSlots[candidate.slot] {
			t.Fatalf("duplicate slot %d", candidate.slot)
		}
		seenSlots[candidate.slot] = true
		names[candidate.file.Filename] = true
	}
	if len(seenSlots) != 2 || !names[`Album\CD1\Intro.flac`] || !names[`Album\CD2\Intro.flac`] {
		t.Fatalf("assigned = %+v, want both disc files on unique slots", assigned)
	}
}

func TestTracklessNearDuplicatesDedupe(t *testing.T) {
	files := []slskd.File{
		{Filename: strings.Repeat("a", 30) + "X.flac", Size: 100},
		{Filename: strings.Repeat("a", 30) + "Y.flac", Size: 101},
	}
	reps := dedupeSources(analyzeSources(files))
	if len(reps) != 1 {
		t.Fatalf("reps = %d, want 1 representative", len(reps))
	}
	if reps[0].title != strings.Repeat("a", 30)+"Y" {
		t.Fatalf("representative = %q, want the larger near-duplicate", reps[0].title)
	}
}

func TestTracklessMergesWithTrackedSameDisc(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\CD1\Intro.flac`, Size: 100},
		{Filename: `Album\CD1\01 - Intro.flac`, Size: 101},
	}
	if reps := dedupeSources(analyzeSources(files)); len(reps) != 1 {
		t.Fatalf("reps = %d, want 1", len(reps))
	}
}

func TestTracklessNearDuplicateMergesWithTracked(t *testing.T) {
	base := strings.Repeat("a", 30)
	files := []slskd.File{
		{Filename: `Album\CD1\` + base + `X.flac`, Size: 100},
		{Filename: `Album\CD1\01 - ` + base + `Y.flac`, Size: 101},
	}
	if reps := dedupeSources(analyzeSources(files)); len(reps) != 1 {
		t.Fatalf("reps = %d, want 1", len(reps))
	}
}

func TestPathDiscAndFilenameDiscWins(t *testing.T) {
	if got := pathDisc(`Album\CD2\01 - Song.flac`); got != 2 {
		t.Fatalf("pathDisc = %d, want 2", got)
	}
	cands := analyzeSources([]slskd.File{{Filename: `CD2\1-01 - Song.flac`, Size: 100}})
	if len(cands) != 1 {
		t.Fatalf("candidates = %d, want 1", len(cands))
	}
	if cands[0].disc != 1 || cands[0].track != 1 || cands[0].title != "Song" {
		t.Fatalf("candidate = %+v, want filename disc 1 track 1 title Song", cands[0])
	}
}

func TestSameTrackDistinctTitlesStaySeparate(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\01 - Intro.flac`, Size: 100},
		{Filename: `Album\01 - Outro.flac`, Size: 101},
	}
	reps := dedupeSources(analyzeSources(files))
	if len(reps) != 2 {
		t.Fatalf("reps = %d, want 2", len(reps))
	}
	assigned, _ := assignTracks(files, []string{"Intro", "Outro"})
	if len(assigned) != 2 {
		t.Fatalf("assigned = %d, want 2", len(assigned))
	}
	slots := map[int]bool{}
	for _, candidate := range assigned {
		if slots[candidate.slot] {
			t.Fatalf("duplicate slot %d", candidate.slot)
		}
		slots[candidate.slot] = true
	}
}

func TestParseDiscMarker(t *testing.T) {
	cases := []struct {
		component string
		want      int
		marker    bool
	}{
		{"CD1", 1, true},
		{"CD I", 1, true},
		{"Disc One", 1, true},
		{"Disc 2", 2, true},
		{"Disc 1 of 2", 1, true},
		{"DVD 2", 2, true},
		{"CD-A", 1, true},
		{"CD-C", 3, true},
		{"Volume 2", 0, false},
		{"Disc", 0, false},
		{"CD-ROM", 0, false},
		{"CDA", 0, false},
		{"Disca", 0, false},
		{"CDI", 0, false},
		{"DiscX", 0, false},
		{"Discography", 0, false},
		{"Album", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseDiscMarker(tc.component)
		if got != tc.want || ok != tc.marker {
			t.Fatalf("parseDiscMarker(%q) = (%d, %v), want (%d, %v)", tc.component, got, ok, tc.want, tc.marker)
		}
		if isDiscMarker(tc.component) != tc.marker {
			t.Fatalf("isDiscMarker(%q) = %v, want %v", tc.component, !tc.marker, tc.marker)
		}
	}
	if got := pathDisc(`Album\Volume 2\01 - Song.flac`); got != 0 {
		t.Fatalf("pathDisc Volume 2 = %d, want 0", got)
	}
	if got := pathDisc(`Album\Disc One\01 - Song.flac`); got != 1 {
		t.Fatalf("pathDisc Disc One = %d, want 1", got)
	}
	if !isAlbumDiscDir("Volume 1") {
		t.Fatal("Volume 1 should remain an album disc directory")
	}
	if got := albumDirOf(`Artist\Album (Deluxe)\Volume 1\01 - Song.flac`); got != "Album (Deluxe)" {
		t.Fatalf("albumDirOf Volume 1 = %q, want Album (Deluxe)", got)
	}
}

func TestDiscZeroAttachmentIsLocal(t *testing.T) {
	files := []slskd.File{
		{Filename: `CD1\01 - Intro.flac`, Size: 100},
		{Filename: `CD2\01 - Outro.flac`, Size: 101},
		{Filename: `Album\01 - Intro (copy).flac`, Size: 90},
	}
	reps := dedupeSources(analyzeSources(files))
	if len(reps) != 2 {
		t.Fatalf("reps = %d, want 2", len(reps))
	}
	if reps[0].disc != 1 || reps[0].title != "Intro" || reps[1].disc != 2 || reps[1].title != "Outro" {
		t.Fatalf("reps = %+v, want disc 1 Intro and disc 2 Outro", reps)
	}

	base := strings.Repeat("a", 30)
	trackless := []slskd.File{
		{Filename: `CD1\` + base + `X.flac`, Size: 100},
		{Filename: `CD2\` + strings.Repeat("b", 30) + `.flac`, Size: 101},
		{Filename: `Album\` + base + `Y.flac`, Size: 90},
	}
	reps = dedupeSources(analyzeSources(trackless))
	if len(reps) != 2 {
		t.Fatalf("trackless reps = %d, want 2", len(reps))
	}
	if reps[0].disc != 1 || reps[0].title != base+"X" || reps[1].disc != 2 {
		t.Fatalf("trackless reps = %+v, want disc 1 copy merged and disc 2 separate", reps)
	}
}

func TestDiscZeroDoesNotBridgePositiveDiscs(t *testing.T) {
	tracked := []slskd.File{
		{Filename: `CD1\01 - Intro.flac`, Size: 100},
		{Filename: `CD2\01 - Intro.flac`, Size: 101},
		{Filename: `Album\01 - Intro.flac`, Size: 90},
	}
	if reps := dedupeSources(analyzeSources(tracked)); len(reps) != 3 {
		t.Fatalf("tracked reps = %d, want 3", len(reps))
	}
	trackless := []slskd.File{
		{Filename: `CD1\Intro.flac`, Size: 100},
		{Filename: `CD2\Intro.flac`, Size: 101},
		{Filename: `Album\Intro.flac`, Size: 90},
	}
	if reps := dedupeSources(analyzeSources(trackless)); len(reps) != 3 {
		t.Fatalf("trackless reps = %d, want 3", len(reps))
	}
}

func TestTracklessDoesNotCrossDiscs(t *testing.T) {
	crossDisc := []slskd.File{
		{Filename: `CD1\01 - Intro.flac`, Size: 100},
		{Filename: `CD2\Intro.flac`, Size: 101},
	}
	if reps := dedupeSources(analyzeSources(crossDisc)); len(reps) != 2 {
		t.Fatalf("cross-disc reps = %d, want 2", len(reps))
	}

	bridged := []slskd.File{
		{Filename: `CD1\Intro.flac`, Size: 100},
		{Filename: `Album\Intro.flac`, Size: 101},
		{Filename: `CD2\01 - Intro.flac`, Size: 102},
	}
	if reps := dedupeSources(analyzeSources(bridged)); len(reps) != 2 {
		t.Fatalf("bridged reps = %d, want 2", len(reps))
	}

	sameDisc := []slskd.File{
		{Filename: `CD1\Intro.flac`, Size: 100},
		{Filename: `Album\Intro.flac`, Size: 101},
		{Filename: `CD1\01 - Intro.flac`, Size: 102},
	}
	if reps := dedupeSources(analyzeSources(sameDisc)); len(reps) != 1 {
		t.Fatalf("same-disc reps = %d, want 1", len(reps))
	}

	trackedBridge := []slskd.File{
		{Filename: `CD1\Intro.flac`, Size: 100},
		{Filename: `Album\01 - Intro.flac`, Size: 101},
		{Filename: `CD2\01 - Intro.flac`, Size: 102},
	}
	if reps := dedupeSources(analyzeSources(trackedBridge)); len(reps) != 2 {
		t.Fatalf("tracked bridge reps = %d, want 2", len(reps))
	}
}

func TestDiscOffsetsRequireKnownPrefix(t *testing.T) {
	cands := analyzeSources([]slskd.File{
		{Filename: `Album\CD2\01 - Sanban.flac`, Size: 102},
		{Filename: `Album\CD2\02 - Yonban.flac`, Size: 103},
	})
	if _, known := discTrackOffsets(cands, 30); known {
		t.Fatal("disc-2-only offsets reported as known")
	}
	partial := analyzeSources([]slskd.File{
		{Filename: `Album\CD1\01 - Ichiban.flac`, Size: 100},
		{Filename: `Album\CD2\01 - Sanban.flac`, Size: 102},
		{Filename: `Album\CD2\02 - Yonban.flac`, Size: 103},
	})
	if _, known := discTrackOffsets(partial, 4); known {
		t.Fatal("partial-disc offsets reported as known")
	}
}

func TestDedupeRepresentativeKeepsPositiveDisc(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\CD1\01 - Ichiban.flac`, Size: 100},
		{Filename: `Album\CD2\01 - Niban.flac`, Size: 101},
		{Filename: `Album\01 - Niban.flac`, Size: 102},
	}
	reps := dedupeSources(analyzeSources(files))
	for _, rep := range reps {
		if rep.disc == 0 {
			t.Fatalf("disc-0 copy became representative: %+v", rep)
		}
	}
	assigned, _ := assignTracks(files, []string{"一番", "二番"})
	if len(assigned) != 2 {
		t.Fatalf("assigned = %d, want 2", len(assigned))
	}
	for _, candidate := range assigned {
		if candidate.disc == 0 {
			t.Fatalf("assigned candidate lost its disc: %+v", candidate)
		}
	}
}

func TestAssignTracksInfersMultiDiscOffsets(t *testing.T) {
	files := []slskd.File{
		{Filename: `Album\CD1\01 - Ichiban.flac`, Size: 100},
		{Filename: `Album\CD1\02 - Niban.flac`, Size: 101},
		{Filename: `Album\CD2\01 - Sanban.flac`, Size: 102},
		{Filename: `Album\CD2\02 - Yonban.flac`, Size: 103},
	}
	titles := []string{"一番", "二番", "三番", "四番"}
	assigned, coverage := assignTracks(files, titles)
	if len(assigned) != 4 || coverage != 1 {
		t.Fatalf("assigned = %d coverage = %v, want 4 and 1", len(assigned), coverage)
	}
	wantSlots := map[string]int{
		`Album\CD1\01 - Ichiban.flac`: 0,
		`Album\CD1\02 - Niban.flac`:   1,
		`Album\CD2\01 - Sanban.flac`:  2,
		`Album\CD2\02 - Yonban.flac`:  3,
	}
	for _, candidate := range assigned {
		if candidate.slot != wantSlots[candidate.file.Filename] {
			t.Fatalf("file %q slot = %d, want %d", candidate.file.Filename, candidate.slot, wantSlots[candidate.file.Filename])
		}
	}
}
