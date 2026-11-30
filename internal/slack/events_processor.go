package slack

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"plusplus/internal/domain"
	"plusplus/internal/parser"
	"slices"
	"strconv"
	"strings"
	"time"
)

type KarmaActionService interface {
	HandleAction(ctx context.Context, action domain.KarmaAction) (domain.KarmaResult, error)
}

type ChannelSettingsProvider interface {
	GetChannelSettings(ctx context.Context, teamID string, channelID string) (ReplyMode, int, error)
}

type WebClient interface {
	PostMessage(ctx context.Context, teamID string, channelID string, text string, threadTS string) error
}

// UserGroupMembersLister resolves Slack user group (subteam) IDs to member user IDs (usergroups.users.list).
type UserGroupMembersLister interface {
	ListUserGroupMembers(ctx context.Context, teamID, userGroupID string) ([]string, error)
}

// ReactionTierProvider returns the effective emoji -> karma tier map for a channel.
type ReactionTierProvider interface {
	ReactionTiers(ctx context.Context, teamID, channelID string) (map[string]int, error)
}

// ReactionStateStore records each reactor's tier emojis per message, with the tier
// each was worth when added, and returns the emoji -> tier map as it was before.
// It also remembers who each typed karma message credited, so reactions to
// "@plusplus @sam ++" go to sam rather than the poster. Mention karma keeps the same
// record per message and reactor, passing "<ts>#<reactor>" as messageTS.
type ReactionStateStore interface {
	AddReaction(ctx context.Context, teamID, channelID, messageTS, reactorID, emoji string, tier int) (map[string]int, error)
	RemoveReaction(ctx context.Context, teamID, channelID, messageTS, reactorID, emoji string) (map[string]int, error)
	RecordKarmaTargets(ctx context.Context, teamID, channelID, messageTS string, targets []string) error
	KarmaTargets(ctx context.Context, teamID, channelID, messageTS string) (targets []string, ok bool, err error)
}

// MentionKarmaSettings reports whether a reaction to a message that mentions people
// credits them instead of the author in a channel.
type MentionKarmaSettings interface {
	MentionKarmaEnabled(ctx context.Context, teamID, channelID string) (bool, error)
}

// MessageTextFetcher reads one message's text (reactions.get), to see who it mentions.
type MessageTextFetcher interface {
	MessageText(ctx context.Context, teamID, channelID, messageTS string) (string, error)
}

// maxGroupMembers caps user-group karma: one message to a big group would otherwise run
// hundreds of writes and API calls inside one request and post a reply too long to send.
const maxGroupMembers = 50

// InstallationRemover forgets a workspace's bot token when the app is uninstalled.
type InstallationRemover interface {
	// RemoveInstallation removes the token only if it was installed before uninstalledAt.
	RemoveInstallation(ctx context.Context, teamID string, uninstalledAt time.Time) error
}

// EventClaimer makes typed karma at-most-once per Slack event: Slack re-sends an event when
// it gets no 2xx in three seconds, and a re-send must not apply the same karma again.
type EventClaimer interface {
	// ClaimEvent is true for the first delivery of an event (or after ReleaseEvent).
	ClaimEvent(ctx context.Context, teamID, eventID string) (bool, error)
	ReleaseEvent(ctx context.Context, teamID, eventID string) error
}

type EventsProcessor struct {
	events        EventClaimer
	installs      InstallationRemover
	karmaService  KarmaActionService
	settings      ChannelSettingsProvider
	userGroups    UserGroupMembersLister
	webClient     WebClient
	reactionTiers ReactionTierProvider
	reactionState ReactionStateStore
	reactionCap   int
	replyCooldown *replyCooldown
	mentionKarma  MentionKarmaSettings
	messages      MessageTextFetcher
	reactorLocks  keyedLock
}

// WithReactions enables emoji-reaction karma. Without it reaction events are ignored.
// maxKarmaPerAction caps each reaction tier (see domain.ClampReactionTier).
func (p *EventsProcessor) WithReactions(tiers ReactionTierProvider, state ReactionStateStore, maxKarmaPerAction int) *EventsProcessor {
	p.reactionTiers = tiers
	p.reactionState = state
	p.reactionCap = maxKarmaPerAction
	p.replyCooldown = newReplyCooldown(reactionReplyCooldown)
	return p
}

