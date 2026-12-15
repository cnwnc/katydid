package discord

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	pollInterval = 5 * time.Second
	pollBudget   = 14 * time.Minute
	shareBudget  = 5 * time.Minute
	// discord rejects message content past this many characters
	messageLimit = 2000
	// tracked maps are capped with a blunt reset; entries are tiny and
	// a lost guard after a reset only risks one duplicate click.
	mapCap = 4096
)

type Config struct {
	AppID   string
	GuildID string
}

// Navidrome refreshes the music server after imports and mints
// share links; a nil Navidrome disables the feature.
type Navidrome interface {
	RefreshAndShare(ctx context.Context, artist, album, releaseID string) (string, error)
}

type Bot struct {
	katyd     *Katyd
	fetchd    *Fetchd
	navidrome Navidrome
	appID     string
	guildID   string
	cmds      []*discordgo.ApplicationCommand

	log       *logger
	mu        sync.Mutex
	pending   map[string]addSpec            // followup message id -> original command spec
	polls     map[string]context.CancelFunc // interaction token -> poll cancel
	processed map[string]bool               // component message ids already consumed
	inflight  map[string]bool               // component message ids with an add in flight
	root      context.Context
	cancel    context.CancelFunc
}

func NewBot(katyd *Katyd, fetchd *Fetchd, navidrome Navidrome, cfg Config) *Bot {
	ctx, cancel := context.WithCancel(context.Background())
	return &Bot{
		katyd:     katyd,
		fetchd:    fetchd,
		navidrome: navidrome,
		appID:     cfg.AppID,
		guildID:   cfg.GuildID,
		cmds:      commands(),
		log:       newLogger(os.Stderr),
		pending:   map[string]addSpec{},
		polls:     map[string]context.CancelFunc{},
		processed: map[string]bool{},
		inflight:  map[string]bool{},
		root:      ctx,
		cancel:    cancel,
	}
}

// Close cancels every running poll goroutine.
func (b *Bot) Close() { b.cancel() }

// OnReady registers the slash commands; guild id empty means global.
func (b *Bot) OnReady(s *discordgo.Session, _ *discordgo.Ready) {
	cmds, err := s.ApplicationCommandBulkOverwrite(b.appID, b.guildID, b.cmds)
	if err != nil {
		b.log.Printf("register commands: %v", err)
		return
	}
	b.log.Printf("registered %d commands %s", len(cmds), ScopeLabel(b.guildID))
}

// OnInteraction dispatches slash commands and component clicks.
func (b *Bot) OnInteraction(s *discordgo.Session, i *discordgo.InteractionCreate) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Printf("interaction panic: %v", r)
		}
	}()
	switch i.Type {
	case discordgo.InteractionApplicationCommand:
		b.onCommand(s, i)
	case discordgo.InteractionMessageComponent:
		b.onComponent(s, i)
	}
}

func (b *Bot) onCommand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.ApplicationCommandData()
	b.logRequest(i, data.Name)
	switch data.Name {
	case "addalbum":
		b.onAddAlbum(s, i, parseAddSpec(data))
	case "wants":
		b.onWants(s, i, optionBool(data, ephemeralOption, true))
	case "want":
		b.onWant(s, i, parseWantSpec(data))
	default:
		b.log.Printf("unknown command %q", data.Name)
	}
}

func (b *Bot) onAddAlbum(s *discordgo.Session, i *discordgo.InteractionCreate, spec addSpec) {
	if spec.Artist == "" || spec.Album == "" {
		b.deferRespond(s, i, spec.Ephemeral)
		b.editOriginal(s, i.Interaction, "Artist and album are required.")
		return
	}
	if err := b.deferRespond(s, i, spec.Ephemeral); err != nil {
		b.log.Printf("defer addalbum: %v", err)
		return
	}
	candidates, auto, err := b.katyd.Resolve(Query{
		Artist: spec.Artist,
		Album:  spec.Album,
		Year:   spec.Year,
		MBID:   spec.MBID,
		Limit:  defaultMenuSize,
	})
	if err != nil {
		b.log.Printf("resolve %s - %s: %v", spec.Artist, spec.Album, err)
		b.editOriginal(s, i.Interaction, "Could not search for that album. Try again later.")
		return
	}
	spec.Candidates = candidates
	switch {
	case len(candidates) == 0:
		b.editOriginal(s, i.Interaction, fmt.Sprintf("No matches for %s - %s.", spec.Artist, spec.Album))
		return
	case len(candidates) == 1:
		b.followSingle(s, i, spec, candidates[0], auto)
	default:
		b.followMenu(s, i, spec, candidates, defaultMenuSize)
	}
}

