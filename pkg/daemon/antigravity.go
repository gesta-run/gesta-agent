package daemon

import (
	"context"
	"encoding/json"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/gesta-run/gesta-agent/pkg/model"
	"github.com/gesta-run/gesta-agent/pkg/privacy"
	turnusage "github.com/gesta-run/gesta-agent/pkg/turn"
	"github.com/gesta-run/gesta-agent/pkg/util"
)

type AntigravityAdapter struct{}

func (AntigravityAdapter) Name() string { return antigravityAgentType }

func (a AntigravityAdapter) Collect(ctx context.Context, cfg Config) (AdapterResult, []model.EventEnvelope) {
	observedAt := time.Now().UTC()
	now := observedAt.Format(time.RFC3339)

	roots := defaultAntigravityDataRoots()
	binaryPath, version := detectAntigravityBinary(ctx)
	if len(roots) == 0 && binaryPath == "" {
		return AdapterResult{Status: model.AdapterStatus{
			Name: a.Name(), Detected: false, Status: "not_found", UpdatedAt: now,
			MCPInventory: unsupportedMCPInventory(observedAt),
		}}, nil
	}

	status := model.AdapterStatus{
		Name: a.Name(), Detected: true, Version: version, Status: "ok", UpdatedAt: now,
		MCPInventory: unsupportedMCPInventory(observedAt),
	}
	discovery := map[string]interface{}{
		"data_roots_count": len(roots),
	}
	if binaryPath != "" {
		discovery["binary_path_hash"] = util.ShortHash(binaryPath)
	}
	if version != "" {
		discovery["version"] = version
	}
	events := []model.EventEnvelope{
		snapshotEvent(cfg, "agent.discovery", "daemon", antigravityAgentType, discovery),
	}

	sessions := collectAntigravitySessionsFromRoots(ctx, roots)
	adapterEvents, commit := antigravityEventsFromSessions(cfg, sessions, observedAt)
	events = append(events, adapterEvents...)

	return AdapterResult{Status: status, Commit: commit}, events
}

func detectAntigravityBinary(ctx context.Context) (string, string) {
	for _, candidate := range []string{"agy", "antigravity"} {
		if path, err := exec.LookPath(candidate); err == nil && path != "" {
			return path, safeVersion(ctx, path, "--version")
		}
	}
	return "", ""
}

func antigravityEventsFromSessions(
	cfg Config,
	sessions []antigravitySessionUsage,
	observedAt time.Time,
) ([]model.EventEnvelope, func() error) {
	var events []model.EventEnvelope
	var commits []func() error

	turnEvents, turnCommit, turnErr := turnusage.CollectAntigravity(turnusage.Config{
		DataDir: cfg.DataDir, DaemonID: cfg.DaemonID, TotalEncoding: cfg.TurnUsageTotal,
	}, antigravityTurnSessions(sessions), observedAt)
	if turnErr != nil {
		events = append(events, snapshotEvent(cfg, "adapter.warning", antigravityUsageSource, antigravityAgentType, map[string]interface{}{
			"scope": "turn_usage", "error": privacy.RedactAndTruncate(turnErr.Error(), 2048),
		}))
	} else {
		for _, usage := range turnEvents {
			event := baseEvent(cfg, turnusage.EventType, antigravityUsageSource, antigravityAgentType, usage.Payload())
			event.EventID = usage.EventID
			event.CreatedAt = usage.EndedAt
			events = append(events, event)
		}
		if turnCommit != nil {
			commits = append(commits, turnCommit)
		}
	}

	collection, err := collectAntigravityBaselineEvents(cfg, sessions, observedAt)
	if err != nil {
		events = append(events, snapshotEvent(cfg, "adapter.warning", antigravityUsageSource, antigravityAgentType, map[string]interface{}{
			"scope": "session_baseline",
			"error": privacy.RedactAndTruncate(err.Error(), 2048),
		}))
		return events, combineAdapterCommits(commits)
	}
	if len(collection.Meta) > 0 {
		events = append(events, snapshotEvent(cfg, "antigravity.usage_summary", antigravityUsageSource, antigravityAgentType, collection.Meta))
	}
	for _, payload := range collection.UsageEvents {
		events = append(events, baseEvent(cfg, "usage.summary", antigravityUsageSource, antigravityAgentType, payload))
	}
	for _, payload := range collection.SessionEvents {
		event := baseEvent(cfg, transcriptChunkEventType, antigravityUsageSource, antigravityAgentType, payload)
		event.EventID = transcriptChunkEventID(payload)
		events = append(events, event)
	}
	if collection.Commit != nil {
		commits = append(commits, collection.Commit)
	}
	return events, combineAdapterCommits(commits)
}

