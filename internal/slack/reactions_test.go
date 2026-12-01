package slack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"plusplus/internal/domain"
)

type defaultTiers struct{}

func (defaultTiers) ReactionTiers(context.Context, string, string) (map[string]int, error) {
	return domain.ResolveReactionTiers(), nil
}

// memReactionState mimics the DynamoDB store: per-row emoji -> tier, returning the old map.
type memReactionState map[string]map[string]int

func (m memReactionState) AddReaction(_ context.Context, _, ch, ts, who, emoji string, tier int) (map[string]int, error) {
	key := ch + ts + who
	before := maps.Clone(m[key])
	if m[key] == nil {
		m[key] = map[string]int{}
	}
	m[key][emoji] = tier
	return before, nil
}

func (m memReactionState) RemoveReaction(_ context.Context, _, ch, ts, who, emoji string) (map[string]int, error) {
	key := ch + ts + who
	if _, ok := m[key][emoji]; !ok {
		return nil, nil
	}
	before := maps.Clone(m[key])
	delete(m[key], emoji)
	return before, nil
}

// Karma message targets live under their own key; the int is the target's position.
func (m memReactionState) RecordKarmaTargets(_ context.Context, _, ch, ts string, targets []string) error {
	m["#km#"+ch+ts] = map[string]int{}
	for i, t := range targets {
		m["#km#"+ch+ts][t] = i
	}
	return nil
}

func (m memReactionState) KarmaTargets(_ context.Context, _, ch, ts string) ([]string, bool, error) {
	row, ok := m["#km#"+ch+ts]
	if !ok {
		return nil, false, nil
	}
	targets := make([]string, len(row))
	for t, i := range row {
		targets[i] = t
	}
	return targets, true, nil
}

type deltaRecorder struct {
	runs    *[]string
	skipWar *[]bool
	failN   *int // fail this many calls before succeeding
	failOn  *int // counts down calls; the call that takes it to 0 fails
}

func (d deltaRecorder) HandleAction(_ context.Context, a domain.KarmaAction) (domain.KarmaResult, error) {
	if d.failN != nil && *d.failN > 0 {
		*d.failN--
		return domain.KarmaResult{}, errors.New("dynamo down")
	}
	if d.failOn != nil {
		if *d.failOn--; *d.failOn == 0 {
			return domain.KarmaResult{}, errors.New("dynamo down")
		}
	}
	*d.runs = append(*d.runs, a.TargetUserID+" "+a.SymbolRun)
	if d.skipWar != nil {
		*d.skipWar = append(*d.skipWar, a.SkipWar)
	}
	return domain.KarmaResult{ShouldPersist: true, Message: "applied"}, nil
}

// failingStore makes the karma-message target calls fail.
type failingStore struct {
	memReactionState
	failRecord, failLookup bool
}

func (f failingStore) RecordKarmaTargets(ctx context.Context, team, ch, ts string, targets []string) error {
	if f.failRecord {
		return errors.New("dynamo down")
	}
	return f.memReactionState.RecordKarmaTargets(ctx, team, ch, ts, targets)
}

func (f failingStore) KarmaTargets(ctx context.Context, team, ch, ts string) ([]string, bool, error) {
	if f.failLookup {
		return nil, false, errors.New("dynamo down")
	}
	return f.memReactionState.KarmaTargets(ctx, team, ch, ts)
}

// postKarma sends a typed karma message from U2 at ts and returns the HTTP status.
func postKarma(p *EventsProcessor, ts, text string) int {
	body := []byte(`{"type":"event_callback","team_id":"T1",
		"authorizations":[{"user_id":"UBOT","is_bot":true}],
		"event":{"type":"app_mention","user":"U2","text":"<@UBOT> ` + text + `","channel":"C1","ts":"` + ts + `","event_ts":"` + ts + `"}}`)
	req := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
	addSlackSignatureHeaders(req, "secret", body)
	rec := httptest.NewRecorder()
	serveEvent(p, rec, req)
	return rec.Code
}

// reactAt sends a reaction event on the message at ts (authored by U2) and returns the HTTP status.
func reactAt(p *EventsProcessor, kind, ts, reactor, emoji string, headers ...string) int {
	body := []byte(strings.Replace(string(reactionEvent(kind, reactor, "U2", emoji)), `"ts":"100.1"`, `"ts":"`+ts+`"`, 1))
	req := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
	addSlackSignatureHeaders(req, "secret", body)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	serveEvent(p, rec, req)
	return rec.Code
}

// mutableTiers lets a test remap emojis between events.
type mutableTiers struct{ m map[string]int }

func (t *mutableTiers) ReactionTiers(context.Context, string, string) (map[string]int, error) {
	return t.m, nil
}

type failingWeb struct{}

func (f *failingWeb) PostMessage(context.Context, string, string, string, string) error {
	return errors.New("rate_limited")
}

// sendReaction posts a signed reaction event and returns the HTTP status.
func sendReaction(t *testing.T, p *EventsProcessor, kind, reactor, author, emoji string, headers ...string) int {
	t.Helper()
	body := reactionEvent(kind, reactor, author, emoji)
	req := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
	addSlackSignatureHeaders(req, "secret", body)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	serveEvent(p, rec, req)
	return rec.Code
}

func reactionEvent(kind, reactor, author, emoji string) []byte {
	return []byte(`{"type":"event_callback","team_id":"T1",
		"authorizations":[{"user_id":"UBOT","is_bot":true}],
		"event":{"type":"` + kind + `","user":"` + reactor + `","reaction":"` + emoji + `","item_user":"` + author + `",
		"item":{"type":"message","channel":"C1","ts":"100.1"},"event_ts":"200.2"}}`)
}