// followSingle offers add/cancel buttons for the one candidate.
func (b *Bot) followSingle(s *discordgo.Session, i *discordgo.InteractionCreate, spec addSpec, c Candidate, auto bool) {
	msg, err := s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content:         matchText(c, auto),
		Flags:           ephemeralFlags(spec.Ephemeral),
		AllowedMentions: noMentions(),
		Components: []discordgo.MessageComponent{
			discordgo.ActionsRow{Components: []discordgo.MessageComponent{
				discordgo.Button{Label: addButtonLabel, Style: discordgo.PrimaryButton, CustomID: customAdd + c.ReleaseID},
				discordgo.Button{Label: cancelButtonLabel, Style: discordgo.SecondaryButton, CustomID: customCancel},
			}},
		},
	})
	if err != nil {
		b.log.Printf("addalbum followup: %v", err)
		return
	}
	b.trackPending(msg.ID, spec)
}

// followMenu offers a release group select menu plus a show-more button.
func (b *Bot) followMenu(s *discordgo.Session, i *discordgo.InteractionCreate, spec addSpec, candidates []Candidate, limit int) {
	msg, err := s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content:         choicesText(spec, len(candidates)),
		Flags:           ephemeralFlags(spec.Ephemeral),
		AllowedMentions: noMentions(),
		Components:      menuComponents(candidates, limit),
	})
	if err != nil {
		b.log.Printf("addalbum followup: %v", err)
		return
	}
	b.trackPending(msg.ID, spec)
}

func menuComponents(candidates []Candidate, limit int) []discordgo.MessageComponent {
	menu := discordgo.SelectMenu{CustomID: customPick, Placeholder: "Pick a release group", Options: menuOptions(candidates, limit)}
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{menu}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: expandButtonLabel, Style: discordgo.SecondaryButton, CustomID: customExpand},
		}},
	}
}

func (b *Bot) onWants(s *discordgo.Session, i *discordgo.InteractionCreate, ephemeral bool) {
	if err := b.deferRespond(s, i, ephemeral); err != nil {
		b.log.Printf("defer wants: %v", err)
		return
	}
	wants, err := b.fetchd.Wants()
	if err != nil {
		b.log.Printf("list wants: %v", err)
		b.editOriginal(s, i.Interaction, "Could not load the want list. Try again later.")
		return
	}
	b.editOriginal(s, i.Interaction, listText(wants))
}

func (b *Bot) onWant(s *discordgo.Session, i *discordgo.InteractionCreate, spec wantSpec) {
	if err := b.deferRespond(s, i, spec.Ephemeral); err != nil {
		b.log.Printf("defer want: %v", err)
		return
	}
	if spec.ID == "" {
		b.editOriginal(s, i.Interaction, "Want id is required.")
		return
	}
	w, err := b.fetchd.Want(spec.ID)
	if err != nil {
		b.log.Printf("get want %s: %v", spec.ID, err)
		if isNotFound(err) {
			b.editOriginal(s, i.Interaction, "No want with id "+spec.ID+".")
		} else {
			b.editOriginal(s, i.Interaction, "Could not load want "+spec.ID+". Try again later.")
		}
		return
	}
	b.editOriginal(s, i.Interaction, wantText(w))
}

func (b *Bot) onComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	data := i.MessageComponentData()
	act := parseAction(data.CustomID, data.Values)
	switch act.kind {
	case actionCancel:
		b.consume(componentMessageID(i))
		b.updateMessage(s, i, "Cancelled.", nil)
	case actionExpand:
		b.onExpand(s, i)
	case actionAdd, actionPick:
		if !b.beginClick(componentMessageID(i)) {
			b.updateMessage(s, i, "Already handled.", nil)
			return
		}
		defer b.endInflight(componentMessageID(i))
		b.onPick(s, i, act.value)
	case actionRetry:
		if !b.beginRetry(componentMessageID(i)) {
			b.updateMessage(s, i, "Already handled.", nil)
			return
		}
		defer b.endInflight(componentMessageID(i))
		b.onRetry(s, i, act.value)
	default:
		b.log.Printf("unknown component %q", data.CustomID)
	}
}

