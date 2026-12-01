package slack

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"plusplus/internal/domain"
)

const maxEmojisPerTier = 10

type ReactionOverridesStore interface {
	GetReactionOverrides(ctx context.Context, teamID, channelID string) (channel, workspace domain.TierOverrides, err error)
	SetReactionOverrides(ctx context.Context, teamID, channelID string, workspace bool, actorUserID string, overrides domain.TierOverrides) error
	// GetMentionKarma returns the stored mention karma choices, empty where none was made.
	GetMentionKarma(ctx context.Context, teamID, channelID string) (channel, workspace string, err error)
	// SetMentionKarma stores a choice for the channel, or the workspace; empty clears it.
	SetMentionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) error
	// GetReactionKarma and SetReactionKarma do the same for whether reactions move karma.
	GetReactionKarma(ctx context.Context, teamID, channelID string) (channel, workspace string, err error)
	SetReactionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) error
}

// WorkspaceAdminChecker reports whether a user is a workspace admin or owner.
type WorkspaceAdminChecker interface {
	IsWorkspaceAdmin(ctx context.Context, teamID, userID string) (bool, error)
}

// InputError is a problem with what the user typed; its message is safe to show them.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func inputErr(format string, args ...any) error {
	return &InputError{Msg: fmt.Sprintf(format, args...)}
}

// ReactionSettingsService resolves and edits the emoji -> karma tier maps and the
// reaction karma and mention karma switches. Channel choices win over workspace ones, which win over the
// defaults. Anyone can change a channel's settings (like reply mode and snark);
// workspace-wide changes need a workspace admin or owner when an admin checker is set.
type ReactionSettingsService struct {
	store  ReactionOverridesStore
	admins WorkspaceAdminChecker
}

func NewReactionSettingsService(store ReactionOverridesStore) *ReactionSettingsService {
	return &ReactionSettingsService{store: store}
}

// WithAdminCheck restricts workspace-wide changes to workspace admins and owners.
func (s *ReactionSettingsService) WithAdminCheck(admins WorkspaceAdminChecker) *ReactionSettingsService {
	s.admins = admins
	return s
}

func (s *ReactionSettingsService) requireAdmin(ctx context.Context, teamID, userID string, workspace bool, what string) error {
	if !workspace || s.admins == nil {
		return nil
	}
	ok, err := s.admins.IsWorkspaceAdmin(ctx, teamID, userID)
	if err != nil {
		return err
	}
	if !ok {
		return inputErr("only workspace admins can change %s for the whole workspace. You can still change it for this channel", what)
	}
	return nil
}

// ReactionTiers returns the effective emoji -> tier map for a channel. It is empty where
// reaction karma is off, so no new reaction is worth anything there; removals don't
// consult it and still take back what an earlier reaction gave.
// ponytail: the switch and the overrides are separate reads of the same two rows; fold
// them into one GetItem per row if reaction volume makes the extra reads matter.
func (s *ReactionSettingsService) ReactionTiers(ctx context.Context, teamID, channelID string) (map[string]int, error) {
	if enabled, err := s.ReactionKarmaEnabled(ctx, teamID, channelID); err != nil || !enabled {
		return nil, err
	}
	channel, workspace, err := s.store.GetReactionOverrides(ctx, teamID, channelID)
	if err != nil {
		return nil, err
	}
	return domain.ResolveReactionTiers(workspace, channel), nil
}

func (s *ReactionSettingsService) Describe(ctx context.Context, teamID, channelID string) (string, error) {
	if enabled, err := s.ReactionKarmaEnabled(ctx, teamID, channelID); err != nil {
		return "", err
	} else if !enabled {
		return domain.ReactionKarmaOffSummary, nil
	}
	channel, workspace, err := s.store.GetReactionOverrides(ctx, teamID, channelID)
	if err != nil {
		return "", err
	}
	tiers := domain.ResolveReactionTiers(workspace, channel)
	return "*Karma reactions*\nReact to a message to give or take karma:\n" + domain.FormatReactionTiers(tiers) +
		"\nUse your own with `/plusplus-settings emoji <tier> :emoji:`. Workspace admins can add `workspace` before the tier to change it everywhere.", nil
}