func TestReactionKarmaHighestTierAndUndo(t *testing.T) {
	var runs []string
	web := &fakeWebClient{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, web).WithReactions(defaultTiers{}, memReactionState{}, 5)

	send := func(kind, reactor, author, emoji string) {
		body := reactionEvent(kind, reactor, author, emoji)
		req := httptest.NewRequest(http.MethodPost, "/slack/events", bytes.NewReader(body))
		addSlackSignatureHeaders(req, "secret", body)
		rec := httptest.NewRecorder()
		serveEvent(p, rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d", kind, emoji, rec.Code)
		}
	}

	send("reaction_added", "U1", "U2", "clap")              // +1
	send("reaction_added", "U1", "U2", "fire::skin-tone-2") // tier 4 now highest: +3 more
	send("reaction_added", "U1", "U2", "star")              // below 4: nothing
	send("reaction_added", "U1", "U2", "wastebasket")       // 4 - 5 = -1: -5
	send("reaction_removed", "U1", "U2", "wastebasket")     // back to 4: +5, silent
	send("reaction_added", "U2", "U2", "trophy")            // self-reaction: ignored
	send("reaction_added", "U1", "UBOT", "trophy")          // reacting to the bot: ignored
	send("reaction_added", "U1", "U2", "tada")              // not a tier emoji: ignored

	want := []string{"U2 ++", "U2 ++++", "U2 ------", "U2 ++++++"}
	if strings.Join(runs, ",") != strings.Join(want, ",") {
		t.Fatalf("karma runs = %v, want %v", runs, want)
	}
	// Only the three additions that changed the award reply, in the message's thread.
	if len(web.posts) != 3 {
		t.Fatalf("expected 3 thread replies, got %d", len(web.posts))
	}
	for _, post := range web.posts {
		if post.threadTS != "100.1" {
			t.Fatalf("reply should thread on the reacted message, got %q", post.threadTS)
		}
	}
}

func TestReactionsOnTypedKarmaCreditTheMentionedPeople(t *testing.T) {
	var runs []string
	web := &fakeWebClient{}
	team := &fakeUserGroupLister{ids: []string{"U1", "U2", "U3", "U5", "U3"}}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, team, web).WithReactions(defaultTiers{}, memReactionState{}, 5)

	post := func(ts, text string) {
		if code := postKarma(p, ts, text); code != http.StatusOK {
			t.Fatalf("post %q: status %d", text, code)
		}
	}
	react := func(kind, ts, reactor, emoji string) {
		if code := reactAt(p, kind, ts, reactor, emoji); code != http.StatusOK {
			t.Fatalf("%s %s: status %d", kind, emoji, code)
		}
	}

	post("100.1", "<@U3> -- <@U4> --") // U2 docks U3 and U4
	post("100.2", "<!subteam^S1|@team> ++")
	runs, web.posts = nil, nil

	react("reaction_added", "100.1", "U1", "fire")   // emojis keep their meaning: +4 to each mentioned person
	react("reaction_added", "100.1", "U3", "clap")   // a mentioned person can't credit themselves: U4 only
	react("reaction_added", "100.1", "U2", "trophy") // the poster reacting to their own message: ignored
	react("reaction_added", "100.2", "U1", "fire")   // user-group award: its members (poster included), minus the reactor
	react("reaction_added", "100.9", "U1", "clap")   // ordinary message: the author, as before
	react("reaction_removed", "100.1", "U1", "fire") // removal takes it back from the same people
	react("reaction_removed", "100.1", "U3", "clap") // and still skips the reactor

	want := "U3 +++++,U4 +++++,U4 ++,U2 +++++,U3 +++++,U5 +++++,U2 ++,U3 -----,U4 -----,U4 --"
	if got := strings.Join(runs, ","); got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
	if len(web.posts) != 4 || web.posts[0].text != "applied\napplied" {
		t.Fatalf("expected one combined reply per award, got %+v", web.posts)
	}
}

func TestReactionPartialFailureReversesAndRetriesCleanly(t *testing.T) {
	var runs []string
	failOn := -1 // disarmed while the typed message is posted
	state := memReactionState{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs, failOn: &failOn}, nil, nil, &fakeWebClient{}).WithReactions(defaultTiers{}, state, 5)

	if code := postKarma(p, "100.1", "<@U3> ++ <@U4> ++"); code != http.StatusOK {
		t.Fatalf("post: status %d", code)
	}
	runs = nil
	failOn = 2 // now the reaction's second target fails

	if code := reactAt(p, "reaction_added", "100.1", "U1", "fire"); code != http.StatusInternalServerError {
		t.Fatalf("a failed award should ask Slack to retry, got %d", code)
	}
	if got := strings.Join(runs, ","); got != "U3 +++++,U3 -----" {
		t.Fatalf("the first target's karma should be reversed, got %s", got)
	}
	if len(state["C1100.1U1"]) != 0 {
		t.Fatalf("reaction state should be rolled back, got %v", state["C1100.1U1"])
	}

	runs = nil
	if code := reactAt(p, "reaction_added", "100.1", "U1", "fire", "X-Slack-Retry-Num", "1", "X-Slack-Retry-Reason", "http_error"); code != http.StatusOK {
		t.Fatalf("retry status %d", code)
	}
	reactAt(p, "reaction_removed", "100.1", "U1", "fire")
	if got := strings.Join(runs, ","); got != "U3 +++++,U4 +++++,U3 -----,U4 -----" {
		t.Fatalf("retry should credit everyone once and removal take it all back, got %s", got)
	}
}