// onExpand re-resolves with the bigger menu on the same message.
func (b *Bot) onExpand(s *discordgo.Session, i *discordgo.InteractionCreate) {
	spec, ok := b.pendingFor(i.Message.ID)
	if !ok {
		spec = parseChoicesSpec(messageText(i.Message))
	}
	if spec.Artist == "" || spec.Album == "" {
		b.updateMessage(s, i, "This prompt expired. Run /addalbum again.", nil)
		return
	}
	candidates, _, err := b.katyd.Resolve(Query{
		Artist: spec.Artist,
		Album:  spec.Album,
		Year:   spec.Year,
		MBID:   spec.MBID,
		Limit:  maxMenuSize,
	})
	if err != nil {
		b.log.Printf("resolve %s - %s: %v", spec.Artist, spec.Album, err)
		b.updateMessage(s, i, "Could not load more matches. Try again later.", nil)
		return
	}
	spec.Candidates = candidates
	b.trackPending(i.Message.ID, spec)
	b.updateMessage(s, i, choicesText(spec, len(candidates)), menuComponents(candidates, maxMenuSize))
}

// onPick queues the picked release group and starts the poll loop.
func (b *Bot) onPick(s *discordgo.Session, i *discordgo.InteractionCreate, releaseID string) {
	if releaseID == "" {
		b.updateMessage(s, i, "No release selected.", nil)
		return
	}
	spec, ok := b.pendingFor(componentMessageID(i))
	if !ok {
		spec = fallbackSpec(i)
	}
	if spec.Artist == "" || spec.Album == "" {
		b.updateMessage(s, i, "This prompt expired. Run /addalbum again.", nil)
		return
	}
	label := pickLabel(spec, releaseID, i.Message)
	b.updateMessage(s, i, queuedLine(spec, label), nil)

	add := AddWant{Artist: spec.Artist, Album: spec.Album, Year: spec.Year, Group: releaseID}
	if spec.MBID != "" {
		add.MBID, add.Group = releaseID, ""
	}
	if c, ok := candidateFor(spec, releaseID); ok {
		add.ReleaseArtist, add.ReleaseTitle = c.Artist, c.Title
	}
	want, err := b.fetchd.Add(add)
	if err != nil {
		b.log.Printf("add want %s: %v", label, err)
		if err := b.updateWebhookComponents(s, i.Interaction.Token, componentMessageID(i),
			"Could not queue "+label+". Try again.", retryCancelComponents(customAdd+releaseID)); err != nil {
			b.log.Note("pick:"+releaseID, "queue failure edit %s: %v", label, err)
		}
		return
	}
	b.consume(componentMessageID(i))
	if err := b.updateWebhook(s, i.Interaction.Token, componentMessageID(i), statusLine(want)); err != nil {
		b.log.Note("pick:"+releaseID, "queue edit %s: %v", label, err)
	}
	b.startPoll(s, i.Interaction.Token, want)
}

// onRetry re-queues a failed want from its retry button.
func (b *Bot) onRetry(s *discordgo.Session, i *discordgo.InteractionCreate, wantID string) {
	if err := b.deferUpdate(s, i); err != nil {
		b.log.Printf("retry defer %s: %v", wantID, err)
		return
	}
	if b.retryHandled(wantID) {
		if err := b.updateWebhook(s, i.Interaction.Token, componentMessageID(i), "Already handled."); err != nil {
			b.log.Note("retry:"+wantID, "retry handled edit: %v", err)
		}
		return
	}
	w, err := b.fetchd.Want(wantID)
	if err != nil {
		b.log.Printf("retry want %s: %v", wantID, err)
		if err := b.updateWebhook(s, i.Interaction.Token, componentMessageID(i), "This want is no longer available. Run /addalbum again."); err != nil {
			b.log.Note("retry:"+wantID, "retry want edit: %v", err)
		}
		return
	}
	add := AddWant{
		Artist:        w.Artist,
		Album:         w.Album,
		Year:          w.Year,
		ReleaseArtist: w.ReleaseArtist,
		ReleaseTitle:  w.ReleaseTitle,
	}
	if w.ReleaseID != "" {
		add.MBID = w.ReleaseID
	} else {
		add.Group = w.GroupID
	}
	want, err := b.fetchd.Add(add)
	if err != nil {
		b.log.Printf("retry add %s: %v", w.Label(), err)
		if err := b.updateWebhookComponents(s, i.Interaction.Token, componentMessageID(i),
			"Could not queue "+w.Label()+". Try again.", retryComponents(customRetry+wantID)); err != nil {
			b.log.Note("retry:"+wantID, "retry add edit %s: %v", w.Label(), err)
		}
		return
	}
	b.markRetryHandled(wantID)
	b.consume(componentMessageID(i))
	if err := b.updateWebhook(s, i.Interaction.Token, componentMessageID(i), statusLine(want)); err != nil {
		b.log.Note("retry:"+wantID, "retry success edit: %v", err)
	}
	b.startPoll(s, i.Interaction.Token, want)
}