// WithMentionKarma makes a reaction to a message that mentions people credit them
// instead of the author, where the setting is on. Without it reactions to anything but a
// typed karma message credit the author. It needs WithReactions.
func (p *EventsProcessor) WithMentionKarma(settings MentionKarmaSettings, messages MessageTextFetcher) *EventsProcessor {
	p.mentionKarma = settings
	p.messages = messages
	return p
}

// WithInstallationRemover drops a workspace's stored bot token on app_uninstalled and on
// tokens_revoked for the bot. Without it (single-workspace mode) those events are ignored.
func (p *EventsProcessor) WithInstallationRemover(installs InstallationRemover) *EventsProcessor {
	p.installs = installs
	return p
}

// WithEventClaims makes typed karma safe for Slack to retry. Without it every delivery is
// processed.
func (p *EventsProcessor) WithEventClaims(events EventClaimer) *EventsProcessor {
	p.events = events
	return p
}

func NewEventsProcessor(
	karmaService KarmaActionService,
	settings ChannelSettingsProvider,
	userGroups UserGroupMembersLister,
	webClient WebClient,
) *EventsProcessor {
	return &EventsProcessor{
		karmaService: karmaService,
		settings:     settings,
		userGroups:   userGroups,
		webClient:    webClient,
	}
}

// HandleEvent handles one Events API delivery. body has already passed VerifiedBody.
func (p *EventsProcessor) HandleEvent(w http.ResponseWriter, r *http.Request, body []byte) {
	var envelope EventEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		http.Error(w, "invalid payload", http.StatusBadRequest)
		return
	}

	if envelope.Type == "url_verification" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"challenge": envelope.Challenge})
		return
	}

	// The work runs on a context detached from the request so it finishes even if Slack
	// disconnects at its 3s deadline.
	var err error
	switch {
	case envelope.Type == "event_callback" && uninstallsBot(envelope.Event):
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		defer cancel()
		err = p.handleUninstall(ctx, envelope)
	case envelope.Type == "event_callback" && isReactionEvent(envelope.Event.Type):
		// A timeout retry means the first delivery is still running (it doesn't stop when
		// Slack hangs up), so processing it again would double-apply or resurrect a
		// reaction that was removed in between. Error retries are processed normally.
		if r.Header.Get("X-Slack-Retry-Reason") == "http_timeout" {
			break
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		defer cancel()
		if rerr := p.handleReaction(ctx, envelope); rerr != nil {
			err = &eventFailure{status: http.StatusInternalServerError, body: "failed to apply reaction karma", log: "reaction karma failed", err: rerr}
		}
	case karmaEventIgnored(envelope):
	default:
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
		defer cancel()
		err = p.handleKarmaMessage(ctx, envelope)
	}

	respond(w, envelope, err)
}

// respond acknowledges a handled event, or logs the failure once and answers with its
// status. An error a handler didn't classify still fails closed: a logged 500, so Slack
// retries.
func respond(w http.ResponseWriter, envelope EventEnvelope, err error) {
	if err == nil {
		ack(w)
		return
	}
	var failure *eventFailure
	if !errors.As(err, &failure) {
		failure = &eventFailure{status: http.StatusInternalServerError, body: "failed to handle event", log: "event handling failed", err: err}
	}
	slog.Error(failure.log, "team", envelope.TeamID, "kind", envelope.Event.Type, "err", failure.err)
	http.Error(w, failure.body, failure.status)
}

// eventFailure is a handler error together with the response Slack gets and the log line
// operators see. Handlers return it so HandleEvent stays free of per-path status codes.
type eventFailure struct {
	status int
	body   string
	log    string
	err    error
}

func (e *eventFailure) Error() string { return e.log + ": " + e.err.Error() }
func (e *eventFailure) Unwrap() error { return e.err }