func TestKarmaMessageStoreFailuresAreSafeToRetry(t *testing.T) {
	var runs []string
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, failingStore{memReactionState: memReactionState{}, failRecord: true}, 5)
	if code := postKarma(p, "100.1", "<@U3> ++"); code != http.StatusInternalServerError || len(runs) != 0 {
		t.Fatalf("a failed record must apply no karma and ask for a retry: code %d runs %v", code, runs)
	}

	state := memReactionState{}
	p = NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, failingStore{memReactionState: state, failLookup: true}, 5)
	if code := reactAt(p, "reaction_added", "100.1", "U1", "fire"); code != http.StatusInternalServerError || len(runs) != 0 {
		t.Fatalf("a failed lookup must apply no karma and ask for a retry: code %d runs %v", code, runs)
	}
	if len(state["C1100.1U1"]) != 0 {
		t.Fatalf("reaction state should be rolled back, got %v", state["C1100.1U1"])
	}
}

type memOverrides struct {
	channel, workspace                   domain.TierOverrides
	channelMentions, workspaceMentions   string
	channelReactions, workspaceReactions string
	reactionsErr                         error
}

func (m *memOverrides) GetReactionKarma(context.Context, string, string) (string, string, error) {
	return m.channelReactions, m.workspaceReactions, m.reactionsErr
}

func (m *memOverrides) SetReactionKarma(_ context.Context, _, _ string, workspace bool, _, choice string) error {
	if workspace {
		m.workspaceReactions = choice
	} else {
		m.channelReactions = choice
	}
	return nil
}

func (m *memOverrides) GetMentionKarma(context.Context, string, string) (string, string, error) {
	return m.channelMentions, m.workspaceMentions, nil
}

func (m *memOverrides) SetMentionKarma(_ context.Context, _, _ string, workspace bool, _, choice string) error {
	if workspace {
		m.workspaceMentions = choice
	} else {
		m.channelMentions = choice
	}
	return nil
}

func (m *memOverrides) GetReactionOverrides(context.Context, string, string) (domain.TierOverrides, domain.TierOverrides, error) {
	return m.channel, m.workspace, nil
}

func (m *memOverrides) SetReactionOverrides(_ context.Context, _, _ string, workspace bool, _ string, o domain.TierOverrides) error {
	if workspace {
		m.workspace = o
	} else {
		m.channel = o
	}
	return nil
}