func antigravityTurnSessions(sessions []antigravitySessionUsage) []turnusage.AntigravitySession {
	out := make([]turnusage.AntigravitySession, 0, len(sessions))
	for _, session := range sessions {
		repo := claudeRepoHash(session.CWD)
		firstEventAt := session.AccountingFirstEventAt
		if firstEventAt.IsZero() {
			firstEventAt = session.FirstEventAt
		}
		converted := turnusage.AntigravitySession{
			SessionIDHash: util.ShortHash(session.SessionID),
			FirstEventAt:  firstEventAt,
			SeedOnly:      session.AccountingSeedOnly,
			Turns:         make([]turnusage.AntigravityTurn, 0, len(session.Turns)),
		}
		for _, turn := range session.Turns {
			converted.Turns = append(converted.Turns, turnusage.AntigravityTurn{
				TurnID:        turn.TurnID,
				Status:        turn.Status,
				Title:         session.Title,
				StartedAt:     turn.StartedAt,
				EndedAt:       turn.EndedAt,
				Model:         turn.Model,
				Repo:          repo,
				ModelProvider: antigravityModelProvider(turn.Model),
				Tokens: turnusage.TokenTotals{
					Input:      turn.Usage.InputTokens,
					Output:     turn.Usage.OutputTokens,
					CacheRead:  turn.Usage.CacheReadTokens,
					CacheWrite: turn.Usage.CacheCreationTokens,
				},
				Evidence:  turn.Evidence,
				Inherited: turn.AccountingInherited,
			})
		}
		out = append(out, converted)
	}
	return out
}

func collectAntigravityBaselineEvents(
	cfg Config,
	sessions []antigravitySessionUsage,
	observedAt time.Time,
) (claudeBaselineResult, error) {
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	var rawUsage []map[string]interface{}
	var rawSessions []map[string]interface{}
	for _, session := range sessions {
		for _, key := range sortedClaudeModelDayKeys(session.ByModelDay) {
			rawUsage = append(rawUsage, antigravityUsageSummaryPayload(session, key, session.ByModelDay[key]))
		}
		rawSessions = append(rawSessions, antigravitySessionIndexPayload(session))
	}
	return filterAntigravitySessionBaseline(cfg, rawUsage, rawSessions, observedAt)
}

func filterAntigravitySessionBaseline(
	cfg Config,
	usageEvents, sessionEvents []map[string]interface{},
	observedAt time.Time,
) (claudeBaselineResult, error) {
	store, err := loadSessionBaselineStore(cfg.DataDir)
	if err != nil {
		return claudeBaselineResult{}, err
	}
	baseline := store.Antigravity
	if baseline.Sessions == nil {
		baseline.Sessions = map[string]baselineSession{}
	}
	result := claudeBaselineResult{Meta: map[string]interface{}{
		"session_backfill":         codexSessionBackfillModeValue,
		"session_baseline_enabled": true,
		"usage_summary_mode":       "cursor_only",
	}}

	dirty := false
	if baseline.InitializedAt == "" {
		dirty = initializeClaudeUsageBaseline(&baseline, usageEvents, sessionEvents, observedAt)
		result.Meta["session_baseline_initialized"] = true
		result.Meta["historical_sessions_ignored"] = len(baseline.Sessions)
	} else {
		var updates []map[string]interface{}
		var ignored int
		result.UsageEvents, updates, ignored = filterClaudeUsageBaseline(baseline, usageEvents)
		result.SessionEvents, updates = filterClaudeSessionPayloads(
			baseline,
			sessionEvents,
			updates,
			observedAt,
			dailyWorkLocation(cfg.DailyWorkTimezone),
		)
		for _, payload := range updates {
			if addBaselineSession(baseline.Sessions, payload) {
				dirty = true
			}
		}
		result.Meta["session_baseline_initialized"] = false
		result.Meta["historical_sessions_ignored"] = ignored
		result.Meta["usage_summary_events_cursor_only"] = len(result.UsageEvents)
	}
	result.Meta["session_baseline_initialized_at"] = baseline.InitializedAt
	result.Meta["session_baseline_ignored_sessions"] = len(baseline.Sessions)

	if dirty {
		result.Commit = commitAntigravityBaseline(cfg.DataDir, baseline)
	}
	return result, nil
}

func commitAntigravityBaseline(dataDir string, baseline claudeCodeSessionBaselineGroup) func() error {
	return func() error {
		store, err := loadSessionBaselineStore(dataDir)
		if err != nil {
			return err
		}
		store.Antigravity = baseline
		return saveSessionBaselineStore(dataDir, store)
	}
}