// handleUninstall drops the workspace's stored bot token. Removing twice is harmless, so an
// error is safe for Slack to retry.
func (p *EventsProcessor) handleUninstall(ctx context.Context, envelope EventEnvelope) error {
	if p.installs == nil {
		return nil
	}
	if err := p.installs.RemoveInstallation(ctx, envelope.TeamID, eventTime(envelope)); err != nil {
		return &eventFailure{status: http.StatusInternalServerError, body: "failed to remove installation", log: "remove installation failed", err: err}
	}
	slog.Info("installation removed", "team", envelope.TeamID, "kind", envelope.Event.Type)
	return nil
}

// karmaEventIgnored reports whether an event must not give karma.
func karmaEventIgnored(envelope EventEnvelope) bool {
	if envelope.Type != "event_callback" || !isSupportedKarmaEventType(envelope.Event.Type) {
		return true
	}
	// Only plain "message sent" events have no subtype (Slack omits it). Anything else
	// (message_changed, bot_message, channel_join, file_share, …) must not apply karma.
	if envelope.Event.Subtype != "" || envelope.Event.BotID != "" {
		return true
	}
	// Slack delivers both app_mention and message for the same post when the bot is @-mentioned.
	// Process app_mention only; otherwise karma is applied twice.
	return envelope.Event.Type == "message" && messageEventDuplicatesAppMention(envelope)
}

// handleKarmaMessage applies the karma typed in a message and posts the replies. It
// returns an *eventFailure carrying the status Slack should get.
func (p *EventsProcessor) handleKarmaMessage(ctx context.Context, envelope EventEnvelope) error {
	segments := parser.DedupeKarmaSegments(parser.ParseKarmaSegments(stripBotMention(envelope)))
	if len(segments) == 0 {
		return nil
	}

	// Claim the event before writing anything. Once karma may have been written the claim
	// is kept even on failure: a dropped award is visible and can be retyped, a doubled one
	// is not. Only failures before the first HandleAction release it.
	claimed := false
	if p.events != nil && envelope.EventID != "" {
		ok, err := p.events.ClaimEvent(ctx, envelope.TeamID, envelope.EventID)
		if err != nil {
			return &eventFailure{status: http.StatusInternalServerError, body: "failed to claim event", log: "claim event failed", err: err}
		}
		if !ok {
			return nil
		}
		claimed = true
	}

	// Groups are resolved once, up front, so reactions credit the members this message credited.
	groups := map[string]resolvedGroup{}
	var targets []string
	for _, seg := range segments {
		switch seg.Kind {
		case parser.KarmaSegmentUser:
			targets = append(targets, seg.UserID)
		case parser.KarmaSegmentSubteam:
			g := p.resolveGroup(ctx, envelope, seg.SubteamID)
			groups[seg.SubteamID] = g
			// The poster stays in: the reactor is endorsing the whole group, poster included.
			targets = append(targets, g.members...)
		}
	}

	// Recorded before any karma is applied, so failing here is safe for Slack to retry.
	if p.reactionState != nil {
		targets = dedupePreserveOrder(targets)
		if err := p.reactionState.RecordKarmaTargets(ctx, envelope.TeamID, envelope.Event.Channel, messageTS(envelope.Event), targets); err != nil {
			if claimed {
				p.releaseEvent(ctx, envelope)
			}
			return &eventFailure{status: http.StatusInternalServerError, body: "failed to record karma message", log: "record karma message failed", err: err}
		}
	}

	threadTS, snarkLevel := p.resolveChannelContext(ctx, envelope)

	// Awards to people are gathered into one reply, posted before any group award (which
	// posts its own) and at the end, so a message thanking five people isn't five replies.
	var lines []string
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		text := strings.Join(lines, "\n")
		lines = nil
		if err := p.webClient.PostMessage(ctx, envelope.TeamID, envelope.Event.Channel, text, threadTS); err != nil {
			return &eventFailure{status: http.StatusBadGateway, body: "failed to post message", log: "post karma reply failed", err: err}
		}
		return nil
	}

	for _, seg := range segments {
		switch seg.Kind {
		case parser.KarmaSegmentUser:
			result, err := p.karmaService.HandleAction(ctx, domain.KarmaAction{
				TeamID:       envelope.TeamID,
				ActorUserID:  envelope.Event.User,
				TargetUserID: seg.UserID,
				TargetHandle: "<@" + seg.UserID + ">",
				SymbolRun:    seg.SymbolRun,
				SnarkLevel:   snarkLevel,
				// Thanking several people in one message is one gesture, not a burst.
				SkipWar: len(segments) > 1,
			})
			if err != nil {
				// The people already credited keep it (the claim stops a retry re-applying
				// it). Say so, or the poster sees silence and retypes the award.
				if len(lines) > 0 {
					p.postBestEffort(ctx, envelope, strings.Join(append(lines, domain.AwardStoppedNote), "\n"), threadTS)
				}
				return &eventFailure{status: http.StatusInternalServerError, body: "failed to apply karma", log: "apply karma failed", err: err}
			}
			if result.Message != "" {
				lines = append(lines, result.Message)
			}

		case parser.KarmaSegmentSubteam:
			if err := flush(); err != nil {
				return err
			}
			if err := p.handleSubteamKarma(ctx, envelope, seg, groups[seg.SubteamID], threadTS, snarkLevel); err != nil {
				return &eventFailure{status: http.StatusBadGateway, body: err.Error(), log: "user group karma failed", err: err}
			}
		}
	}
	return flush()
}