func TestReactionSettingsSetTierAndReset(t *testing.T) {
	store := &memOverrides{}
	s := NewReactionSettingsService(store)
	ctx := context.Background()

	if _, err := s.SetTier(ctx, "T1", "C1", true, "U1", "3", []string{":partyparrot:"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTier(ctx, "T1", "C1", false, "U1", "5", []string{":partyparrot:"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetTier(ctx, "T1", "C1", false, "U1", "-2", []string{":partyparrot:", ":meh:"}); err != nil {
		t.Fatal(err)
	}
	tiers, _ := s.ReactionTiers(ctx, "T1", "C1")
	if tiers["partyparrot"] != -2 || tiers["meh"] != -2 {
		t.Fatalf("channel override should win and move the emoji, got %v", tiers)
	}
	if _, ok := store.channel[5]; ok {
		t.Fatalf("moving the only emoji out of a tier should drop the tier override, got %v", store.channel)
	}

	for _, bad := range [][]string{{"0", ":x:"}, {"6", ":x:"}, {"3"}, {"3", "<script>"}} {
		if _, err := s.SetTier(ctx, "T1", "C1", false, "U1", bad[0], bad[1:]); err == nil {
			t.Fatalf("SetTier(%v) should fail", bad)
		}
	}

	if _, err := s.Reset(ctx, "T1", "C1", false, "U1"); err != nil {
		t.Fatal(err)
	}
	tiers, _ = s.ReactionTiers(ctx, "T1", "C1")
	if tiers["partyparrot"] != 3 {
		t.Fatalf("after channel reset the workspace tier should apply, got %v", tiers)
	}
}

func TestSettingsEmojiCommandRouting(t *testing.T) {
	store := &memOverrides{}
	p := NewCommandsProcessor(fakeLeaderboardService{}, fakeSettingsCommandService{}, "test").
		WithReactionSettings(NewReactionSettingsService(store))

	run := func(text string) string {
		body := []byte("team_id=T1&channel_id=C1&user_id=U1&command=%2Fplusplus-settings&text=" + text)
		req := httptest.NewRequest(http.MethodPost, "/slack/commands", bytes.NewReader(body))
		addSignedHeaders(req, "secret", body)
		rec := httptest.NewRecorder()
		serveCommand(p, rec, req)
		return rec.Body.String()
	}

	if out := run("emoji"); !strings.Contains(out, ":trophy:") {
		t.Fatalf("emoji should list the current map, got %s", out)
	}
	run("emoji+workspace+4+%3Ahotdog%3A")
	if store.workspace[4][0] != "hotdog" {
		t.Fatalf("workspace tier not saved: %v", store.workspace)
	}
	if out := run("emoji+9+%3Ax%3A"); !strings.Contains(out, "tier must be") {
		t.Fatalf("bad tier should explain, got %s", out)
	}
}

func TestReactionUndoUsesStoredTierAfterRemap(t *testing.T) {
	var runs []string
	tiers := &mutableTiers{m: domain.ResolveReactionTiers()}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).WithReactions(tiers, memReactionState{}, 5)

	sendReaction(t, p, "reaction_added", "U1", "U2", "fire") // +4
	tiers.m = domain.ResolveReactionTiers(domain.TierOverrides{-5: {"fire"}})
	sendReaction(t, p, "reaction_removed", "U1", "U2", "fire")                 // must undo the +4, not "remove -5"
	tiers.m = domain.ResolveReactionTiers(domain.TierOverrides{4: {"rocket"}}) // fire unmapped
	sendReaction(t, p, "reaction_added", "U1", "U2", "fire")                   // ignored now

	if strings.Join(runs, ",") != "U2 +++++,U2 -----" {
		t.Fatalf("remap must not mint karma, got %v", runs)
	}
}

func TestReactionKarmaOffIgnoresNewReactionsButStillUndoesOldOnes(t *testing.T) {
	var runs []string
	store := &memOverrides{}
	settings := NewReactionSettingsService(store)
	web := &fakeWebClient{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, web).WithReactions(settings, memReactionState{}, 5)
	ctx := context.Background()

	sendReaction(t, p, "reaction_added", "U1", "U2", "fire") // +4 while on
	if _, err := settings.SetReactionKarma(ctx, "T1", "C1", true, "U9", "off"); err != nil {
		t.Fatal(err)
	}
	posted := len(web.posts)
	sendReaction(t, p, "reaction_added", "U3", "U2", "trophy") // off: ignored, no reply
	sendReaction(t, p, "reaction_removed", "U3", "U2", "trophy")
	sendReaction(t, p, "reaction_removed", "U1", "U2", "fire") // still takes the +4 back
	if strings.Join(runs, ",") != "U2 +++++,U2 -----" || len(web.posts) != posted {
		t.Fatalf("off should ignore new reactions and stay quiet, got %v and %d new posts", runs, len(web.posts)-posted)
	}

	if _, err := settings.SetReactionKarma(ctx, "T1", "C1", false, "U9", "on"); err != nil { // the channel wins
		t.Fatal(err)
	}
	sendReaction(t, p, "reaction_added", "U3", "U2", "clap")
	if len(runs) != 3 {
		t.Fatalf("a channel that turned reactions back on should give karma, got %v", runs)
	}
	if _, err := settings.SetReactionKarma(ctx, "T1", "C1", false, "U9", "maybe"); err == nil {
		t.Fatal("a made-up choice should be refused")
	}
	settings.WithAdminCheck(fakeAdmins{})
	if _, err := settings.SetReactionKarma(ctx, "T1", "C1", true, "U9", "on"); err == nil {
		t.Fatal("only admins change the workspace setting")
	}
	store.channelReactions = "off"
	if out, _ := settings.Describe(ctx, "T1", "C1"); out != domain.ReactionKarmaOffSummary {
		t.Fatalf("the summary should say reactions are off, got %q", out)
	}
}

func TestReactionKarmaSwitchReadFailureGivesNothingAndIsRetried(t *testing.T) {
	var runs []string
	store := &memOverrides{reactionsErr: errors.New("dynamo down")}
	state := memReactionState{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).WithReactions(NewReactionSettingsService(store), state, 5)

	if code := sendReaction(t, p, "reaction_added", "U1", "U2", "fire"); code != http.StatusInternalServerError || len(runs) != 0 || len(state) != 0 {
		t.Fatalf("an unreadable switch should fail the event untouched, got %d, karma %v, state %v", code, runs, state)
	}
	store.reactionsErr = nil
	if sendReaction(t, p, "reaction_added", "U1", "U2", "fire"); len(runs) != 1 { // Slack's retry
		t.Fatalf("the retry should give the karma once, got %v", runs)
	}
}

func TestSettingsPanelLoadsEachSwitchSeparately(t *testing.T) {
	store := &memOverrides{channelReactions: "off", workspaceMentions: "on"}
	panel, err := loadSettingsPanel(context.Background(), &recordingSettings{}, NewReactionSettingsService(store), "T1", "C1", "test", "1")
	if err != nil || panel.reactionKarma != "off" || panel.mentionKarma != "on" || panel.emojiSummary != domain.ReactionKarmaOffSummary {
		t.Fatalf("panel = reactions %q mentions %q summary %q err %v", panel.reactionKarma, panel.mentionKarma, panel.emojiSummary, err)
	}
	store.reactionsErr = errors.New("dynamo down")
	if panel, err = loadSettingsPanel(context.Background(), &recordingSettings{}, NewReactionSettingsService(store), "T1", "C1", "test", "1"); err != nil || panel.reactionKarma != "" || panel.mentionKarma != "on" {
		t.Fatalf("an unreadable switch should only drop its own control, got reactions %q mentions %q err %v", panel.reactionKarma, panel.mentionKarma, err)
	}
}

func TestReactionDeltasStayWithinLowCap(t *testing.T) {
	var runs []string
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).WithReactions(defaultTiers{}, memReactionState{}, 3)

	sendReaction(t, p, "reaction_added", "U1", "U2", "trophy")   // clamped to +3
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")     // below 3: nothing
	sendReaction(t, p, "reaction_removed", "U1", "U2", "trophy") // 3 -> 1: -2
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap")   // 1 -> 0: -1

	net := 0
	for _, r := range runs {
		n := len(strings.Fields(r)[1]) - 1
		if n > 3 {
			t.Fatalf("delta %d exceeds the cap: %v", n, runs)
		}
		if strings.Contains(r, "-") {
			n = -n
		}
		net += n
	}
	if net != 0 {
		t.Fatalf("add then remove must net to zero, got %d from %v", net, runs)
	}
}

func TestReactionStateRestoredWhenKarmaFails(t *testing.T) {
	var runs []string
	fail := 1
	state := memReactionState{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs, failN: &fail}, nil, nil, &fakeWebClient{}).WithReactions(defaultTiers{}, state, 5)

	if code := sendReaction(t, p, "reaction_added", "U1", "U2", "fire"); code != http.StatusInternalServerError {
		t.Fatalf("karma failure should ask Slack to retry, got %d", code)
	}
	if len(state["C1100.1U1"]) != 0 {
		t.Fatalf("state should be rolled back, got %v", state)
	}
	if code := sendReaction(t, p, "reaction_added", "U1", "U2", "fire", "X-Slack-Retry-Num", "1", "X-Slack-Retry-Reason", "http_error"); code != http.StatusOK {
		t.Fatalf("retry status %d", code)
	}
	if strings.Join(runs, ",") != "U2 +++++" {
		t.Fatalf("retry should apply the karma once, got %v", runs)
	}
}

func TestReactionTimeoutRetryIsIgnored(t *testing.T) {
	var runs []string
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).WithReactions(defaultTiers{}, memReactionState{}, 5)
	if code := sendReaction(t, p, "reaction_added", "U1", "U2", "fire", "X-Slack-Retry-Num", "1", "X-Slack-Retry-Reason", "http_timeout"); code != http.StatusOK || len(runs) != 0 {
		t.Fatalf("timeout retry must be acked without reprocessing: code %d runs %v", code, runs)
	}
}

