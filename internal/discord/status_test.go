package discord

import (
	"fmt"
	"strings"
	"testing"
)

func TestStatusLineQueued(t *testing.T) {
	w := Want{ID: "abc", Artist: "The Beatles", Album: "Abbey Road", State: stateQueued, Notes: []string{"one", "two", "three"}}
	want := "The Beatles - Abbey Road: queued"
	if got := statusLine(w); got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestStatusLineInProgressWithError(t *testing.T) {
	w := Want{ID: "abc", Artist: "A", Album: "B", State: stateDownloading, Error: "peer dropped"}
	want := "A - B: downloading"
	if got := statusLine(w); got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestStatusLineDownloadProgress(t *testing.T) {
	w := Want{Artist: "A", Album: "B", State: stateDownloading, Enqueued: make([]struct{}, 12), Downloaded: 5}
	if got, want := statusLine(w), "A - B: downloading (5/12)"; got != want {
		t.Fatalf("statusLine = %q, want %q", got, want)
	}
}

func TestStatusLinePrefersResolvedNames(t *testing.T) {
	w := Want{Artist: "operation sodastel", Album: "slaney vs sodastel", State: stateSearching}
	if got, want := statusLine(w), "operation sodastel - slaney vs sodastel: searching"; got != want {
		t.Fatalf("before resolve: %q, want %q", got, want)
	}
	w.ReleaseArtist, w.ReleaseTitle = "Operation Sodasteal", "SLANEY VS. SODASTEAL"
	if got, want := statusLine(w), "Operation Sodasteal - SLANEY VS. SODASTEAL: searching"; got != want {
		t.Fatalf("after resolve: %q, want %q", got, want)
	}
}

func TestStatusLineImported(t *testing.T) {
	w := Want{ID: "abc", Artist: "A", Album: "B", State: stateImported, AlbumID: "alb-1"}
	if got := statusLine(w); got != "Imported: A - B" {
		t.Fatalf("line = %q", got)
	}
	w.AlbumID = ""
	if got := statusLine(w); got != "Imported: A - B" {
		t.Fatalf("line = %q", got)
	}
	w.ReleaseArtist, w.ReleaseTitle = "Real Artist", "Real Album"
	if got := statusLine(w); got != "Imported: Real Artist - Real Album" {
		t.Fatalf("line = %q", got)
	}
}

func TestClip(t *testing.T) {
	if got := clip("short", 10); got != "short" {
		t.Fatalf("clip short = %q", got)
	}
	long := strings.Repeat("é", 2500)
	got := clip(long, messageLimit)
	if n := len([]rune(got)); n != messageLimit || !strings.HasSuffix(got, "…") {
		t.Fatalf("clip long: %d runes, suffix ok %v", n, strings.HasSuffix(got, "…"))
	}
}

func TestStatusLineSkipped(t *testing.T) {
	w := Want{ID: "abc", Artist: "A", Album: "B", State: stateSkipped}
	if got := statusLine(w); got != "Skipped A - B." {
		t.Fatalf("line = %q", got)
	}
}

func TestStatusLineFailed(t *testing.T) {
	w := Want{ID: "want-9", Artist: "A", Album: "B", State: stateFailed, Error: "no sources"}
	if got, want := statusLine(w), "Failed: A - B. Retry with /addalbum."; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
	w.Error = ""
	if got, want := statusLine(w), "Failed: A - B. Retry with /addalbum."; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
	w.Error = "fetchd: no usable audio files"
	if got, want := statusLine(w), "Failed: A - B. No sources found. Retry with /addalbum."; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestStatusLineNeedsDecision(t *testing.T) {
	w := Want{ID: "abc", Artist: "A", Album: "B", State: stateNeedsDecision, DecisionToken: "tok-1"}
	if got, want := statusLine(w), "Needs a manual decision. Token: `tok-1`"; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
	w.DecisionToken = ""
	if got, want := statusLine(w), "Needs a manual decision."; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestTerminalState(t *testing.T) {
	for _, state := range []string{stateImported, stateSkipped, stateFailed} {
		if !terminalState(state) {
			t.Fatalf("%q should be terminal", state)
		}
	}
	for _, state := range []string{stateQueued, stateNeedsRelease, stateSearching, stateDownloading, stateNeedsDecision} {
		if terminalState(state) {
			t.Fatalf("%q should not be terminal", state)
		}
	}
}

func TestTimeoutLine(t *testing.T) {
	if got, want := timeoutLine("want-9"), "Still working after 14m. Check /want id:want-9."; got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestListText(t *testing.T) {
	if got := listText(nil); got != "No wants queued." {
		t.Fatalf("line = %q", got)
	}
	got := listText([]Want{
		{ID: "a", State: stateQueued, Artist: "A", Album: "B"},
		{ID: "b", State: stateNeedsRelease, Artist: "E", Album: "F"},
		{ID: "c", State: stateImported, Artist: "C", Album: "D"},
	})
	want := "a queued A - B\nb needs release E - F\nc imported C - D"
	if got != want {
		t.Fatalf("line = %q, want %q", got, want)
	}
}

func TestListTextCaps(t *testing.T) {
	wants := make([]Want, 0, listLineLimit+5)
	for i := 0; i < listLineLimit+5; i++ {
		wants = append(wants, Want{ID: string(rune('a' + i)), State: stateQueued, Artist: "A", Album: "B"})
	}
	got := listText(wants)
	if got := strings.Count(got, "\n"); got != listLineLimit {
		t.Fatalf("line count = %d, want %d", got, listLineLimit)
	}
	if !strings.Contains(got, "and 5 more") {
		t.Fatalf("missing overflow line: %q", strings.Split(got, "\n")[listLineLimit])
	}
}

func TestListTextClipsLabelAndFinalText(t *testing.T) {
	long := strings.Repeat("x", 500)
	one := Want{ID: "id", State: stateQueued, Artist: long, Album: long}
	line := listText([]Want{one})
	label := strings.TrimPrefix(line, "id queued ")
	if n := len([]rune(label)); n > listLabelLimit {
		t.Fatalf("label = %d runes, want <= %d", n, listLabelLimit)
	}
	wants := make([]Want, 0, listLineLimit+5)
	for i := 0; i < listLineLimit+5; i++ {
		wants = append(wants, Want{
			ID:     fmt.Sprintf("want-%d-%s", i, long),
			State:  stateNeedsRelease,
			Artist: long,
			Album:  long,
			Error:  long,
			Notes:  []string{long},
		})
	}
	got := listText(wants)
	if n := len([]rune(got)); n > messageLimit {
		t.Fatalf("listText = %d runes, want <= %d", n, messageLimit)
	}
}

func TestWantText(t *testing.T) {
	w := Want{ID: "want-9", Artist: "A", Album: "B", Year: 1969, State: stateNeedsRelease, AlbumID: "alb-1", Error: "boom", DecisionToken: "tok", Notes: []string{"n1", "n2"}}
	got := wantText(w)
	for _, part := range []string{"A - B (1969)", "state: needs release", "id: want-9", "album: alb-1", "error: boom", "token: tok"} {
		if !strings.Contains(got, part) {
			t.Fatalf("missing %q in %q", part, got)
		}
	}
	if strings.Contains(got, "n1") || strings.Contains(got, "n2") {
		t.Fatalf("wantText included notes: %q", got)
	}
	if strings.Index(got, "state:") > strings.Index(got, "id:") {
		t.Fatalf("state should precede id: %q", got)
	}
}

func TestWantTextClipsErrorAndFinalText(t *testing.T) {
	long := strings.Repeat("e", 5000)
	w := Want{ID: "w", Artist: "A", Album: "B", State: stateFailed, Error: long, Notes: []string{long}}
	got := wantText(w)
	var errLine string
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "error: ") {
			errLine = strings.TrimPrefix(line, "error: ")
		}
	}
	if n := len([]rune(errLine)); n == 0 || n > wantErrorLimit {
		t.Fatalf("error line = %d runes, want 1..%d", n, wantErrorLimit)
	}
	big := Want{
		ID:            "want-9",
		Artist:        strings.Repeat("a", 500),
		Album:         strings.Repeat("b", 500),
		State:         stateFailed,
		AlbumID:       strings.Repeat("c", 500),
		Error:         strings.Repeat("d", 2000),
		DecisionToken: strings.Repeat("t", 500),
		Notes:         []string{strings.Repeat("n", 500)},
	}
	got = wantText(big)
	if n := len([]rune(got)); n > messageLimit {
		t.Fatalf("wantText = %d runes, want <= %d", n, messageLimit)
	}
}

func TestStateLabel(t *testing.T) {
	cases := map[string]string{
		stateQueued:        "queued",
		stateSearching:     "searching",
		stateDownloading:   "downloading",
		stateNeedsRelease:  "needs release",
		stateNeedsDecision: "needs decision",
		stateImported:      "imported",
		stateSkipped:       "skipped",
		stateFailed:        "failed",
		"other":            "other",
	}
	for state, want := range cases {
		if got := stateLabel(state); got != want {
			t.Fatalf("stateLabel(%q) = %q, want %q", state, got, want)
		}
	}
}

func TestFailureCause(t *testing.T) {
	cases := []struct {
		err  string
		want string
	}{
		{"", ""},
		{"artist cancelled by operator", "Cancelled."},
		{"no musicbrainz candidates found", "No MusicBrainz match."},
		{"no usable audio files", "No sources found."},
		{"release covers only 4 tracks", "No complete source found."},
		{"search expired", "Timed out."},
		{"peers gave up", "No sources left."},
		{"something else", ""},
	}
	for _, tc := range cases {
		if got := failureCause(tc.err); got != tc.want {
			t.Fatalf("failureCause(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestQueuedLine(t *testing.T) {
	spec := addSpec{Artist: "A", Album: "B"}
	if got := queuedLine(spec, ""); got != "Queued A - B: resolving…" {
		t.Fatalf("line = %q", got)
	}
	if got := queuedLine(spec, "A - Abbey Road"); got != "Queued A - Abbey Road: resolving…" {
		t.Fatalf("line = %q", got)
	}
}