func (p *EventsProcessor) resolveChannelContext(ctx context.Context, envelope EventEnvelope) (threadTS string, snarkLevel int) {
	snarkLevel = domain.DefaultSnarkLevel
	if p.settings == nil {
		return defaultThreadTS(envelope.Event), snarkLevel
	}

	mode, level, err := p.settings.GetChannelSettings(ctx, envelope.TeamID, envelope.Event.Channel)
	if err != nil {
		slog.Warn("channel settings unavailable, using defaults", "team", envelope.TeamID, "kind", envelope.Event.Type, "err", err)
		return defaultThreadTS(envelope.Event), snarkLevel
	}

	snarkLevel = domain.NormalizeSnarkLevel(level)

	if mode == ReplyModeChannel {
		return "", snarkLevel
	}

	return defaultThreadTS(envelope.Event), snarkLevel
}

// messageTS is the message's own ts, which is what reaction events reference.
func messageTS(event SlackEvent) string {
	if event.TS != "" {
		return event.TS
	}
	return event.EventTS
}

func defaultThreadTS(event SlackEvent) string {
	if event.ThreadTS != "" {
		return event.ThreadTS
	}
	return event.EventTS
}

func isSupportedKarmaEventType(eventType string) bool {
	return eventType == "app_mention" || eventType == "message"
}

func botUserIDFromAuthorizations(auth []SlackAuthorization) string {
	for _, a := range auth {
		if a.IsBot && a.UserID != "" {
			return a.UserID
		}
	}
	if len(auth) > 0 && auth[0].UserID != "" {
		return auth[0].UserID
	}
	return ""
}

// stripBotMention removes the bot's own <@BOT> so "@sam @plusplus ++" credits sam, not the bot.
func stripBotMention(envelope EventEnvelope) string {
	botID := botUserIDFromAuthorizations(envelope.Authorizations)
	if botID == "" {
		return envelope.Event.Text
	}
	return strings.ReplaceAll(envelope.Event.Text, "<@"+botID+">", "")
}

func messageEventDuplicatesAppMention(envelope EventEnvelope) bool {
	botID := botUserIDFromAuthorizations(envelope.Authorizations)
	if botID == "" {
		return false
	}
	return strings.Contains(envelope.Event.Text, "<@"+botID+">")
}

// resolvedGroup is a user group's members, or the notice to post when it can't be credited.
type resolvedGroup struct {
	members []string
	notice  string
}

