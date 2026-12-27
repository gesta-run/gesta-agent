package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gesta-run/gesta-agent/pkg/model"
	turnusage "github.com/gesta-run/gesta-agent/pkg/turn"
	"github.com/gesta-run/gesta-agent/pkg/util"
)

func TestAntigravityDataRootsDiscoverStandaloneAndT3ACP(t *testing.T) {
	home := t.TempDir()
	standalone := filepath.Join(home, ".gemini", "antigravity")
	cli := filepath.Join(home, ".gemini", "antigravity-cli")
	t3ACP := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "hash123", "antigravity-acp")
	for _, dir := range []string{standalone, cli, t3ACP} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	roots := antigravityDataRootsFromHome(home)
	if len(roots) != 3 {
		t.Fatalf("got %d roots (%v), want 3", len(roots), roots)
	}
}

func TestParseAntigravityTranscriptDisjointTiersCheckpointAndError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	lines := "" +
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-11T01:00:00Z","content":"<USER_REQUEST>\n<t3_code_instructions>\nignore\n</t3_code_instructions>\n<user_request>\nFix pricing bug in Go\n</user_request>\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-11T01:00:05Z","model":"gemini-4-neon-high","input_tokens":10000,"cache_read_tokens":0,"output_tokens":500,"tool_calls":[{"name":"read_file","args":{"Path":"/repo/pricing.go"}}]}` + "\n" +
		`{"step_index":2,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":"2026-12-11T01:00:10Z","input_tokens":4000,"cache_read_tokens":50000,"output_tokens":1200,"content":"compacted"}` + "\n" +
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-11T01:00:15Z","model":"gemini-4-neon-high","input_tokens":2000,"cache_read_tokens":12000,"output_tokens":300,"content":"Fixed the pricing table."}` + "\n" +
		`{"step_index":4,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-11T01:01:00Z","content":"<USER_REQUEST>\nRun tests\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"ERROR","created_at":"2026-12-11T01:01:05Z","model":"gemini-4-neon-high","input_tokens":500,"cache_read_tokens":30000,"output_tokens":100,"error":"HTTP 400"}` + "\n" +
		`{"step_index":6,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-11T01:02:00Z","content":"<USER_REQUEST>\nStill running turn\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":7,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-11T01:02:05Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":20000,"output_tokens":50,"tool_calls":[{"name":"run_command","args":{"CommandLine":"go test ./..."}}]}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	session, ok := parseAntigravityTranscript(path, "conv-1", antigravityConvMeta{
		ConversationID: "conv-1",
		WorkspacePath:  "/Users/francis/LocalDocs/Gesta",
		AppDataDir:     "antigravity-acp",
	})
	if !ok {
		t.Fatal("expected transcript to parse")
	}
	if session.Title != "Fix pricing bug in Go" {
		t.Fatalf("title = %q, want %q", session.Title, "Fix pricing bug in Go")
	}
	// Step 7 is still in-flight (tool_calls non-empty), so only 2 completed/aborted turns should be emitted.
	if len(session.Turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(session.Turns))
	}

	// Turn 0 aggregates steps 1 + 2 (CHECKPOINT inheriting model) + 3 as disjoint tiers.
	t0 := session.Turns[0]
	if t0.Status != "completed" || t0.Model != "gemini-4-neon-high" {
		t.Fatalf("turn 0 = %+v, want completed gemini-4-neon-high", t0)
	}
	if t0.Usage.InputTokens != 16000 || t0.Usage.CacheReadTokens != 62000 || t0.Usage.OutputTokens != 2000 || t0.Usage.CacheCreationTokens != 0 {
		t.Fatalf("turn 0 usage = %+v, want in=16000 cache_read=62000 out=2000 cache_write=0", t0.Usage)
	}
	if t0.Usage.TotalTokens() != 80000 {
		t.Fatalf("turn 0 total = %d, want 80000", t0.Usage.TotalTokens())
	}

	// Turn 1 errored with non-zero tokens -> recorded as aborted.
	t1 := session.Turns[1]
	if t1.Status != "aborted" {
		t.Fatalf("turn 1 status = %q, want aborted", t1.Status)
	}
	if t1.Usage.InputTokens != 500 || t1.Usage.CacheReadTokens != 30000 || t1.Usage.OutputTokens != 100 {
		t.Fatalf("turn 1 usage = %+v", t1.Usage)
	}
}

func TestAntigravityForkSuppressionAndBaselineLifecycle(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()
	cfg := Config{
		DataDir:        dataDir,
		DaemonID:       "daemon_test",
		DeviceID:       "device_test",
		TurnUsageTotal: turnusage.TotalEncodingAllTier,
	}

	writeConv := func(convID, content string) {
		logDir := filepath.Join(root, "brain", convID, ".system_generated", "logs")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", logDir, err)
		}
		if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(content), 0o600); err != nil {
			t.Fatalf("write transcript: %v", err)
		}
	}

	parentTurn := "" +
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-11T01:00:00Z","content":"<USER_REQUEST>\nInitial task\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-11T01:00:05Z","model":"gemini-4-neon-high","input_tokens":5000,"cache_read_tokens":0,"output_tokens":200,"content":"Done initial"}` + "\n"
	writeConv("conv-parent", parentTurn)

	// 1. Initial collection seeds existing historical session without emitting turn.usage.
	t0 := time.Date(2026, 12, 11, 1, 5, 0, 0, time.UTC)
	sessions := collectAntigravitySessionsFromRoots(context.Background(), []string{root})
	events, commit := antigravityEventsFromSessions(cfg, sessions, t0)
	if countEventsByType(events, turnusage.EventType) != 0 {
		t.Fatalf("first collection emitted %d turn.usage events, want 0 (seed only)", countEventsByType(events, turnusage.EventType))
	}
	if commit == nil {
		t.Fatal("expected initial baseline commit")
	}
	if err := commit(); err != nil {
		t.Fatalf("commit initial: %v", err)
	}

	// 2. Append a forked child that copies parentTurn and adds a new child turn.
	childContent := parentTurn +
		`{"step_index":2,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-11T01:10:00Z","content":"<USER_REQUEST>\nFollow-up in fork\n</USER_REQUEST>"}` + "\n" +
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-11T01:10:05Z","model":"gemini-4-neon-high","input_tokens":1000,"cache_read_tokens":5000,"output_tokens":300,"content":"Done fork"}` + "\n"
	writeConv("conv-child", childContent)

	sessions = collectAntigravitySessionsFromRoots(context.Background(), []string{root})
	// Attach parent link as conversation_summaries.db would.
	for i := range sessions {
		if sessions[i].SessionID == "conv-child" {
			sessions[i].ParentSessionID = "conv-parent"
			sessions[i].CWD = "/Users/francis/LocalDocs/Gesta"
		}
	}
	applyAntigravityForkSuppression(sessions)

	t1 := time.Date(2026, 12, 11, 1, 11, 0, 0, time.UTC)
	events, commit = antigravityEventsFromSessions(cfg, sessions, t1)
	turnEvents := filterEventsByType(events, turnusage.EventType)
	if len(turnEvents) != 1 {
		t.Fatalf("expected 1 child-unique turn.usage event, got %d", len(turnEvents))
	}
	gotPayload := turnEvents[0].Payload
	if gotPayload["input_tokens"] != int64(1000) || gotPayload["cache_read_tokens"] != int64(5000) || gotPayload["output_tokens"] != int64(300) {
		t.Fatalf("unexpected child turn payload tokens: %+v", gotPayload)
	}
	if gotPayload["total_tokens"] != int64(6300) {
		t.Fatalf("total_tokens = %v, want 6300", gotPayload["total_tokens"])
	}
	if gotPayload["model_provider"] != "google" {
		t.Fatalf("model_provider = %v, want google", gotPayload["model_provider"])
	}
	if gotPayload["repo"] != util.ShortHash("/Users/francis/LocalDocs/Gesta") {
		t.Fatalf("repo = %v, want hashed workspace", gotPayload["repo"])
	}
	if commit == nil {
		t.Fatal("expected second commit")
	}
	if err := commit(); err != nil {
		t.Fatalf("commit second: %v", err)
	}

	// 3. Third collection with no changes emits zero turn.usage events.
	events, _ = antigravityEventsFromSessions(cfg, sessions, t1.Add(time.Minute))
	if countEventsByType(events, turnusage.EventType) != 0 {
		t.Fatalf("third unchanged collection emitted %d turn.usage events, want 0", countEventsByType(events, turnusage.EventType))
	}
}

