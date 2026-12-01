package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"plusplus/internal/domain"
)

type LeaderboardService interface {
	HandleLeaderboard(ctx context.Context, request domain.LeaderboardRequest) (domain.KarmaResult, error)
}

type SettingsCommandService interface {
	SetReplyMode(ctx context.Context, teamID string, channelID string, actorUserID string, mode ReplyMode) (string, error)
	SetSnarkLevel(ctx context.Context, teamID string, channelID string, actorUserID string, level int) (string, error)
	GetChannelSettings(ctx context.Context, teamID string, channelID string) (ReplyMode, int, error)
}

// ReactionSettingsCommands edits the emoji -> karma tier maps and the reaction karma and
// mention karma switches.
type ReactionSettingsCommands interface {
	Describe(ctx context.Context, teamID, channelID string) (string, error)
	SetTier(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, tier string, emojis []string) (string, error)
	Reset(ctx context.Context, teamID, channelID string, workspace bool, actorUserID string) (string, error)
	MentionKarmaEnabled(ctx context.Context, teamID, channelID string) (bool, error)
	SetMentionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) (string, error)
	ReactionKarmaEnabled(ctx context.Context, teamID, channelID string) (bool, error)
	SetReactionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) (string, error)
}

type CommandsProcessor struct {
	leaderboard     LeaderboardService
	settingsService SettingsCommandService
	reactions       ReactionSettingsCommands
	version         string
}

// WithReactionSettings enables `/plusplus-settings emoji ...`, `reactions ...` and `mentions ...`.
func (p *CommandsProcessor) WithReactionSettings(reactions ReactionSettingsCommands) *CommandsProcessor {
	p.reactions = reactions
	return p
}

func NewCommandsProcessor(leaderboard LeaderboardService, settingsService SettingsCommandService, version string) *CommandsProcessor {
	return &CommandsProcessor{
		leaderboard:     leaderboard,
		settingsService: settingsService,
		version:         version,
	}
}

// HandleCommand handles one slash command. body has already passed VerifiedBody.
func (p *CommandsProcessor) HandleCommand(w http.ResponseWriter, r *http.Request, body []byte) {
	payload, err := parseSlashPayload(body)
	if err != nil {
		http.Error(w, "invalid command payload", http.StatusBadRequest)
		return
	}

	// ponytail: legacy names kept so self-hosted apps on the old manifest keep working.
	switch payload.Command {
	case "/plusplus-leaderboard", "/leaderboard":
		if payload.Text != "" {
			respondUsage(w, payload.Command)
			return
		}
		p.respondLeaderboard(w, r, payload)
	case "/plusplus-settings", "/settings":
		p.respondSettings(w, r, payload)
	default:
		respondUsage(w, payload.Command)
	}
}

// usageText answers "help" or unknown input on any command (Slack Marketplace requirement).
var usageText = fmt.Sprintf(
	"*PlusPlus help*\n"+
		"• First, invite the bot to the channel: `/invite @plusplus`\n"+
		"• Give karma: mention the bot and a teammate, e.g. `@plusplus @sam ++` (`--` docks karma)\n"+
		"• Several at once: `@plusplus @sam @alex ++` gives both the same, `@plusplus @sam ++ @alex --` gives each their own\n"+
		"• `/plusplus-leaderboard` — all-time karma leaderboard\n"+
		"• `/plusplus-settings` — interactive channel settings\n"+
		"• `/plusplus-settings reply_mode thread|channel` — where the bot replies\n"+
		"• `/plusplus-settings snark <%d–%d>` — how sassy the bot is\n"+
		"• React to a message to give its author karma: 👏 +1, 🙌 +2, ⭐ +3, 🔥 +4, 🏆 +5 (🙄 👎 🤡 💩 🗑️ take 1–5 away). On a `@plusplus @sam ++` message, sam gets it\n"+
		"• React to a message that mentions people and they get the karma instead of its author (reactions that take karma away still land on the author). `/plusplus-settings mentions [workspace] on|off|default` switches that for this channel; `workspace` is for admins\n"+
		"• Reactions too noisy? `/plusplus-settings reactions [workspace] on|off|default` switches reaction karma for this channel; `workspace` is for admins\n"+
		"• `/plusplus-settings emoji` — see this channel's karma reactions\n"+
		"• `/plusplus-settings emoji [workspace] <tier> :emoji:` — use your own emoji for a tier (-5 to 5); `workspace` is for admins\n"+
		"• `/plusplus-settings emoji [workspace] reset` — go back to the defaults\n"+
		"Questions or feedback? <https://pluspluskarma.dev/support.html|Get support> or email contact@pluspluskarma.dev",
	domain.MinSnarkLevel,
	domain.MaxSnarkLevel,
)