func (p *EventsProcessor) resolveGroup(ctx context.Context, envelope EventEnvelope, subteamID string) resolvedGroup {
	if p.userGroups == nil {
		return resolvedGroup{notice: "Could not resolve user groups (not configured)."}
	}
	members, err := p.userGroups.ListUserGroupMembers(ctx, envelope.TeamID, subteamID)
	if err != nil {
		slog.Warn("user group members unavailable", "team", envelope.TeamID, "kind", envelope.Event.Type, "err", err)
		return resolvedGroup{notice: "Could not load members for that user group."}
	}
	members = dedupePreserveOrder(members)
	if len(members) == 0 {
		return resolvedGroup{notice: "That user group has no members."}
	}
	// Each member costs two DynamoDB writes and a users.info call, all inside the request.
	if len(members) > maxGroupMembers {
		return resolvedGroup{notice: domain.FormatGroupTooLarge(len(members), maxGroupMembers)}
	}
	return resolvedGroup{members: members}
}

func (p *EventsProcessor) handleSubteamKarma(
	ctx context.Context,
	envelope EventEnvelope,
	seg parser.KarmaSegment,
	group resolvedGroup,
	threadTS string,
	snarkLevel int,
) error {
	if group.notice != "" {
		return p.webClient.PostMessage(ctx, envelope.TeamID, envelope.Event.Channel, group.notice, threadTS)
	}

	var lines []string
	for _, uid := range group.members {
		result, err := p.karmaService.HandleAction(ctx, domain.KarmaAction{
			TeamID:         envelope.TeamID,
			ActorUserID:    envelope.Event.User,
			TargetUserID:   uid,
			TargetHandle:   "<@" + uid + ">",
			SymbolRun:      seg.SymbolRun,
			SnarkLevel:     snarkLevel,
			GroupBroadcast: true,
		})
		if err != nil {
			// Members already credited keep their karma (the claim stops a retry from
			// re-applying it). Say so, or the user sees silence and retypes the award.
			if len(lines) > 0 {
				p.postBestEffort(ctx, envelope, strings.Join(append(lines, domain.GroupAwardStoppedNote), "\n"), threadTS)
			}
			return err
		}
		if result.Message != "" {
			lines = append(lines, result.Message)
		}
	}

	// Record the group-level action and pick up any "karma train" snark. Done
	// once per award (not per member) so repeated awards to the same group chain.
	warLine := p.observeGroupAward(ctx, envelope.TeamID, envelope.Event.Type, envelope.Event.User, seg.SubteamID, seg.SymbolRun, snarkLevel)

	if len(lines) == 0 {
		return nil
	}
	if warLine != "" {
		lines = append(lines, warLine)
	}
	return p.webClient.PostMessage(ctx, envelope.TeamID, envelope.Event.Channel, strings.Join(lines, "\n"), threadTS)
}

// releaseEvent lets Slack's retry process the event again. It runs on a short context of
// its own so it still works when the request's deadline is what failed; if it fails anyway
// the event stays claimed (dropped, never doubled) and the failure is logged.
func (p *EventsProcessor) releaseEvent(ctx context.Context, envelope EventEnvelope) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := p.events.ReleaseEvent(ctx, envelope.TeamID, envelope.EventID); err != nil {
		slog.Warn("could not release event claim", "team", envelope.TeamID, "kind", envelope.Event.Type, "event_id", envelope.EventID, "err", err)
	}
}

// postBestEffort posts on a short context of its own, so a reply still goes out when the
// request's deadline is what failed; errors are logged.
func (p *EventsProcessor) postBestEffort(ctx context.Context, envelope EventEnvelope, text, threadTS string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := p.webClient.PostMessage(ctx, envelope.TeamID, envelope.Event.Channel, text, threadTS); err != nil {
		slog.Warn("could not post partial reply", "team", envelope.TeamID, "kind", envelope.Event.Type, "err", err)
	}
}

// groupAwardObserver is satisfied by *domain.KarmaService; other KarmaActionService
// implementations (tests, noop) simply don't trigger train detection.
type groupAwardObserver interface {
	ObserveGroupAward(ctx context.Context, teamID, actorID, groupID string, sign, snarkLevel int) (string, error)
}