func TestReadAntigravitySummariesDBExtractsWorkspaceAndParent(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not available")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "conversation_summaries.db")
	sql := `
CREATE TABLE conversation_summaries (
	conversation_id TEXT PRIMARY KEY,
	title TEXT NOT NULL DEFAULT "",
	workspace_uris TEXT NOT NULL DEFAULT "",
	parent_conversation_id TEXT NOT NULL DEFAULT "",
	app_data_dir TEXT NOT NULL DEFAULT "",
	step_count INTEGER NOT NULL DEFAULT 0
);
INSERT INTO conversation_summaries VALUES
	('conv-1', 'Gesta Integration', '["file:///Users/francis/LocalDocs/CloudPilot%20Project/Gesta"]', 'conv-0', 'antigravity-acp', 12),
	('conv-temp', '', '["file:///var/folders/xx/T/t3-antigravity-setup-abc"]', '', 'antigravity-acp', 0);
`
	cmd := exec.Command("sqlite3", dbPath, sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite3: %v: %s", err, string(out))
	}

	metaMap := readAntigravitySummariesDB(context.Background(), dbPath)
	meta, ok := metaMap["conv-1"]
	if !ok {
		t.Fatal("missing conv-1 metadata")
	}
	if meta.Title != "Gesta Integration" {
		t.Fatalf("title = %q, want Gesta Integration", meta.Title)
	}
	if meta.WorkspacePath != "/Users/francis/LocalDocs/CloudPilot Project/Gesta" {
		t.Fatalf("workspace = %q, want decoded path", meta.WorkspacePath)
	}
	if meta.ParentConversationID != "conv-0" {
		t.Fatalf("parent = %q, want conv-0", meta.ParentConversationID)
	}
	if metaMap["conv-temp"].WorkspacePath != "" {
		t.Fatalf("temp setup workspace should be ignored, got %q", metaMap["conv-temp"].WorkspacePath)
	}
}

