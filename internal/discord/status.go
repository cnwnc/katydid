package discord

import (
	"fmt"
	"strings"
)

const (
	stateQueued        = "queued"
	stateNeedsRelease  = "needs_release"
	stateSearching     = "searching"
	stateDownloading   = "downloading"
	stateNeedsDecision = "needs_decision"
	stateImported      = "imported"
	stateSkipped       = "skipped"
	stateFailed        = "failed"

	listLabelLimit = 60
	listLineLimit  = 20
	wantErrorLimit = 200
)

func terminalState(state string) bool {
	return state == stateImported || state == stateSkipped || state == stateFailed
}

func stateLabel(state string) string {
	switch state {
	case stateQueued:
		return "queued"
	case stateSearching:
		return "searching"
	case stateDownloading:
		return "downloading"
	case stateNeedsRelease:
		return "needs release"
	case stateNeedsDecision:
		return "needs decision"
	case stateImported:
		return "imported"
	case stateSkipped:
		return "skipped"
	case stateFailed:
		return "failed"
	default:
		return state
	}
}

func failureCause(err string) string {
	if err == "" {
		return ""
	}
	lower := strings.ToLower(err)
	switch {
	case strings.Contains(lower, "cancelled by operator"):
		return "Cancelled."
	case strings.Contains(lower, "no musicbrainz candidates"):
		return "No MusicBrainz match."
	case strings.Contains(lower, "no usable audio files"):
		return "No sources found."
	case strings.Contains(lower, "covers only"):
		return "No complete source found."
	case strings.Contains(lower, "expired"):
		return "Timed out."
	case strings.Contains(lower, "gave up"):
		return "No sources left."
	default:
		return ""
	}
}

// statusLine renders the poll status update for a want.
func statusLine(w Want) string {
	switch w.State {
	case stateImported:
		return "Imported: " + w.Label()
	case stateSkipped:
		return "Skipped " + w.Label() + "."
	case stateFailed:
		line := "Failed: " + w.Label() + "."
		if cause := failureCause(w.Error); cause != "" {
			line += " " + cause
		}
		return line + " Retry with /addalbum."
	case stateNeedsDecision:
		if w.DecisionToken == "" {
			return "Needs a manual decision."
		}
		return "Needs a manual decision. Token: `" + w.DecisionToken + "`"
	case stateDownloading:
		line := w.Label() + ": downloading"
		if len(w.Enqueued) > 0 {
			line += fmt.Sprintf(" (%d/%d)", w.Downloaded, len(w.Enqueued))
		}
		return line
	default:
		return w.Label() + ": " + stateLabel(w.State)
	}
}

// timeoutLine closes the poll when the interaction token is about to expire.
func timeoutLine(wantID string) string {
	return "Still working after 14m. Check /want id:" + wantID + "."
}

// listText renders the /wants listing.
func listText(wants []Want) string {
	if len(wants) == 0 {
		return "No wants queued."
	}
	lines := make([]string, 0, listLineLimit)
	for _, w := range wants {
		lines = append(lines, fmt.Sprintf("%s %s %s", w.ID, stateLabel(w.State), truncate(w.Label(), listLabelLimit)))
	}
	var text string
	if len(lines) > listLineLimit {
		text = strings.Join(lines[:listLineLimit], "\n") + fmt.Sprintf("\n…and %d more", len(wants)-listLineLimit)
	} else {
		text = strings.Join(lines, "\n")
	}
	return clip(text, messageLimit)
}

// wantText renders the /want detail view.
func wantText(w Want) string {
	var b strings.Builder
	b.WriteString(w.Label())
	if w.Year != 0 {
		fmt.Fprintf(&b, " (%d)", w.Year)
	}
	fmt.Fprintf(&b, "\nstate: %s", stateLabel(w.State))
	fmt.Fprintf(&b, "\nid: %s", w.ID)
	if w.AlbumID != "" {
		fmt.Fprintf(&b, "\nalbum: %s", w.AlbumID)
	}
	if w.Error != "" {
		fmt.Fprintf(&b, "\nerror: %s", clip(w.Error, wantErrorLimit))
	}
	if w.DecisionToken != "" {
		fmt.Fprintf(&b, "\ntoken: %s", w.DecisionToken)
	}
	return clip(b.String(), messageLimit)
}

// queuedLine renders the pick confirmation before the want id exists.
func queuedLine(spec addSpec, label string) string {
	if label == "" {
		label = spec.Artist + " - " + spec.Album
	}
	return "Queued " + label + ": resolving…"
}
