package persistence

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"plusplus/internal/domain"
)

const defaultReplyMode = "thread"

type DynamoSettingsRepository struct {
	client *dynamodb.Client
	table  string
}

func NewDynamoSettingsRepository(client *dynamodb.Client, table string) *DynamoSettingsRepository {
	return &DynamoSettingsRepository{client: client, table: table}
}

type settingsItem struct {
	ReplyMode  string `dynamodbav:"reply_mode"`
	SnarkLevel int    `dynamodbav:"snark_level"`
}

func (r *DynamoSettingsRepository) key(teamID, channelID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		attrTeamID:    &types.AttributeValueMemberS{Value: teamID},
		attrChannelID: &types.AttributeValueMemberS{Value: channelID},
	}
}

func (r *DynamoSettingsRepository) GetChannelSettings(
	ctx context.Context,
	teamID string,
	channelID string,
) (replyMode string, snarkLevel int, err error) {
	out, err := r.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(r.table),
		Key:       r.key(teamID, channelID),
	})
	if err != nil {
		return "", 0, fmt.Errorf("get channel settings: %w", err)
	}
	if out.Item == nil {
		return defaultReplyMode, domain.DefaultSnarkLevel, nil
	}

	var item settingsItem
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return "", 0, fmt.Errorf("decode channel settings: %w", err)
	}

	mode := item.ReplyMode
	if mode == "" {
		mode = defaultReplyMode
	}
	level := item.SnarkLevel
	if level < domain.MinSnarkLevel || level > domain.MaxSnarkLevel {
		level = domain.DefaultSnarkLevel
	}
	return mode, level, nil
}

// SetReplyMode updates reply_mode and seeds snark_level to its default only when
// the row is new (matching the prior ON CONFLICT semantics).
func (r *DynamoSettingsRepository) SetReplyMode(
	ctx context.Context,
	teamID string,
	channelID string,
	actorUserID string,
	replyMode string,
) error {
	_, err := r.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(r.table),
		Key:              r.key(teamID, channelID),
		UpdateExpression: aws.String("SET #mode = :mode, #by = :by, #at = :at, #snark = if_not_exists(#snark, :defSnark)"),
		ExpressionAttributeNames: map[string]string{
			"#mode":  attrReplyMode,
			"#by":    attrUpdatedBy,
			"#at":    attrUpdatedAt,
			"#snark": attrSnarkLevel,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":mode":     &types.AttributeValueMemberS{Value: replyMode},
			":by":       &types.AttributeValueMemberS{Value: actorUserID},
			":at":       &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339)},
			":defSnark": &types.AttributeValueMemberN{Value: strconv.Itoa(domain.DefaultSnarkLevel)},
		},
	})
	if err != nil {
		return fmt.Errorf("set reply mode: %w", err)
	}
	return nil
}

// SetSnarkLevel updates snark_level and seeds reply_mode to its default only when
// the row is new (matching the prior ON CONFLICT semantics).
func (r *DynamoSettingsRepository) SetSnarkLevel(
	ctx context.Context,
	teamID string,
	channelID string,
	actorUserID string,
	snarkLevel int,
) error {
	_, err := r.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(r.table),
		Key:              r.key(teamID, channelID),
		UpdateExpression: aws.String("SET #snark = :snark, #by = :by, #at = :at, #mode = if_not_exists(#mode, :defMode)"),
		ExpressionAttributeNames: map[string]string{
			"#snark": attrSnarkLevel,
			"#by":    attrUpdatedBy,
			"#at":    attrUpdatedAt,
			"#mode":  attrReplyMode,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":snark":   &types.AttributeValueMemberN{Value: strconv.Itoa(snarkLevel)},
			":by":      &types.AttributeValueMemberS{Value: actorUserID},
			":at":      &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339)},
			":defMode": &types.AttributeValueMemberS{Value: defaultReplyMode},
		},
	})
	if err != nil {
		return fmt.Errorf("set snark level: %w", err)
	}
	return nil
}

// workspaceSettingsID is the settings-table row holding workspace-wide settings.
// Real channel IDs start with C, G or D, so it can't collide.
const workspaceSettingsID = "#workspace"

const attrReactionTiers = "reaction_tiers"

// GetReactionOverrides returns the emoji tier overrides for the channel and for the workspace.
func (r *DynamoSettingsRepository) GetReactionOverrides(ctx context.Context, teamID, channelID string) (channel, workspace domain.TierOverrides, err error) {
	if channel, err = r.getReactionOverrides(ctx, teamID, channelID); err != nil {
		return nil, nil, err
	}
	if workspace, err = r.getReactionOverrides(ctx, teamID, workspaceSettingsID); err != nil {
		return nil, nil, err
	}
	return channel, workspace, nil
}