// poll drives the deferred response (@original) with live want status.
// A failed edit never blocks the terminal check: the next change or the
// final state still lands.
func (b *Bot) poll(s *discordgo.Session, ctx context.Context, token, wantID string) {
	defer b.untrack(token)
	expires := time.Now().Add(pollBudget)
	deadline := time.NewTimer(pollBudget)
	defer deadline.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	last := ""
	fetchErrors := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			if err := b.updateWebhook(s, token, "@original", timeoutLine(wantID)); err != nil {
				b.log.Note("edit:"+wantID, "poll edit %s: %v", wantID, err)
			}
			return
		case <-ticker.C:
		}
		w, err := b.fetchd.Want(wantID)
		if err != nil {
			b.log.Note("poll:"+wantID, "poll want %s: %v", wantID, err)
			fetchErrors++
			if fetchErrors == 3 {
				if err := b.updateWebhook(s, token, "@original", "Status unavailable, retrying…"); err != nil {
					b.log.Note("edit:"+wantID, "poll edit %s: %v", wantID, err)
				}
			}
			continue
		}
		if fetchErrors > 0 {
			b.log.Resolve("poll:"+wantID, "poll want %s: recovered", wantID)
			fetchErrors = 0
			last = ""
		}
		sharing := w.State == stateImported && b.navidrome != nil
		line := statusLine(w)
		if sharing {
			line += "\nNavidrome: (pending)"
		}
		var components []discordgo.MessageComponent
		if w.State == stateFailed {
			components = retryComponents(customRetry + wantID)
		}
		if line != last || len(components) > 0 {
			var editErr error
			if components != nil {
				editErr = b.updateWebhookComponents(s, token, "@original", line, components)
			} else {
				editErr = b.updateWebhook(s, token, "@original", line)
			}
			if editErr != nil {
				b.log.Note("edit:"+wantID, "poll edit %s: %v", wantID, editErr)
			} else {
				last = line
			}
		}
		if terminalState(w.State) {
			if sharing {
				b.shareInto(s, token, w, expires)
			}
			return
		}
	}
}

// shareInto refreshes navidrome and replaces the pending placeholder on
// the status message with the share link. The work is bounded by the
// interaction token's lifetime, past which the message is uneditable.
func (b *Bot) shareInto(s *discordgo.Session, token string, w Want, expires time.Time) {
	ctx, cancel := context.WithDeadline(b.root, minTime(time.Now().Add(shareBudget), expires))
	defer cancel()
	artist, album, releaseID := importedIdentity(b.katyd, w, b.log)
	url, err := b.navidrome.RefreshAndShare(ctx, artist, album, releaseID)
	result := "Navidrome: " + url
	if err != nil {
		b.log.Note("share:"+w.ID, "navidrome share %s: %v", w.ID, err)
		result = "Navidrome: share link failed."
	}
	if err := b.updateWebhook(s, token, "@original", statusLine(w)+"\n"+result); err != nil {
		b.log.Note("share-edit:"+w.ID, "share edit %s: %v", w.ID, err)
	}
}

// albumLookup is the katyd call importedIdentity needs.
type albumLookup interface {
	Album(id string) (Album, error)
}