func antigravityUsageSummaryPayload(session antigravitySessionUsage, key claudeModelDayKey, usage claudeAssistantUsage) map[string]interface{} {
	sessionHash := util.ShortHash(session.SessionID)
	bucketSessionID := util.ShortHash(strings.Join([]string{session.SessionID, key.Model, key.Day}, "\x00"))
	payload := map[string]interface{}{
		"agent_type":            antigravityAgentType,
		"metadata_only":         true,
		"session_id":            bucketSessionID,
		"session_id_hash":       bucketSessionID,
		"session_id_is_hashed":  true,
		"parent_session_id":     sessionHash,
		"index_session_id":      sessionHash,
		"model":                 key.Model,
		"usage_day":             key.Day,
		"total_tokens":          usage.TotalTokens(),
		"tokens_used":           usage.TotalTokens(),
		"input_tokens":          usage.InputTokens,
		"output_tokens":         usage.OutputTokens,
		"cached_input_tokens":   usage.CacheReadTokens,
		"cache_creation_tokens": usage.CacheCreationTokens,
		"token_accounting":      antigravityTokenAccounting,
	}
	if provider := antigravityModelProvider(key.Model); provider != "" {
		payload["model_provider"] = provider
	}
	if repoHash := claudeRepoHash(session.CWD); repoHash != "" {
		payload["repo"] = repoHash
		payload["repo_path_hash"] = repoHash
	}
	if session.Title != "" {
		payload["title"] = session.Title
	}
	if session.AppDataDir != "" {
		payload["app_data_dir"] = session.AppDataDir
	}
	return payload
}

func antigravitySessionIndexPayload(session antigravitySessionUsage) map[string]interface{} {
	sessionHash := util.ShortHash(session.SessionID)
	primaryModel := ""
	if len(session.Models) > 0 {
		primaryModel = session.Models[0]
	}
	payload := map[string]interface{}{
		"agent_type":            antigravityAgentType,
		"metadata_only":         false,
		"session_id":            sessionHash,
		"session_id_hash":       sessionHash,
		"session_id_is_hashed":  true,
		"model":                 primaryModel,
		"models":                session.Models,
		"event_count":           session.AssistantEvents,
		"total_tokens":          session.totalTokens(),
		"tokens_used":           session.totalTokens(),
		"input_tokens":          session.Total.InputTokens,
		"output_tokens":         session.Total.OutputTokens,
		"cached_input_tokens":   session.Total.CacheReadTokens,
		"cache_creation_tokens": session.Total.CacheCreationTokens,
		"transcript_source":     "antigravity_transcript_jsonl",
	}
	if provider := antigravityModelProvider(primaryModel); provider != "" {
		payload["model_provider"] = provider
	}
	if repoHash := claudeRepoHash(session.CWD); repoHash != "" {
		payload["repo"] = repoHash
		payload["repo_path_hash"] = repoHash
	}
	if session.AppDataDir != "" {
		payload["app_data_dir"] = session.AppDataDir
	}
	if session.ParentSessionID != "" {
		payload["parent_session_id_hash"] = util.ShortHash(session.ParentSessionID)
	}
	if !session.FirstEventAt.IsZero() {
		payload["first_event_at"] = session.FirstEventAt.Format(time.RFC3339Nano)
	}
	if !session.LastEventAt.IsZero() {
		payload["last_event_at"] = session.LastEventAt.Format(time.RFC3339Nano)
		payload["updated_at"] = session.LastEventAt.Format(time.RFC3339Nano)
	}
	if session.Title != "" {
		payload["title"] = session.Title
	}
	if len(session.Messages) > 0 {
		payload["messages"] = session.Messages
		payload["message_count"] = len(session.Messages)
		payload["transcript_truncated"] = session.TranscriptTruncated
		payload["transcript_max_messages"] = codexMaxTranscriptMessages
		payload["transcript_max_message_bytes"] = codexMaxTranscriptMessageBytes
		payload["transcript_max_total_text_bytes"] = codexMaxTranscriptTotalBytes
	} else if session.Title != "" {
		payload["messages"] = []map[string]interface{}{{"role": "user", "text": session.Title}}
		payload["message_count"] = 1
		payload["transcript_truncated"] = false
	}
	payload["transcript_hash"] = util.HashString(antigravitySessionFingerprint(session))
	return payload
}

func antigravitySessionFingerprint(session antigravitySessionUsage) string {
	parts := []string{
		session.SessionID,
		session.LastEventAt.Format(time.RFC3339Nano),
	}
	keys := make([]claudeModelDayKey, 0, len(session.ByModelDay))
	for key := range session.ByModelDay {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Day != keys[j].Day {
			return keys[i].Day < keys[j].Day
		}
		return keys[i].Model < keys[j].Model
	})
	for _, key := range keys {
		usage := session.ByModelDay[key]
		parts = append(parts, key.Day+"|"+key.Model+"|"+stringInt(usage.TotalTokens()))
	}
	if len(session.Messages) > 0 {
		data, _ := json.Marshal(session.Messages)
		parts = append(parts, string(data))
	}
	return strings.Join(parts, "\x00")
}