// SetTier points a tier at new emojis for the channel (or workspace). The emojis are
// removed from any other tier at the same level so each emoji means one thing.
func (s *ReactionSettingsService) SetTier(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, tierArg string, emojiArgs []string) (string, error) {
	tier, err := strconv.Atoi(tierArg)
	if err != nil || !domain.ValidReactionTier(tier) {
		return "", inputErr("tier must be -%d to -1 or 1 to %d", domain.MaxReactionTier, domain.MaxReactionTier)
	}
	if len(emojiArgs) == 0 || len(emojiArgs) > maxEmojisPerTier {
		return "", inputErr("give 1 to %d emojis, like :fire:", maxEmojisPerTier)
	}
	emojis := make([]string, 0, len(emojiArgs))
	for _, arg := range emojiArgs {
		emoji := domain.NormalizeEmoji(arg)
		if emoji == "" {
			return "", inputErr("%q isn't an emoji name, use the :name: form", arg)
		}
		emojis = append(emojis, emoji)
	}
	if err := s.requireAdmin(ctx, teamID, actorUserID, workspace, "emojis"); err != nil {
		return "", err
	}

	channel, ws, err := s.store.GetReactionOverrides(ctx, teamID, channelID)
	if err != nil {
		return "", err
	}
	overrides := channel
	if workspace {
		overrides = ws
	}
	updated := domain.TierOverrides{}
	for t, existing := range overrides {
		kept := existing[:0:0]
		for _, e := range existing {
			if !slices.Contains(emojis, e) {
				kept = append(kept, e)
			}
		}
		if len(kept) > 0 {
			updated[t] = kept
		}
	}
	updated[tier] = emojis

	if err := s.store.SetReactionOverrides(ctx, teamID, channelID, workspace, actorUserID, updated); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s now %s %d karma in %s.", strings.Join(colons(emojis), " "), verb(tier), abs(tier), scopeName(workspace)), nil
}

func (s *ReactionSettingsService) Reset(ctx context.Context, teamID, channelID string, workspace bool, actorUserID string) (string, error) {
	if err := s.requireAdmin(ctx, teamID, actorUserID, workspace, "emojis"); err != nil {
		return "", err
	}
	if err := s.store.SetReactionOverrides(ctx, teamID, channelID, workspace, actorUserID, domain.TierOverrides{}); err != nil {
		return "", err
	}
	if workspace {
		return "Karma reactions reset to the defaults for this workspace. Channels with their own emojis keep them.", nil
	}
	return "Karma reactions in this channel now follow the workspace settings.", nil
}

// MentionKarmaEnabled reports whether a reaction to a message that mentions people
// credits them instead of the author in this channel.
func (s *ReactionSettingsService) MentionKarmaEnabled(ctx context.Context, teamID, channelID string) (bool, error) {
	channel, workspace, err := s.store.GetMentionKarma(ctx, teamID, channelID)
	if err != nil {
		return false, err
	}
	return domain.SwitchEnabled(channel, workspace), nil
}

// SetMentionKarma turns mention karma on or off for the channel (or workspace);
// "default" drops the choice so the channel follows the workspace again.
func (s *ReactionSettingsService) SetMentionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) (string, error) {
	return s.setSwitch(ctx, teamID, channelID, workspace, actorUserID, choice, "mention karma",
		domain.MentionKarmaBadChoice, s.store.SetMentionKarma, domain.FormatMentionKarmaChanged)
}

// ReactionKarmaEnabled reports whether reactions move karma in this channel.
func (s *ReactionSettingsService) ReactionKarmaEnabled(ctx context.Context, teamID, channelID string) (bool, error) {
	channel, workspace, err := s.store.GetReactionKarma(ctx, teamID, channelID)
	if err != nil {
		return false, err
	}
	return domain.SwitchEnabled(channel, workspace), nil
}

// SetReactionKarma turns reaction karma on or off, with the same choices as SetMentionKarma.
func (s *ReactionSettingsService) SetReactionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) (string, error) {
	return s.setSwitch(ctx, teamID, channelID, workspace, actorUserID, choice, "reaction karma",
		domain.ReactionKarmaBadChoice, s.store.SetReactionKarma, domain.FormatReactionKarmaChanged)
}

func (s *ReactionSettingsService) setSwitch(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice, what, badChoice string,
	store func(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) error,
	changed func(choice string, workspace bool) string) (string, error) {
	switch choice {
	case domain.SwitchOn, domain.SwitchOff:
	case "default":
		choice = ""
	default:
		return "", &InputError{Msg: badChoice}
	}
	if err := s.requireAdmin(ctx, teamID, actorUserID, workspace, what); err != nil {
		return "", err
	}
	if err := store(ctx, teamID, channelID, workspace, actorUserID, choice); err != nil {
		return "", err
	}
	return changed(choice, workspace), nil
}

func verb(tier int) string {
	if tier < 0 {
		return "takes"
	}
	return "gives"
}

func scopeName(workspace bool) string {
	if workspace {
		return "this workspace"
	}
	return "this channel"
}

func colons(emojis []string) []string {
	out := make([]string, len(emojis))
	for i, e := range emojis {
		out[i] = ":" + e + ":"
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
