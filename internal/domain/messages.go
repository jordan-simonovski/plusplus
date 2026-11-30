package domain

import "fmt"

func FormatKarmaAppliedMessage(targetName string, delta int, record KarmaRecord, capped bool, maxKarmaPerAction int, snarkLevel int) string {
	verb := "lost"
	if delta > 0 {
		verb = "gained"
	}

	// The whole line is italic; bolding just the name yields bold-italic.
	line := italicize(fmt.Sprintf("%s %s %d karma. Total: %d.", bold(targetName), verb, delta, record.KarmaTotal))
	if !capped {
		return line
	}

	if delta > 0 {
		return fmt.Sprintf("%s\n%s\n%s",
			italicize(RandomCappedAwardSnark(maxKarmaPerAction, snarkLevel)),
			italicize(fmt.Sprintf("Buzzkill mode enabled: capped to %d karma.", maxKarmaPerAction)),
			line,
		)
	}

	return fmt.Sprintf("%s\n%s",
		italicize(fmt.Sprintf("Buzzkill mode enabled: capped to %d karma.", maxKarmaPerAction)),
		line,
	)
}

// FormatLeaderboardMessage renders the standings. names is aligned with entries
// (same length, same order) and holds each user's bold-italicized display name.
func FormatLeaderboardMessage(entries []KarmaRecord, names []string) string {
	if len(entries) == 0 {
		return "All-time karma leaderboard\nNo karma activity yet."
	}

	lines := "All-time karma leaderboard"
	for idx, entry := range entries {
		lines += fmt.Sprintf("\n%d. %s - %d", idx+1, boldItalic(names[idx]), entry.KarmaTotal)
	}
	return lines
}

func italicize(input string) string {
	return fmt.Sprintf("_%s_", input)
}

func bold(input string) string {
	return fmt.Sprintf("*%s*", input)
}

func boldItalic(input string) string {
	return fmt.Sprintf("*_%s_*", input)
}

// FormatGroupSelfKarmaRejection is a single line for user-group batches (plain text, no snark roulette).
func FormatGroupSelfKarmaRejection(targetName string, reason RejectionReason) string {
	switch reason {
	case RejectionSelfRemove:
		return fmt.Sprintf("%s can't remove karma from themselves.", boldItalic(targetName))
	default:
		return fmt.Sprintf("%s can't give karma to themselves.", boldItalic(targetName))
	}
}

// GroupAwardStoppedNote ends a user-group award reply that failed partway: the members
// listed above it were credited, the rest were not.
const GroupAwardStoppedNote = "_Something went wrong partway through, so the rest of the group didn't get karma. Everyone listed above did._"

// AwardStoppedNote ends a reply to a message crediting several people that failed
// partway: the people listed above it were credited, the rest were not.
const AwardStoppedNote = "_Something went wrong partway through, so the rest didn't get karma. Everyone listed above did._"

// Notices on the settings panel after a change that couldn't be made.
const (
	PanelBadSnarkLevel = "That isn't a snark level."
	PanelBadReplyMode  = "That isn't a reply mode."
	PanelPickTierFirst = "Pick a tier first, then type the emojis."
)

// FormatPanelInputError shows why a settings panel change was refused.
func FormatPanelInputError(reason string) string {
	return "Couldn't change that: " + reason + "."
}

// FormatGroupTooLarge replies to karma for a user group bigger than the group-karma limit.
func FormatGroupTooLarge(size, limit int) string {
	return fmt.Sprintf("That user group has %d people, and group karma works for groups of up to %d. Give karma to people individually instead.", size, limit)
}

// MentionKarmaOn and MentionKarmaOff are the stored choices for mention karma: whether a
// karma-giving reaction to a message that mentions people credits them instead of the author.
const (
	MentionKarmaOn  = "on"
	MentionKarmaOff = "off"
)

// MentionKarmaEnabled resolves the setting: the channel's choice wins, then the
// workspace's, and with neither it is on.
func MentionKarmaEnabled(channel, workspace string) bool {
	for _, choice := range []string{channel, workspace} {
		if choice == MentionKarmaOn || choice == MentionKarmaOff {
			return choice == MentionKarmaOn
		}
	}
	return true
}

// MentionKarmaPanelBadChoice is the settings panel notice for a choice that isn't on or off.
const MentionKarmaPanelBadChoice = "That isn't a mention karma setting."

// FormatMentionKarmaStatus says who reactions credit in a channel.
func FormatMentionKarmaStatus(enabled bool) string {
	if enabled {
		return "Mention karma is on in this channel: a reaction that gives karma on a message that mentions people goes to them instead of the author. Turn it off with `/plusplus-settings mentions off`."
	}
	return "Mention karma is off in this channel: karma reactions go to the message's author. Turn it on with `/plusplus-settings mentions on`."
}

// FormatMentionKarmaChanged confirms a mention karma change. choice is MentionKarmaOn,
// MentionKarmaOff, or empty when the channel (or workspace) went back to following the
// level above it.
func FormatMentionKarmaChanged(choice string, workspace bool) string {
	switch {
	case choice == "" && workspace:
		return "Mention karma for this workspace is back to the default (on). Channels with their own setting keep it."
	case choice == "":
		return "Mention karma in this channel now follows the workspace setting."
	case workspace:
		return fmt.Sprintf("Mention karma is now %s for this workspace. Channels with their own setting keep it.", choice)
	}
	return fmt.Sprintf("Mention karma is now %s in this channel.", choice)
}

// Mention karma copy for the slash command and the settings panel.
const (
	MentionKarmaBadChoice   = "mention karma is `on`, `off` or `default`"
	MentionKarmaUnavailable = "Mention karma isn't available just now. Please try again."
	MentionKarmaExample     = ". Example: `/plusplus-settings mentions off`."
	MentionKarmaPanelText   = "*Mention karma*\nWho gets the karma when a reaction gives karma on a message that mentions people. Reactions that take karma away always land on the author. Admins can set it for the whole workspace with `/plusplus-settings mentions workspace on|off`."
)