func TestReactionReplyFailureKeepsKarmaAndAcks(t *testing.T) {
	var runs []string
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &failingWeb{}).WithReactions(defaultTiers{}, memReactionState{}, 5)
	if code := sendReaction(t, p, "reaction_added", "U1", "U2", "fire"); code != http.StatusOK || len(runs) != 1 {
		t.Fatalf("a failed reply should not fail the event: code %d runs %v", code, runs)
	}
}

func TestReactionUpgradesAndRemovalsSkipKarmaWar(t *testing.T) {
	var runs []string
	var skip []bool
	p := NewEventsProcessor(deltaRecorder{runs: &runs, skipWar: &skip}, nil, nil, &fakeWebClient{}).WithReactions(defaultTiers{}, memReactionState{}, 5)
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")     // first hit: counts for war detection
	sendReaction(t, p, "reaction_added", "U1", "U2", "trophy")   // upgrade
	sendReaction(t, p, "reaction_removed", "U1", "U2", "trophy") // removal
	if len(skip) != 3 || skip[0] || !skip[1] || !skip[2] {
		t.Fatalf("SkipWar = %v, want [false true true]", skip)
	}
}

func TestReactionsOnGroupKarma(t *testing.T) {
	var runs []string
	var skip []bool
	team := &fakeUserGroupLister{ids: []string{"U3", "U4", "U5"}}
	p := NewEventsProcessor(deltaRecorder{runs: &runs, skipWar: &skip}, nil, team, &fakeWebClient{}).WithReactions(defaultTiers{}, memReactionState{}, 5)

	if code := postKarma(p, "100.1", "<@U3> ++ <!subteam^S1|@team> ++"); code != http.StatusOK {
		t.Fatalf("post: status %d", code)
	}
	team.err = errors.New("usergroups down")
	if code := postKarma(p, "100.2", "<!subteam^S1|@team> ++"); code != http.StatusOK {
		t.Fatalf("post: status %d", code)
	}
	runs, skip = nil, nil

	reactAt(p, "reaction_added", "100.1", "U1", "clap")   // U3 is mentioned and in the group: credited once
	reactAt(p, "reaction_removed", "100.1", "U1", "clap") // removal takes it back from the same people
	reactAt(p, "reaction_added", "100.2", "U1", "clap")   // group failed to load: nobody, not the poster

	want := "U3 ++,U4 ++,U5 ++,U3 --,U4 --,U5 --"
	if got := strings.Join(runs, ","); got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
	for i, s := range skip {
		if !s {
			t.Fatalf("a reaction crediting several people must not count as a karma-war burst (call %d)", i)
		}
	}
}

type fakeAdmins map[string]bool

func (f fakeAdmins) IsWorkspaceAdmin(_ context.Context, _, user string) (bool, error) {
	return f[user], nil
}

func TestWorkspaceEmojiChangesNeedAdmin(t *testing.T) {
	store := &memOverrides{}
	s := NewReactionSettingsService(store).WithAdminCheck(fakeAdmins{"UADMIN": true})
	ctx := context.Background()

	var input *InputError
	if _, err := s.SetTier(ctx, "T1", "C1", true, "UGUEST", "5", []string{":x:"}); !errors.As(err, &input) {
		t.Fatalf("non-admin workspace edit should be refused, got %v", err)
	}
	if _, err := s.Reset(ctx, "T1", "C1", true, "UGUEST"); !errors.As(err, &input) {
		t.Fatalf("non-admin workspace reset should be refused, got %v", err)
	}
	if _, err := s.SetTier(ctx, "T1", "C1", false, "UGUEST", "5", []string{":x:"}); err != nil {
		t.Fatalf("anyone can change a channel's emojis: %v", err)
	}
	if _, err := s.SetTier(ctx, "T1", "C1", true, "UADMIN", "5", []string{":x:"}); err != nil {
		t.Fatalf("admin workspace edit: %v", err)
	}
}

type brokenOverrides struct{ memOverrides }

func (b *brokenOverrides) SetReactionOverrides(context.Context, string, string, bool, string, domain.TierOverrides) error {
	return errors.New("ProvisionedThroughputExceededException: internal detail")
}