// importedIdentity names the album as imported: the want carries the
// user's typed specifier (typos and all), the library carries what
// musicbrainz resolved. The typed names are only a fallback.
func importedIdentity(k albumLookup, w Want, logs ...*logger) (artist, album, releaseID string) {
	artist, album = w.Artist, w.Album
	if w.AlbumID == "" {
		return artist, album, ""
	}
	imported, err := k.Album(w.AlbumID)
	if err != nil {
		if len(logs) > 0 && logs[0] != nil {
			logs[0].Printf("lookup imported album %s: %v", w.AlbumID, err)
		}
		return artist, album, ""
	}
	if imported.Meta.AlbumArtist != "" {
		artist = imported.Meta.AlbumArtist
	}
	if imported.Meta.Album != "" {
		album = imported.Meta.Album
	}
	return artist, album, imported.Meta.ReleaseID
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (b *Bot) startPoll(s *discordgo.Session, token string, want Want) {
	b.mu.Lock()
	if _, dup := b.polls[token]; dup {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(b.root)
	b.polls[token] = cancel
	b.mu.Unlock()
	go b.poll(s, ctx, token, want.ID)
}

func (b *Bot) untrack(token string) {
	b.mu.Lock()
	delete(b.polls, token)
	b.mu.Unlock()
}

func (b *Bot) trackPending(messageID string, spec addSpec) {
	b.mu.Lock()
	capMap(b.pending, mapCap)
	b.pending[messageID] = spec
	b.mu.Unlock()
}

func (b *Bot) pendingFor(messageID string) (addSpec, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	spec, ok := b.pending[messageID]
	return spec, ok
}

// consume marks a component message handled and reports a double click.
func (b *Bot) consume(messageID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.processed[messageID] {
		return true
	}
	capMap(b.processed, mapCap)
	b.processed[messageID] = true
	delete(b.pending, messageID)
	return false
}

// beginClick reports whether a component message is free to handle and
// marks it in flight. It returns false for handled or in-flight messages.
func (b *Bot) beginClick(messageID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.processed[messageID] || b.inflight[messageID] {
		return false
	}
	capMap(b.inflight, mapCap)
	b.inflight[messageID] = true
	return true
}

// beginRetry reports whether a retry is free to handle and marks it in
// flight. It ignores the processed state so a retry button stays usable.
func (b *Bot) beginRetry(messageID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inflight[messageID] {
		return false
	}
	capMap(b.inflight, mapCap)
	b.inflight[messageID] = true
	return true
}

func (b *Bot) retryHandled(wantID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.processed["retry:"+wantID]
}

func (b *Bot) markRetryHandled(wantID string) {
	b.mu.Lock()
	capMap(b.processed, mapCap)
	b.processed["retry:"+wantID] = true
	b.mu.Unlock()
}

func (b *Bot) endInflight(messageID string) {
	b.mu.Lock()
	delete(b.inflight, messageID)
	b.mu.Unlock()
}

func capMap[V any](m map[string]V, cap int) {
	if len(m) >= cap {
		for k := range m {
			delete(m, k)
		}
	}
}

func (b *Bot) deferRespond(s *discordgo.Session, i *discordgo.InteractionCreate, ephemeral bool) error {
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: ephemeralFlags(ephemeral)},
	})
}

func (b *Bot) deferUpdate(s *discordgo.Session, i *discordgo.InteractionCreate) error {
	return s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredMessageUpdate,
	})
}

// updateMessage answers a component interaction by editing its host message.
func (b *Bot) updateMessage(s *discordgo.Session, i *discordgo.InteractionCreate, text string, components []discordgo.MessageComponent) {
	text = clip(text, messageLimit)
	if components == nil {
		components = []discordgo.MessageComponent{}
	}
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:         text,
			Components:      components,
			AllowedMentions: noMentions(),
		},
	})
	if err != nil {
		b.log.Printf("update component message: %v", err)
	}
}

// updateWebhook patches a webhook message (@original or a followup) by token.
func (b *Bot) updateWebhook(s *discordgo.Session, token, messageID, text string) error {
	// an empty component list clears buttons left by an earlier message;
	// nil would leave them in place
	return b.updateWebhookComponents(s, token, messageID, text, []discordgo.MessageComponent{})
}

// updateWebhookComponents patches a webhook message and its components.
func (b *Bot) updateWebhookComponents(s *discordgo.Session, token, messageID, text string, components []discordgo.MessageComponent) error {
	text = clip(text, messageLimit)
	edit := &discordgo.WebhookEdit{
		Content:         &text,
		AllowedMentions: noMentions(),
	}
	if components != nil {
		edit.Components = &components
	}
	_, err := s.WebhookMessageEdit(b.appID, token, messageID, edit)
	return err
}