func (p *EventsProcessor) observeGroupAward(ctx context.Context, teamID, kind, actorID, groupID, symbolRun string, snarkLevel int) string {
	obs, ok := p.karmaService.(groupAwardObserver)
	if !ok {
		return ""
	}
	sign := domain.SymbolRunSign(symbolRun)
	if sign == 0 {
		return ""
	}
	line, err := obs.ObserveGroupAward(ctx, teamID, actorID, groupID, sign, snarkLevel)
	if err != nil {
		slog.Warn("karma war store failed", "team", teamID, "kind", kind, "err", err)
	}
	return line
}

func dedupePreserveOrder(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func isReactionEvent(eventType string) bool {
	return eventType == "reaction_added" || eventType == "reaction_removed"
}

// handleReaction turns a tier emoji reaction into karma for the message author, or for
// the people a typed karma message credited or the message mentions (see reactionTargets).
// Each reactor's award on a message is their strongest positive tier plus their
// strongest negative tier; adding or removing a reaction applies the difference.
// Tiers are stored per reaction when added, so removals undo exactly what was given
// even if the emoji map changed since. Only additions that change the award reply (in
// the message's thread); self-reactions and removals stay silent.
func (p *EventsProcessor) handleReaction(ctx context.Context, envelope EventEnvelope) error {
	ev := envelope.Event
	if p.reactionTiers == nil || p.reactionState == nil || ev.Item.Type != "message" {
		return nil
	}
	if ev.ItemUser == "" || ev.ItemUser == ev.User || ev.ItemUser == botUserIDFromAuthorizations(envelope.Authorizations) {
		return nil
	}
	emoji := domain.NormalizeEmoji(ev.Reaction)
	if emoji == "" {
		return nil
	}
	team, channel, ts, reactor := envelope.TeamID, ev.Item.Channel, ev.Item.TS, ev.User
	// One reactor's events on a message run in turn, so a second emoji added while the
	// first is still working out who to credit goes to the same people.
	defer p.reactorLocks.lock(strings.Join([]string{team, channel, ts, reactor}, "|"))()

	added := ev.Type == "reaction_added"
	var before map[string]int
	var tier int
	if added {
		tiers, err := p.reactionTiers.ReactionTiers(ctx, team, channel)
		if err != nil {
			return err
		}
		mapped, ok := tiers[emoji]
		if !ok {
			return nil
		}
		tier = domain.ClampReactionTier(mapped, p.reactionCap)
		if before, err = p.reactionState.AddReaction(ctx, team, channel, ts, reactor, emoji, tier); err != nil {
			return err
		}
	} else {
		var err error
		if before, err = p.reactionState.RemoveReaction(ctx, team, channel, ts, reactor, emoji); err != nil {
			return err
		}
	}

	after := make(map[string]int, len(before)+1)
	for e, t := range before {
		after[e] = t
	}
	if added {
		after[emoji] = tier
	} else {
		delete(after, emoji)
	}
	delta := domain.NetReactionTier(after) - domain.NetReactionTier(before)
	if delta == 0 {
		return nil
	}

	bot := botUserIDFromAuthorizations(envelope.Authorizations)
	givenTo, takenFrom, err := p.reactionTargets(ctx, team, channel, ts, ev.ItemUser, reactor, bot, added && len(before) == 0)
	if err != nil {
		p.restoreReaction(ctx, ev.Type, team, channel, ts, reactor, emoji, before)
		return err
	}
	// The giving and taking parts of the award can go to different people (see
	// reactionTargets). Where they go to the same person, that person gets the net change.
	bestBefore, worstBefore := domain.ReactionTierParts(before)
	bestAfter, worstAfter := domain.ReactionTierParts(after)
	var credits []reactionCredit
	credit := func(targets []string, change int) {
	next:
		for _, target := range targets {
			for i := range credits {
				if credits[i].target == target {
					credits[i].delta += change
					continue next
				}
			}
			credits = append(credits, reactionCredit{target, change})
		}
	}
	credit(givenTo, bestAfter-bestBefore)
	credit(takenFrom, worstAfter-worstBefore)
	credits = slices.DeleteFunc(credits, func(c reactionCredit) bool { return c.delta == 0 })
	if len(credits) == 0 {
		return nil
	}

	snarkLevel := domain.DefaultSnarkLevel
	if p.settings != nil {
		if _, level, err := p.settings.GetChannelSettings(ctx, team, channel); err == nil {
			snarkLevel = domain.NormalizeSnarkLevel(level)
		} else {
			slog.Warn("channel settings unavailable, using defaults", "team", team, "kind", ev.Type, "err", err)
		}
	}

	// Repeating an award change this reactor was answered for recently (remove, re-add) is
	// toggling: the karma still moves, but there's no reply and it isn't a new interaction.
	replyKey := strings.Join([]string{team, channel, ts, reactor,
		strconv.Itoa(domain.NetReactionTier(before)), strconv.Itoa(domain.NetReactionTier(after))}, "|")
	quiet := added && p.replyCooldown.active(replyKey)

	var lines []string
	var applied []reactionCredit
	for _, c := range credits {
		result, err := p.karmaService.HandleAction(ctx, domain.KarmaAction{
			TeamID:       team,
			ActorUserID:  reactor,
			TargetUserID: c.target,
			TargetHandle: "<@" + c.target + ">",
			SymbolRun:    symbolRun(c.delta),
			SnarkLevel:   snarkLevel,
			// One reaction is one gesture: crediting a whole message's targets isn't a burst.
			SkipWar: !added || quiet || domain.NetReactionTier(before) != 0 || len(credits) > 1,
		})
		if err != nil {
			// Take back what this event already gave and put the reaction state back, so
			// Slack's retry applies the same change to everyone. Nobody is left holding a
			// partial award that a later removal would undo from people who never got it.
			p.reverseKarma(ctx, ev.Type, team, reactor, applied, snarkLevel)
			p.restoreReaction(ctx, ev.Type, team, channel, ts, reactor, emoji, before)
			return err
		}
		if result.ShouldPersist {
			applied = append(applied, c)
		}
		if result.Message != "" {
			lines = append(lines, result.Message)
		}
	}
	if !added || quiet || len(lines) == 0 {
		return nil
	}
	// Karma is applied; a retry couldn't post the reply anyway (it would see no change).
	if err := p.webClient.PostMessage(ctx, team, channel, strings.Join(lines, "\n"), ts); err != nil {
		slog.Warn("reaction karma reply failed", "team", team, "kind", ev.Type, "channel", channel, "err", err)
		return nil
	}
	// Only once the reply is out, so a failed post doesn't silence the next attempt.
	p.replyCooldown.start(replyKey)
	return nil
}

// symbolRun turns a karma delta into the symbol run that applies it: n+1 symbols move karma by n.
func symbolRun(delta int) string {
	if delta < 0 {
		return strings.Repeat("-", -delta+1)
	}
	return strings.Repeat("+", delta+1)
}

// reactionCredit is one person's karma change from a reaction event.
type reactionCredit struct {
	target string
	delta  int
}

// reverseKarma undoes the karma changes this event already applied.
// ponytail: best effort; if a reversal also fails that target keeps the karma and
// Slack's retry gives it again. Fine while ApplyDelta failures are rare and brief.
func (p *EventsProcessor) reverseKarma(ctx context.Context, kind, team, reactor string, applied []reactionCredit, snarkLevel int) {
	for _, c := range applied {
		target, delta := c.target, -c.delta
		if _, err := p.karmaService.HandleAction(ctx, domain.KarmaAction{
			TeamID:       team,
			ActorUserID:  reactor,
			TargetUserID: target,
			TargetHandle: "<@" + target + ">",
			SymbolRun:    symbolRun(delta),
			SnarkLevel:   snarkLevel,
			SkipWar:      true,
		}); err != nil {
			slog.Warn("could not reverse reaction karma", "team", team, "kind", kind, "err", err)
		}
	}
}

// reactionTargets is who a reaction's karma goes to. On a typed karma message, the
// users it credited. Otherwise the author, except that with mention karma on, what the
// reaction gives goes to the people the message mentions instead; what it takes away
// still comes from the author, so nobody loses karma for being mentioned. Nobody is
// credited by their own reaction.
//
// Mentions are read once, on a reactor's first award on the message (firstAward), and
// the answer is kept for that reactor. Later changes to the award, and its removal, then
// go to the same people even if the message was edited or the setting changed since.
// ponytail: one reactions.get per reactor per message (Slack allows about 50 a minute per
// workspace; past that the author is credited). Cache mentions per message if that bites.
func (p *EventsProcessor) reactionTargets(ctx context.Context, team, channel, ts, author, reactor, bot string, firstAward bool) (givenTo, takenFrom []string, err error) {
	targets, ok, err := p.reactionState.KarmaTargets(ctx, team, channel, ts)
	if err != nil {
		return nil, nil, err
	}
	if ok {
		out := make([]string, 0, len(targets))
		for _, t := range targets {
			if t != reactor {
				out = append(out, t)
			}
		}
		return out, out, nil
	}
	takenFrom = []string{author}
	if p.mentionKarma == nil {
		return takenFrom, takenFrom, nil
	}

	// The reactor's targets share the karma-message store, keyed by message and reactor.
	reactorKey := ts + "#" + reactor
	if !firstAward {
		targets, ok, err := p.reactionState.KarmaTargets(ctx, team, channel, reactorKey)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			// An award from before mention karma existed: it went to the author.
			return takenFrom, takenFrom, nil
		}
		return targets, takenFrom, nil
	}

	givenTo = takenFrom
	enabled, err := p.mentionKarma.MentionKarmaEnabled(ctx, team, channel)
	if err != nil {
		return nil, nil, err
	}
	if enabled {
		// The text is only read for its mentions here: it is never stored or logged.
		text, err := p.messages.MessageText(ctx, team, channel, ts)
		if err != nil {
			slog.Warn("could not read the message's mentions, crediting its author", "team", team, "kind", "reaction_added", "err", err)
		} else {
			givenTo = mentionTargets(text, author, reactor, bot)
		}
	}
	// Recorded even when it is just the author, so a stale answer from an earlier award
	// by this reactor can't decide where a later removal goes.
	if err := p.reactionState.RecordKarmaTargets(ctx, team, channel, reactorKey, givenTo); err != nil {
		return nil, nil, err
	}
	return givenTo, takenFrom, nil
}