func TestEmojiCommandBranchesAndErrors(t *testing.T) {
	run := func(p *CommandsProcessor, text string) string {
		body := []byte("team_id=T1&channel_id=C1&user_id=U1&command=%2Fplusplus-settings&text=" + text)
		req := httptest.NewRequest(http.MethodPost, "/slack/commands", bytes.NewReader(body))
		addSignedHeaders(req, "secret", body)
		rec := httptest.NewRecorder()
		serveCommand(p, rec, req)
		return rec.Body.String()
	}
	newP := func(store ReactionOverridesStore) *CommandsProcessor {
		return NewCommandsProcessor(fakeLeaderboardService{}, fakeSettingsCommandService{}, "test").
			WithReactionSettings(NewReactionSettingsService(store))
	}

	store := &memOverrides{workspace: domain.TierOverrides{3: {"x"}}}
	p := newP(store)
	if out := run(p, "emoji+workspace+reset"); !strings.Contains(out, "reset") || len(store.workspace) != 0 {
		t.Fatalf("workspace reset: %s %v", out, store.workspace)
	}
	if out := run(p, "emoji+workspace"); !strings.Contains(out, "PlusPlus help") {
		t.Fatalf("bare `emoji workspace` should show usage, got %s", out)
	}

	broken := newP(&brokenOverrides{})
	out := run(broken, "emoji+3+%3Ax%3A")
	if strings.Contains(out, "Provisioned") || strings.Contains(out, "Example") || !strings.Contains(out, "try again") {
		t.Fatalf("storage errors should be generic, got %s", out)
	}

	noReactions := NewCommandsProcessor(fakeLeaderboardService{}, fakeSettingsCommandService{}, "test")
	if out := run(noReactions, "emoji"); !strings.Contains(out, "PlusPlus help") {
		t.Fatalf("emoji without reaction support should show usage, got %s", out)
	}
}

func TestSettingsPanelShowsKarmaReactions(t *testing.T) {
	run := func(p *CommandsProcessor) string {
		body := []byte("team_id=T1&channel_id=C1&user_id=U1&command=%2Fplusplus-settings&text=")
		req := httptest.NewRequest(http.MethodPost, "/slack/commands", bytes.NewReader(body))
		addSignedHeaders(req, "secret", body)
		rec := httptest.NewRecorder()
		serveCommand(p, rec, req)
		return rec.Body.String()
	}
	base := func() *CommandsProcessor {
		return NewCommandsProcessor(fakeLeaderboardService{}, fakeSettingsCommandService{}, "test")
	}

	withReactions := run(base().WithReactionSettings(NewReactionSettingsService(&memOverrides{channel: domain.TierOverrides{3: {"partyparrot"}}})))
	for _, want := range []string{"snark_level_select", "Karma reactions", ":partyparrot:", ":trophy:", "/plusplus-settings emoji"} {
		if !strings.Contains(withReactions, want) {
			t.Fatalf("settings panel should include %q, got %s", want, withReactions)
		}
	}

	broken := run(base().WithReactionSettings(NewReactionSettingsService(&failingGetOverrides{})))
	if !strings.Contains(broken, "snark_level_select") || strings.Contains(broken, "Karma reactions") {
		t.Fatalf("panel should still render without the emoji section when it can't load, got %s", broken)
	}
}

type failingGetOverrides struct{ memOverrides }

func (f *failingGetOverrides) GetReactionOverrides(context.Context, string, string) (domain.TierOverrides, domain.TierOverrides, error) {
	return nil, nil, errors.New("dynamo down")
}

func TestReactionTogglingStaysQuiet(t *testing.T) {
	var runs []string
	var skip []bool
	web := &fakeWebClient{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs, skipWar: &skip}, nil, nil, web).WithReactions(defaultTiers{}, memReactionState{}, 5)
	now := time.Unix(1000, 0)
	p.replyCooldown.now = func() time.Time { return now }

	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")   // +1: reply
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap") // removals are always silent
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")   // toggled back: karma moves, no reply
	sendReaction(t, p, "reaction_added", "U3", "U2", "clap")   // someone else's reaction still replies
	sendReaction(t, p, "reaction_added", "U1", "U2", "fire")   // an upgrade is a new award: reply
	now = now.Add(reactionReplyCooldown)
	sendReaction(t, p, "reaction_removed", "U1", "U2", "fire")
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap")
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap") // window over: a reply and a war interaction again

	if got, want := strings.Join(runs, ","), "U2 ++,U2 --,U2 ++,U2 ++,U2 ++++,U2 ----,U2 --,U2 ++"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
	if len(web.posts) != 4 {
		t.Fatalf("expected 4 replies, got %d", len(web.posts))
	}
	if want := []bool{false, true, true, false, true, true, true, false}; fmt.Sprint(skip) != fmt.Sprint(want) {
		t.Fatalf("SkipWar = %v, want %v", skip, want)
	}
}

func TestReactionCooldownKeysOnTheChangeNotTheTotal(t *testing.T) {
	var runs []string
	web := &fakeWebClient{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, web).WithReactions(defaultTiers{}, memReactionState{}, 5)

	sendReaction(t, p, "reaction_added", "U1", "U2", "raised_hands") // 0 -> 2: reply
	sendReaction(t, p, "reaction_added", "U1", "U2", "fire")         // 2 -> 4: reply
	sendReaction(t, p, "reaction_added", "U1", "U2", "-1")           // 4 -> 2: a downvote back to an answered total still replies
	sendReaction(t, p, "reaction_removed", "U1", "U2", "-1")
	sendReaction(t, p, "reaction_added", "U1", "U2", "-1") // the same change again: quiet

	if got, want := strings.Join(runs, ","), "U2 +++,U2 +++,U2 ---,U2 +++,U2 ---"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
	if len(web.posts) != 3 {
		t.Fatalf("expected 3 replies, got %d", len(web.posts))
	}
}