func (b *Bot) editOriginal(s *discordgo.Session, i *discordgo.Interaction, text string) {
	text = clip(text, messageLimit)
	if _, err := s.InteractionResponseEdit(i, &discordgo.WebhookEdit{
		Content:         &text,
		AllowedMentions: noMentions(),
	}); err != nil {
		b.log.Printf("edit response: %v", err)
	}
}

// fallbackSpec recovers the command spec from the message when local state is
// gone, e.g. after a restart. It defaults to the group pin because the mbid
// flag is not recoverable from message text.
func fallbackSpec(i *discordgo.InteractionCreate) addSpec {
	if i.Message == nil {
		return addSpec{}
	}
	if spec := parseChoicesSpec(messageText(i.Message)); spec.Artist != "" {
		return spec
	}
	if label := parseMatchLabel(messageText(i.Message)); label != "" {
		if artist, album, ok := splitArtistAlbum(label); ok {
			return addSpec{Artist: artist, Album: album}
		}
	}
	return addSpec{}
}

// componentMessageID is the followup message hosting the clicked component.
func componentMessageID(i *discordgo.InteractionCreate) string {
	if i.Message != nil {
		return i.Message.ID
	}
	return "@original"
}

func isNotFound(err error) bool {
	s := err.Error()
	return strings.HasPrefix(s, "404 ") || strings.Contains(s, " 404 ")
}

// pickLabel names the queued release for user-facing text.
func pickLabel(spec addSpec, releaseID string, m *discordgo.Message) string {
	if c, ok := candidateFor(spec, releaseID); ok && c.Artist != "" && c.Title != "" {
		return c.Artist + " - " + c.Title
	}
	if m != nil && strings.HasPrefix(m.Content, singlePrefix) {
		if label := parseMatchLabel(m.Content); label != "" {
			return label
		}
	}
	if spec.Artist != "" || spec.Album != "" {
		return spec.Artist + " - " + spec.Album
	}
	return releaseID
}

func retryComponents(customID string) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: retryButtonLabel, Style: discordgo.PrimaryButton, CustomID: customID},
		}},
	}
}

func retryCancelComponents(customID string) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			discordgo.Button{Label: retryButtonLabel, Style: discordgo.PrimaryButton, CustomID: customID},
			discordgo.Button{Label: cancelButtonLabel, Style: discordgo.SecondaryButton, CustomID: customCancel},
		}},
	}
}

// ScopeLabel names where commands register: one guild (instant) or
// globally (discord takes up to an hour to propagate).
func ScopeLabel(guildID string) string {
	if guildID == "" {
		return "globally"
	}
	return "in guild " + guildID
}

// clip keeps text within limit characters, marking the cut.
func clip(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func messageText(m *discordgo.Message) string {
	if m == nil {
		return ""
	}
	return m.Content
}

func ephemeralFlags(ephemeral bool) discordgo.MessageFlags {
	if ephemeral {
		return discordgo.MessageFlagsEphemeral
	}
	return 0
}

// noMentions keeps user-supplied text from pinging anyone.
func noMentions() *discordgo.MessageAllowedMentions {
	return &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
}

// logRequest records every interaction request with who asked for what.
func (b *Bot) logRequest(i *discordgo.InteractionCreate, what string) {
	user := i.User
	if user == nil && i.Member != nil {
		user = i.Member.User
	}
	name := "unknown"
	if user != nil && user.Username != "" {
		name = user.Username
	}
	b.log.Printf("%s %s requested by %s (channel %s)", what, requestArgs(i), name, i.ChannelID)
}

// requestArgs summarizes the command arguments for the log line.
func requestArgs(i *discordgo.InteractionCreate) string {
	data := i.ApplicationCommandData()
	parts := []string{}
	for _, opt := range data.Options {
		value := ""
		switch opt.Type {
		case discordgo.ApplicationCommandOptionInteger:
			value = fmt.Sprint(opt.IntValue())
		case discordgo.ApplicationCommandOptionBoolean:
			value = fmt.Sprint(opt.BoolValue())
		default:
			value = opt.StringValue()
		}
		parts = append(parts, fmt.Sprintf("%s=%q", opt.Name, value))
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, " ") + ")"
}