// mentionTargets is who gets what a reaction to a message with this text gives: the
// people it mentions, apart from the reactor and the bot. A message that mentions nobody else
// credits its author, so thanking someone for mentioning you still works.
func mentionTargets(text, author, reactor, bot string) []string {
	var targets []string
	for _, id := range parser.ParseUserMentions(text) {
		if id != reactor && id != bot && len(targets) < maxGroupMembers {
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return []string{author}
	}
	return targets
}

// restoreReaction sets emoji back to its state in before (best effort).
func (p *EventsProcessor) restoreReaction(ctx context.Context, kind, team, channel, ts, reactor, emoji string, before map[string]int) {
	var err error
	if prev, ok := before[emoji]; ok {
		_, err = p.reactionState.AddReaction(ctx, team, channel, ts, reactor, emoji, prev)
	} else {
		_, err = p.reactionState.RemoveReaction(ctx, team, channel, ts, reactor, emoji)
	}
	if err != nil {
		slog.Warn("could not restore reaction state", "team", team, "kind", kind, "channel", channel, "err", err)
	}
}

// uninstallsBot reports whether the event means the bot's token is gone: the app was
// uninstalled, or the bot's token was revoked (user-token revocations don't count).
func uninstallsBot(ev SlackEvent) bool {
	switch ev.Type {
	case "app_uninstalled":
		return true
	case "tokens_revoked":
		return len(ev.Tokens.Bot) > 0
	}
	return false
}

// eventTime is when Slack says the event happened, or now if the envelope omits it.
func eventTime(envelope EventEnvelope) time.Time {
	if envelope.EventTime > 0 {
		return time.Unix(envelope.EventTime, 0)
	}
	return time.Now()
}

// ack acknowledges an event to Slack.
func ack(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}