func TestReactionReplyFailureDoesNotStartCooldown(t *testing.T) {
	var runs []string
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &failingWeb{}).WithReactions(defaultTiers{}, memReactionState{}, 5)
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")
	if len(p.replyCooldown.until) != 0 {
		t.Fatalf("a reply that never posted must not silence the next one")
	}
}

func TestReplyCooldownEvictsWhenFull(t *testing.T) {
	now := time.Unix(1000, 0)
	c := newReplyCooldown(time.Minute)
	c.now = func() time.Time { return now }
	c.maxEntries = 2

	c.start("a")
	c.start("b")
	now = now.Add(time.Minute)
	c.start("c") // a and b expired: dropped to make room
	if len(c.until) != 1 || !c.active("c") {
		t.Fatalf("expired entries should be evicted first, got %v", c.until)
	}
	c.start("d")
	c.start("e") // full of live entries: start over
	if c.active("c") || c.active("d") || !c.active("e") {
		t.Fatalf("a cooldown full of live entries should clear, got %v", c.until)
	}
}

// fakeMentions is the mention karma switch plus the reacted message's text.
type fakeMentions struct {
	off        bool
	settingErr error
	text       string
	textErr    error
	reads      int
	reading    chan struct{} // if set, each read announces itself here, then waits for release
	release    chan struct{}
}

func (f *fakeMentions) MentionKarmaEnabled(context.Context, string, string) (bool, error) {
	return !f.off, f.settingErr
}

func (f *fakeMentions) MessageText(context.Context, string, string, string) (string, error) {
	f.reads++
	if f.reading != nil {
		f.reading <- struct{}{}
		<-f.release
	}
	return f.text, f.textErr
}

func TestReactionCreditsThePeopleAMessageMentions(t *testing.T) {
	cases := map[string]struct {
		mentions fakeMentions
		want     string
	}{
		"mentioned people, not the author":    {fakeMentions{text: "thanks <@U3> and <@U4|sam> <@U3>"}, "U3 ++,U4 ++"},
		"the reactor and the bot are skipped": {fakeMentions{text: "<@UBOT> look, <@U1> and <@U3> shipped it"}, "U3 ++"},
		"only the reactor is mentioned":       {fakeMentions{text: "nice one <@U1>"}, "U2 ++"},
		"nobody is mentioned":                 {fakeMentions{text: "shipped it"}, "U2 ++"},
		"the message can't be read":           {fakeMentions{textErr: errors.New("slack reactions.get failed: message_not_found")}, "U2 ++"},
		"mention karma is off":                {fakeMentions{off: true, text: "thanks <@U3>"}, "U2 ++"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var runs []string
			mentions := tc.mentions
			p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
				WithReactions(defaultTiers{}, memReactionState{}, 5).WithMentionKarma(&mentions, &mentions)
			if code := sendReaction(t, p, "reaction_added", "U1", "U2", "clap"); code != http.StatusOK {
				t.Fatalf("status %d", code)
			}
			if got := strings.Join(runs, ","); got != tc.want {
				t.Fatalf("karma runs = %s, want %s", got, tc.want)
			}
			if mentions.off && mentions.reads != 0 {
				t.Fatal("with mention karma off the message must not be read")
			}
		})
	}
}

// Rule 6: whoever a reactor's award went to is who a later change or removal goes to,
// whatever happened to the message or the setting in between.
func TestReactionRemovalTakesBackFromWhoeverWasCredited(t *testing.T) {
	var runs []string
	mentions := &fakeMentions{text: "thanks <@U3>"}
	state := memReactionState{}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, state, 5).WithMentionKarma(mentions, mentions)

	sendReaction(t, p, "reaction_added", "U1", "U2", "clap") // U3 +1
	mentions.text, mentions.off = "thanks <@U4>", true       // edited, and switched off
	sendReaction(t, p, "reaction_added", "U1", "U2", "fire") // upgrade to 4: U3 +3
	sendReaction(t, p, "reaction_removed", "U1", "U2", "fire")
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap")
	if got, want := strings.Join(runs, ","), "U3 ++,U3 ++++,U3 ----,U3 --"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
	if mentions.reads != 1 {
		t.Fatalf("the message should be read once per reactor, got %d", mentions.reads)
	}

	// Starting over is a new award: with the setting off it goes to the author, and so does its removal.
	runs = nil
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")
	mentions.off = false
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap")
	if got, want := strings.Join(runs, ","), "U2 ++,U2 --"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}

	// An award from before mention karma existed has no stored answer: it went to the author.
	runs = nil
	state["C1100.1U9"] = map[string]int{"clap": 1}
	sendReaction(t, p, "reaction_removed", "U9", "U2", "clap")
	if got, want := strings.Join(runs, ","), "U2 --"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
}

func TestTypedKarmaMessagesKeepTheirTargetsWithMentionKarma(t *testing.T) {
	var runs []string
	mentions := &fakeMentions{text: "should not be read"}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, memReactionState{}, 5).WithMentionKarma(mentions, mentions)
	postKarma(p, "100.1", "<@U3> ++")
	runs = nil
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")
	if got := strings.Join(runs, ","); got != "U3 ++" || mentions.reads != 0 {
		t.Fatalf("karma runs = %s with %d reads, want U3 ++ and no read", got, mentions.reads)
	}
}