func TestParseAntigravityTranscriptMapsSummaryPhasesAndUnwrapsTruncatedHandoff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	fullPath := filepath.Join(dir, "transcript_full.jsonl")

	truncatedContent := `<USER_REQUEST>\n<user_request>\nContext handoff (full_thread_summary):\nHistorical context truncated...`
	fullContent := `<USER_REQUEST>\n<user_request>\nContext handoff (full_thread_summary):\nHistorical context...\n\nUser message:\nInvestigate missing Antigravity recap\n</user_request>\n</USER_REQUEST>`

	compactLines := "" +
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-27T01:00:00Z","content":"` + truncatedContent + `","truncated_fields":["content"]}` + "\n" +
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-27T01:00:05Z","model":"gemini-4-neon-high","content":"Checking database now.","tool_calls":[{"name":"run_command","args":{"CommandLine":"psql"}}]}` + "\n" +
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-27T01:00:15Z","model":"gemini-4-neon-high","content":"Found the root cause."}` + "\n"
	fullLines := "" +
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-27T01:00:00Z","content":"` + fullContent + `"}` + "\n"

	if err := os.WriteFile(path, []byte(compactLines), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte(fullLines), 0o600); err != nil {
		t.Fatalf("write full transcript: %v", err)
	}

	session, ok := parseAntigravityTranscript(path, "conv-handoff", antigravityConvMeta{ConversationID: "conv-handoff"})
	if !ok {
		t.Fatal("expected transcript to parse")
	}
	if session.Title != "Investigate missing Antigravity recap" {
		t.Fatalf("title = %q, want unwrapped user message", session.Title)
	}
	if len(session.Messages) != 3 {
		t.Fatalf("messages = %d, want 3: %#v", len(session.Messages), session.Messages)
	}
	if got := firstString(session.Messages[0], "text"); got != "Investigate missing Antigravity recap" {
		t.Fatalf("user text = %q, want unwrapped request", got)
	}
	if got := firstString(session.Messages[1], "summary_phase"); got != transcriptSummaryPhaseProgress {
		t.Fatalf("tool-call assistant summary_phase = %q, want %q", got, transcriptSummaryPhaseProgress)
	}
	if got := firstString(session.Messages[2], "summary_phase"); got != transcriptSummaryPhaseFinal {
		t.Fatalf("final assistant summary_phase = %q, want %q", got, transcriptSummaryPhaseFinal)
	}

	// Without transcript_full.jsonl, a truncated handoff must not leak historical text.
	if err := os.Remove(fullPath); err != nil {
		t.Fatalf("remove full transcript: %v", err)
	}
	noFull, ok := parseAntigravityTranscript(path, "conv-handoff", antigravityConvMeta{ConversationID: "conv-handoff"})
	if !ok {
		t.Fatal("expected transcript without full sibling to parse")
	}
	if len(noFull.Messages) != 2 {
		t.Fatalf("messages without full sibling = %d, want 2 assistant messages only: %#v", len(noFull.Messages), noFull.Messages)
	}
	if firstString(noFull.Messages[0], "role") != "assistant" {
		t.Fatalf("unexpected non-assistant message leaked from truncated handoff: %#v", noFull.Messages[0])
	}
}

func filterEventsByType(events []model.EventEnvelope, eventType string) []model.EventEnvelope {
	var out []model.EventEnvelope
	for _, e := range events {
		if e.EventType == eventType {
			out = append(out, e)
		}
	}
	return out
}