func respondUsage(w http.ResponseWriter, command string) {
	text := usageText
	if command == "/leaderboard" || command == "/settings" {
		text = strings.ReplaceAll(text, "/plusplus-", "/") // old manifest only registers the short names
	}
	writeJSON(w, http.StatusOK, MessageResponse{ResponseType: "ephemeral", Text: text})
}

func parseSlashPayload(body []byte) (SlashCommandPayload, error) {
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return SlashCommandPayload{}, err
	}

	return SlashCommandPayload{
		TeamID:      values.Get("team_id"),
		ChannelID:   values.Get("channel_id"),
		UserID:      values.Get("user_id"),
		Command:     values.Get("command"),
		Text:        strings.TrimSpace(values.Get("text")),
		ResponseURL: values.Get("response_url"),
		TriggerID:   values.Get("trigger_id"),
	}, nil
}

func (p *CommandsProcessor) respondLeaderboard(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload) {
	result, err := p.leaderboard.HandleLeaderboard(r.Context(), domain.LeaderboardRequest{
		TeamID: payload.TeamID,
	})
	if err != nil {
		slog.Error("build leaderboard failed", "team", payload.TeamID, "kind", payload.Command, "err", err)
		http.Error(w, "failed to build leaderboard", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, MessageResponse{
		ResponseType: "in_channel",
		Text:         result.Message,
	})
}

func (p *CommandsProcessor) respondSettings(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload) {
	parts := strings.Fields(payload.Text)
	if len(parts) == 0 {
		p.respondSettingsInteractive(w, r, payload)
		return
	}

	if len(parts) == 2 && parts[0] == "reply_mode" {
		p.respondReplyMode(w, r, payload, parts[1])
		return
	}

	if parts[0] == "emoji" && p.reactions != nil {
		p.respondEmoji(w, r, payload, parts[1:])
		return
	}

	if parts[0] == "mentions" && p.reactions != nil {
		p.respondSwitch(w, r, payload, parts[1:], p.reactions.MentionKarmaEnabled, p.reactions.SetMentionKarma,
			domain.FormatMentionKarmaStatus, domain.MentionKarmaExample, domain.MentionKarmaUnavailable)
		return
	}

	if parts[0] == "reactions" && p.reactions != nil {
		p.respondSwitch(w, r, payload, parts[1:], p.reactions.ReactionKarmaEnabled, p.reactions.SetReactionKarma,
			domain.FormatReactionKarmaStatus, domain.ReactionKarmaExample, domain.ReactionKarmaUnavailable)
		return
	}

	if len(parts) == 2 && parts[0] == "snark" {
		p.respondSnarkText(w, r, payload, parts[1])
		return
	}

	respondUsage(w, payload.Command)
}

func (p *CommandsProcessor) respondSettingsInteractive(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload) {
	panel, err := loadSettingsPanel(r.Context(), p.settingsService, p.reactions, payload.TeamID, payload.ChannelID, payload.Command, p.version)
	if err != nil {
		slog.Error("load settings failed", "team", payload.TeamID, "kind", payload.Command, "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, MessageResponse{
		ResponseType: "ephemeral",
		Text:         "Configure this channel's karma replies.",
		Blocks:       settingsBlocks(panel),
	})
}

func (p *CommandsProcessor) respondReplyMode(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload, modeArg string) {
	var mode ReplyMode
	switch modeArg {
	case string(ReplyModeThread):
		mode = ReplyModeThread
	case string(ReplyModeChannel):
		mode = ReplyModeChannel
	default:
		respondUsage(w, payload.Command)
		return
	}

	msg, err := p.settingsService.SetReplyMode(r.Context(), payload.TeamID, payload.ChannelID, payload.UserID, mode)
	if err != nil {
		slog.Error("update reply mode failed", "team", payload.TeamID, "kind", payload.Command, "err", err)
		http.Error(w, "failed to update settings", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, MessageResponse{
		ResponseType: "ephemeral",
		Text:         msg,
	})
}

func (p *CommandsProcessor) respondSnarkText(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload, levelArg string) {
	level, err := strconv.Atoi(levelArg)
	if err != nil {
		writeJSON(w, http.StatusOK, MessageResponse{
			ResponseType: "ephemeral",
			Text:         fmt.Sprintf("Invalid level. Use an integer %d–%d.", domain.MinSnarkLevel, domain.MaxSnarkLevel),
		})
		return
	}

	msg, err := p.settingsService.SetSnarkLevel(r.Context(), payload.TeamID, payload.ChannelID, payload.UserID, level)
	if err != nil {
		writeJSON(w, http.StatusOK, MessageResponse{
			ResponseType: "ephemeral",
			Text:         err.Error(),
		})
		return
	}

	writeJSON(w, http.StatusOK, MessageResponse{
		ResponseType: "ephemeral",
		Text:         msg,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload MessageResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// respondEmoji handles `/plusplus-settings emoji [workspace] [reset | <tier> :emoji: ...]`.
func (p *CommandsProcessor) respondEmoji(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload, args []string) {
	workspace := len(args) > 0 && args[0] == "workspace"
	if workspace {
		args = args[1:]
	}

	var msg string
	var err error
	switch {
	case len(args) == 0 && !workspace:
		msg, err = p.reactions.Describe(r.Context(), payload.TeamID, payload.ChannelID)
	case len(args) == 1 && args[0] == "reset":
		msg, err = p.reactions.Reset(r.Context(), payload.TeamID, payload.ChannelID, workspace, payload.UserID)
	case len(args) >= 2:
		msg, err = p.reactions.SetTier(r.Context(), payload.TeamID, payload.ChannelID, workspace, payload.UserID, args[0], args[1:])
	default:
		respondUsage(w, payload.Command)
		return
	}
	var input *InputError
	switch {
	case errors.As(err, &input):
		msg = input.Msg + ". Example: `/plusplus-settings emoji 3 :partyparrot:`."
	case err != nil:
		slog.Warn("emoji settings failed", "team", payload.TeamID, "kind", payload.Command, "err", err)
		msg = "Couldn't update karma emojis just now. Please try again."
	}
	writeJSON(w, http.StatusOK, MessageResponse{ResponseType: "ephemeral", Text: msg})
}

// respondSwitch handles `/plusplus-settings mentions|reactions [[workspace] on|off|default]`.
func (p *CommandsProcessor) respondSwitch(w http.ResponseWriter, r *http.Request, payload SlashCommandPayload, args []string,
	enabled func(ctx context.Context, teamID, channelID string) (bool, error),
	set func(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) (string, error),
	status func(bool) string, example, unavailable string) {
	setting := strings.Fields(payload.Text)[0] // "mentions" or "reactions": the caller matched it
	workspace := len(args) > 0 && args[0] == "workspace"
	if workspace {
		args = args[1:]
	}

	var msg string
	var err error
	switch {
	case len(args) == 0 && !workspace:
		var on bool
		if on, err = enabled(r.Context(), payload.TeamID, payload.ChannelID); err == nil {
			msg = status(on)
		}
	case len(args) == 1:
		msg, err = set(r.Context(), payload.TeamID, payload.ChannelID, workspace, payload.UserID, args[0])
	default:
		respondUsage(w, payload.Command)
		return
	}
	var input *InputError
	switch {
	case errors.As(err, &input):
		msg = input.Msg + example
	case err != nil:
		slog.Warn("on/off setting failed", "team", payload.TeamID, "kind", payload.Command, "setting", setting, "err", err)
		msg = unavailable
	}
	writeJSON(w, http.StatusOK, MessageResponse{ResponseType: "ephemeral", Text: msg})
}