func TestMentionKarmaSetting(t *testing.T) {
	store := &memOverrides{}
	s := NewReactionSettingsService(store).WithAdminCheck(fakeAdmins{"UADMIN": true})
	ctx := context.Background()
	enabled := func() bool {
		on, err := s.MentionKarmaEnabled(ctx, "T1", "C1")
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	set := func(workspace bool, user, choice string) error {
		_, err := s.SetMentionKarma(ctx, "T1", "C1", workspace, user, choice)
		return err
	}

	if !enabled() {
		t.Fatal("mention karma should start on")
	}
	var input *InputError
	if err := set(true, "UGUEST", "off"); !errors.As(err, &input) || !enabled() {
		t.Fatalf("a non-admin can't switch the workspace, got %v", err)
	}
	if err := set(false, "UGUEST", "sometimes"); !errors.As(err, &input) {
		t.Fatalf("a bad choice should be refused, got %v", err)
	}
	if err := set(true, "UADMIN", "off"); err != nil || enabled() {
		t.Fatalf("admin workspace off: err %v, enabled %v", err, enabled())
	}
	if err := set(false, "UGUEST", "on"); err != nil || !enabled() {
		t.Fatalf("a channel's choice should win over the workspace's: err %v", err)
	}
	if err := set(false, "UGUEST", "default"); err != nil || enabled() || store.channelMentions != "" {
		t.Fatalf("default should follow the workspace again: err %v, stored %q", err, store.channelMentions)
	}
}

func TestMentionTargetsAreCapped(t *testing.T) {
	var text strings.Builder
	for i := 0; i < maxGroupMembers+10; i++ {
		fmt.Fprintf(&text, "<@U%d> ", 1000+i)
	}
	if got := len(mentionTargets(text.String(), "U2", "U1", "UBOT")); got != maxGroupMembers {
		t.Fatalf("%d targets, want the cap of %d", got, maxGroupMembers)
	}
}

// A failure while working out who to credit undoes the reaction, so Slack's retry
// starts clean and the karma lands once.
func TestMentionKarmaFailuresAreSafeToRetry(t *testing.T) {
	for name, breakIt := range map[string]func(*fakeMentions, *failingStore){
		"the setting can't be read":     func(m *fakeMentions, _ *failingStore) { m.settingErr = errors.New("dynamo down") },
		"the targets can't be recorded": func(_ *fakeMentions, s *failingStore) { s.failRecord = true },
	} {
		t.Run(name, func(t *testing.T) {
			var runs []string
			mentions := &fakeMentions{text: "thanks <@U3>"}
			store := &failingStore{memReactionState: memReactionState{}}
			breakIt(mentions, store)
			p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
				WithReactions(defaultTiers{}, store, 5).WithMentionKarma(mentions, mentions)

			if code := sendReaction(t, p, "reaction_added", "U1", "U2", "clap"); code != http.StatusInternalServerError {
				t.Fatalf("status %d, want 500 so Slack retries", code)
			}
			if len(runs) != 0 || len(store.memReactionState["C1100.1U1"]) != 0 {
				t.Fatalf("nothing should be kept: runs %v, state %v", runs, store.memReactionState["C1100.1U1"])
			}
			mentions.settingErr, store.failRecord = nil, false
			sendReaction(t, p, "reaction_added", "U1", "U2", "clap")
			sendReaction(t, p, "reaction_added", "U1", "U2", "clap") // a duplicate delivery
			if got := strings.Join(runs, ","); got != "U3 ++" {
				t.Fatalf("karma runs = %s, want U3 ++ once", got)
			}
		})
	}
}

// A second emoji from the same person, added while the first is still reading the
// message, waits its turn and goes to the same people.
func TestQuickSecondReactionGoesToTheSamePeople(t *testing.T) {
	var runs []string
	mentions := &fakeMentions{text: "thanks <@U3>", reading: make(chan struct{}), release: make(chan struct{})}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, memReactionState{}, 5).WithMentionKarma(mentions, mentions)

	done := make(chan struct{}, 2)
	go func() { sendReaction(t, p, "reaction_added", "U1", "U2", "clap"); done <- struct{}{} }()
	<-mentions.reading // the first reaction is now reading the message
	go func() { sendReaction(t, p, "reaction_added", "U1", "U2", "fire"); done <- struct{}{} }()
	time.Sleep(50 * time.Millisecond) // give the second a chance to jump ahead, if it could
	close(mentions.release)
	<-done
	<-done

	if got, want := strings.Join(runs, ","), "U3 ++,U3 ++++"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
}

// Being mentioned can't cost you karma: what a reaction takes away comes from the author.
func TestNegativeReactionsOnMentionMessagesHitTheAuthor(t *testing.T) {
	var runs []string
	mentions := &fakeMentions{text: "thanks <@U3>"}
	p := NewEventsProcessor(deltaRecorder{runs: &runs}, nil, nil, &fakeWebClient{}).
		WithReactions(defaultTiers{}, memReactionState{}, 5).WithMentionKarma(mentions, mentions)

	sendReaction(t, p, "reaction_added", "U1", "U2", "-1")     // author -2
	sendReaction(t, p, "reaction_added", "U1", "U2", "clap")   // U3 +1
	sendReaction(t, p, "reaction_removed", "U1", "U2", "-1")   // author +2
	sendReaction(t, p, "reaction_removed", "U1", "U2", "clap") // U3 -1
	if got, want := strings.Join(runs, ","), "U2 ---,U3 ++,U2 +++,U3 --"; got != want {
		t.Fatalf("karma runs = %s, want %s", got, want)
	}
}