// SetReactionOverrides replaces the overrides for a channel, or for the workspace when
// workspace is true. An empty map clears them.
func (r *DynamoSettingsRepository) SetReactionOverrides(ctx context.Context, teamID, channelID string, workspace bool, actorUserID string, overrides domain.TierOverrides) error {
	scope := channelID
	if workspace {
		scope = workspaceSettingsID
	}
	blob, err := json.Marshal(overrides)
	if err != nil {
		return fmt.Errorf("encode reaction tiers: %w", err)
	}
	_, err = r.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(r.table),
		Key:              r.key(teamID, scope),
		UpdateExpression: aws.String("SET #tiers = :tiers, #by = :by, #at = :at"),
		ExpressionAttributeNames: map[string]string{
			"#tiers": attrReactionTiers,
			"#by":    attrUpdatedBy,
			"#at":    attrUpdatedAt,
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":tiers": &types.AttributeValueMemberS{Value: string(blob)},
			":by":    &types.AttributeValueMemberS{Value: actorUserID},
			":at":    &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339)},
		},
	})
	if err != nil {
		return fmt.Errorf("set reaction tiers: %w", err)
	}
	return nil
}

func (r *DynamoSettingsRepository) getReactionOverrides(ctx context.Context, teamID, scope string) (domain.TierOverrides, error) {
	out, err := r.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:            aws.String(r.table),
		Key:                  r.key(teamID, scope),
		ProjectionExpression: aws.String("#tiers"),
		ExpressionAttributeNames: map[string]string{
			"#tiers": attrReactionTiers,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("get reaction tiers: %w", err)
	}
	attr, ok := out.Item[attrReactionTiers].(*types.AttributeValueMemberS)
	if !ok || attr.Value == "" {
		return nil, nil
	}
	var overrides domain.TierOverrides
	if err := json.Unmarshal([]byte(attr.Value), &overrides); err != nil {
		slog.Warn("corrupt reaction_tiers, using defaults", "team", teamID, "scope", scope, "err", err)
		return nil, nil // fall back to defaults rather than breaking karma
	}
	return overrides, nil
}

const (
	attrMentionKarma  = "mention_karma"
	attrReactionKarma = "reaction_karma"
)

// GetMentionKarma returns the mention karma choices stored for the channel and for the
// workspace, empty where none was made.
func (r *DynamoSettingsRepository) GetMentionKarma(ctx context.Context, teamID, channelID string) (channel, workspace string, err error) {
	return r.getSwitch(ctx, teamID, channelID, attrMentionKarma)
}

// SetMentionKarma stores the choice for a channel, or for the workspace when workspace
// is true. An empty choice clears it.
func (r *DynamoSettingsRepository) SetMentionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) error {
	return r.setSwitch(ctx, teamID, channelID, workspace, actorUserID, attrMentionKarma, choice)
}

// GetReactionKarma and SetReactionKarma do the same for whether reactions move karma.
func (r *DynamoSettingsRepository) GetReactionKarma(ctx context.Context, teamID, channelID string) (channel, workspace string, err error) {
	return r.getSwitch(ctx, teamID, channelID, attrReactionKarma)
}

func (r *DynamoSettingsRepository) SetReactionKarma(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, choice string) error {
	return r.setSwitch(ctx, teamID, channelID, workspace, actorUserID, attrReactionKarma, choice)
}

func (r *DynamoSettingsRepository) getSwitch(ctx context.Context, teamID, channelID, attr string) (channel, workspace string, err error) {
	if channel, err = r.getSwitchAt(ctx, teamID, channelID, attr); err != nil {
		return "", "", err
	}
	if workspace, err = r.getSwitchAt(ctx, teamID, workspaceSettingsID, attr); err != nil {
		return "", "", err
	}
	return channel, workspace, nil
}

func (r *DynamoSettingsRepository) setSwitch(ctx context.Context, teamID, channelID string, workspace bool, actorUserID, attr, choice string) error {
	scope := channelID
	if workspace {
		scope = workspaceSettingsID
	}
	update := "SET #choice = :choice, #by = :by, #at = :at"
	values := map[string]types.AttributeValue{
		":choice": &types.AttributeValueMemberS{Value: choice},
		":by":     &types.AttributeValueMemberS{Value: actorUserID},
		":at":     &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339)},
	}
	if choice == "" {
		update = "SET #by = :by, #at = :at REMOVE #choice"
		delete(values, ":choice")
	}
	_, err := r.client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        aws.String(r.table),
		Key:              r.key(teamID, scope),
		UpdateExpression: aws.String(update),
		ExpressionAttributeNames: map[string]string{
			"#choice": attr,
			"#by":     attrUpdatedBy,
			"#at":     attrUpdatedAt,
		},
		ExpressionAttributeValues: values,
	})
	if err != nil {
		return fmt.Errorf("set %s: %w", attr, err)
	}
	return nil
}

func (r *DynamoSettingsRepository) getSwitchAt(ctx context.Context, teamID, scope, attr string) (string, error) {
	out, err := r.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:                aws.String(r.table),
		Key:                      r.key(teamID, scope),
		ProjectionExpression:     aws.String("#choice"),
		ExpressionAttributeNames: map[string]string{"#choice": attr},
	})
	if err != nil {
		return "", fmt.Errorf("get %s: %w", attr, err)
	}
	if v, ok := out.Item[attr].(*types.AttributeValueMemberS); ok {
		return v.Value, nil
	}
	return "", nil
}
