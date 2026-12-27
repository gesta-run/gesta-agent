package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	turnusage "github.com/gesta-run/gesta-agent/pkg/turn"
	"github.com/gesta-run/gesta-agent/pkg/util"
)

const (
	antigravityAgentType       = "antigravity"
	antigravityUsageSource     = "antigravity"
	antigravityTokenAccounting = "antigravity_all_tier_v1"
)

type antigravityConvMeta struct {
	ConversationID       string
	Title                string
	WorkspacePath        string
	ParentConversationID string
	AppDataDir           string
	StepCount            int64
	HasStepCount         bool
}

type antigravityTranscriptRecord struct {
	StepIndex       int                      `json:"step_index"`
	Source          string                   `json:"source"`
	Type            string                   `json:"type"`
	Status          string                   `json:"status"`
	CreatedAt       string                   `json:"created_at"`
	Model           string                   `json:"model"`
	InputTokens     int64                    `json:"input_tokens"`
	CacheReadTokens int64                    `json:"cache_read_tokens"`
	OutputTokens    int64                    `json:"output_tokens"`
	Content         string                   `json:"content"`
	TruncatedFields []string                 `json:"truncated_fields"`
	Error           string                   `json:"error"`
	ToolCalls       []antigravityToolCallRef `json:"tool_calls"`
}

type antigravityToolCallRef struct {
	Name string      `json:"name"`
	Args interface{} `json:"args"`
}

type antigravityStepUsage struct {
	StepIndex int
	Signature string
	Model     string
	Day       string
	Usage     claudeAssistantUsage
}

type antigravityTurnUsage struct {
	TurnID              string
	Status              string
	StartedAt           time.Time
	EndedAt             time.Time
	Model               string
	Usage               claudeAssistantUsage
	Evidence            []turnusage.Evidence
	StepSignatures      []string
	StepUsages          []antigravityStepUsage
	AccountingInherited bool
}

type antigravitySessionUsage struct {
	SessionID           string
	ParentSessionID     string
	AppDataDir          string
	CWD                 string
	Title               string
	FirstEventAt        time.Time
	LastEventAt         time.Time
	AssistantEvents     int
	Models              []string
	ByModelDay          map[claudeModelDayKey]claudeAssistantUsage
	Total               claudeAssistantUsage
	Messages            []map[string]interface{}
	TranscriptTruncated bool
	Turns               []antigravityTurnUsage
	StepSignatures         map[string]struct{}
	AccountingSeedOnly     bool
	AccountingFirstEventAt time.Time
}

func (s antigravitySessionUsage) totalTokens() int64 { return s.Total.TotalTokens() }

func defaultAntigravityDataRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return nil
	}
	return antigravityDataRootsFromHome(home)
}

func antigravityDataRootsFromHome(home string) []string {
	candidates := []string{
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
		filepath.Join(home, ".gemini", "antigravity-ide"),
	}
	acpMatches, _ := filepath.Glob(filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "*", "antigravity-acp"))
	candidates = append(candidates, acpMatches...)

	seen := map[string]struct{}{}
	var roots []string
	for _, candidate := range candidates {
		cleaned := filepath.Clean(candidate)
		if _, dup := seen[cleaned]; dup {
			continue
		}
		info, err := os.Stat(cleaned)
		if err != nil || !info.IsDir() {
			continue
		}
		seen[cleaned] = struct{}{}
		roots = append(roots, cleaned)
	}
	sort.Strings(roots)
	return roots
}

func collectAntigravitySessionsFromRoots(ctx context.Context, roots []string) []antigravitySessionUsage {
	byID := map[string]antigravitySessionUsage{}
	for _, root := range roots {
		metaMap := readAntigravitySummariesDB(ctx, filepath.Join(root, "conversation_summaries.db"))
		pattern := filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript.jsonl")
		paths := findFiles(pattern)
		sort.Strings(paths)
		for _, path := range paths {
			convID := antigravityConvIDFromTranscriptPath(path)
			if convID == "" {
				continue
			}
			meta := metaMap[convID]
			meta.ConversationID = convID
			if meta.AppDataDir == "" {
				meta.AppDataDir = filepath.Base(root)
			}
			if meta.Title == "" {
				meta.Title = readAntigravityAnnotationTitle(filepath.Join(root, "annotations", convID+".pbtxt"))
			}
			if meta.HasStepCount && meta.StepCount == 0 && isAntigravityTempWorkspace(meta.WorkspacePath) {
				continue
			}
			session, ok := parseAntigravityTranscript(path, convID, meta)
			if !ok {
				continue
			}
			if existing, exists := byID[convID]; exists {
				// Keep the fuller observation if the same conversation appears twice.
				if session.AssistantEvents < existing.AssistantEvents {
					continue
				}
			}
			byID[convID] = session
		}
	}

	sessions := make([]antigravitySessionUsage, 0, len(byID))
	for _, session := range byID {
		sessions = append(sessions, session)
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].SessionID < sessions[j].SessionID })
	applyAntigravityForkSuppression(sessions)
	return sessions
}

func antigravityConvIDFromTranscriptPath(path string) string {
	// Expected: <root>/brain/<conv-id>/.system_generated/logs/transcript.jsonl
	logsDir := filepath.Dir(path)
	sysGenDir := filepath.Dir(logsDir)
	convDir := filepath.Dir(sysGenDir)
	convID := strings.TrimSpace(filepath.Base(convDir))
	if convID == "" || convID == "." || convID == string(filepath.Separator) {
		return ""
	}
	return convID
}

func readAntigravitySummariesDB(ctx context.Context, dbPath string) map[string]antigravityConvMeta {
	result := map[string]antigravityConvMeta{}
	if _, err := os.Stat(dbPath); err != nil {
		return result
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return result
	}
	rows, err := sqliteJSON(ctx, dbPath, `select conversation_id, title, workspace_uris, parent_conversation_id, app_data_dir, step_count from conversation_summaries;`)
	if err != nil {
		return result
	}
	for _, row := range rows {
		convID := firstString(row, "conversation_id")
		if convID == "" {
			continue
		}
		meta := antigravityConvMeta{
			ConversationID:       convID,
			Title:                firstString(row, "title"),
			WorkspacePath:        parseAntigravityWorkspaceURI(firstString(row, "workspace_uris")),
			ParentConversationID: firstString(row, "parent_conversation_id"),
			AppDataDir:           firstString(row, "app_data_dir"),
		}
		if steps, ok := asInt64(row["step_count"]); ok {
			meta.StepCount = steps
			meta.HasStepCount = true
		}
		result[convID] = meta
	}
	return result
}

func parseAntigravityWorkspaceURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil {
		if strings.HasPrefix(raw, "file://") {
			uris = []string{raw}
		} else {
			return ""
		}
	}
	for _, item := range uris {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		decoded := decodeFileURI(item)
		if decoded == "" || isAntigravityTempWorkspace(decoded) {
			continue
		}
		return decoded
	}
	return ""
}

func decodeFileURI(raw string) string {
	if !strings.HasPrefix(raw, "file://") {
		return filepath.Clean(raw)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	p := parsed.Path
	if parsed.Host != "" && parsed.Host != "localhost" {
		p = "//" + parsed.Host + p
	}
	if p == "" {
		return ""
	}
	// On Windows file:///C:/path has a leading slash before the drive letter.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return filepath.Clean(p)
}

func isAntigravityTempWorkspace(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	cleaned := filepath.Clean(path)
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "t3-antigravity-setup-") {
		return true
	}
	tempDir := filepath.Clean(os.TempDir())
	if tempDir != "" && (strings.EqualFold(cleaned, tempDir) || strings.HasPrefix(lower, strings.ToLower(tempDir)+string(filepath.Separator))) {
		return true
	}
	return false
}

var pbtxtTitleRE = regexp.MustCompile(`title:\s*"((?:[^"\\]|\\.)*)"`)

func readAntigravityAnnotationTitle(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	matches := pbtxtTitleRE.FindSubmatch(data)
	if len(matches) < 2 {
		return ""
	}
	unquoted, err := strconv.Unquote(`"` + string(matches[1]) + `"`)
	if err != nil {
		return strings.TrimSpace(string(matches[1]))
	}
	return strings.TrimSpace(unquoted)
}

func parseAntigravityTranscript(path, convID string, meta antigravityConvMeta) (antigravitySessionUsage, bool) {
	file, err := os.Open(path)
	if err != nil {
		return antigravitySessionUsage{}, false
	}
	defer file.Close()

	acc := newAntigravityTranscriptAccumulator(convID, meta)
	var fullUserInputs map[int]string
	fullUserInputsLoaded := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, claudeScannerInitialBytes), claudeScannerMaxBytes)
	for scanner.Scan() {
		var record antigravityTranscriptRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(record.Type), "USER_INPUT") &&
			antigravityHasTruncatedField(record.TruncatedFields, "content") {
			if !fullUserInputsLoaded {
				fullUserInputs = readAntigravityFullUserInputs(filepath.Join(filepath.Dir(path), "transcript_full.jsonl"))
				fullUserInputsLoaded = true
			}
			if fullContent, ok := fullUserInputs[record.StepIndex]; ok && fullContent != "" {
				record.Content = fullContent
			}
		}
		acc.add(record)
	}
	if err := scanner.Err(); err != nil {
		return antigravitySessionUsage{}, false
	}
	return acc.result()
}

func antigravityHasTruncatedField(fields []string, target string) bool {
	for _, field := range fields {
		if strings.EqualFold(strings.TrimSpace(field), target) {
			return true
		}
	}
	return false
}

func readAntigravityFullUserInputs(path string) map[int]string {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()

	result := map[int]string{}
	reader := bufio.NewReaderSize(file, claudeScannerInitialBytes)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var record struct {
				StepIndex int    `json:"step_index"`
				Type      string `json:"type"`
				Content   string `json:"content"`
			}
			if json.Unmarshal(line, &record) == nil &&
				strings.EqualFold(strings.TrimSpace(record.Type), "USER_INPUT") &&
				record.Content != "" {
				result[record.StepIndex] = record.Content
			}
		}
		if err != nil {
			break
		}
	}
	return result
}

type antigravityTurnAccumulator struct {
	TurnID         string
	StartedAt      time.Time
	EndedAt        time.Time
	Model          string
	Usage          claudeAssistantUsage
	Evidence       []turnusage.Evidence
	StepSignatures []string
	StepUsages     []antigravityStepUsage
}

type antigravityTranscriptAccumulator struct {
	session                    antigravitySessionUsage
	seenSteps                  map[int]struct{}
	modelsSeen                 map[string]struct{}
	lastModel                  string
	firstUserText              string
	transcriptCandidateIndexes map[string]int
	transcriptCandidates       []claudeTranscriptCandidate
	activeTurn                 *antigravityTurnAccumulator
}

func newAntigravityTranscriptAccumulator(convID string, meta antigravityConvMeta) *antigravityTranscriptAccumulator {
	return &antigravityTranscriptAccumulator{
		session: antigravitySessionUsage{
			SessionID:       convID,
			ParentSessionID: meta.ParentConversationID,
			AppDataDir:      meta.AppDataDir,
			CWD:             meta.WorkspacePath,
			Title:           meta.Title,
			ByModelDay:      map[claudeModelDayKey]claudeAssistantUsage{},
			StepSignatures:  map[string]struct{}{},
		},
		seenSteps:                  map[int]struct{}{},
		modelsSeen:                 map[string]struct{}{},
		transcriptCandidateIndexes: map[string]int{},
	}
}

func (a *antigravityTranscriptAccumulator) add(record antigravityTranscriptRecord) {
	if _, duplicate := a.seenSteps[record.StepIndex]; duplicate {
		return
	}
	a.seenSteps[record.StepIndex] = struct{}{}

	recordType := strings.ToUpper(strings.TrimSpace(record.Type))
	status := strings.ToUpper(strings.TrimSpace(record.Status))

	switch recordType {
	case "USER_INPUT":
		a.handleUserInput(record)
	case "PLANNER_RESPONSE":
		if status == "RUNNING" {
			return
		}
		a.handlePlannerResponse(record, status)
	case "CHECKPOINT":
		if status != "DONE" {
			return
		}
		a.handleCheckpoint(record)
	}
}

func (a *antigravityTranscriptAccumulator) handleUserInput(record antigravityTranscriptRecord) {
	text := extractAntigravityUserText(record.Content)
	if text == "" {
		return
	}
	// A new user prompt terminates any previous unfinished tool-loop turn.
	a.finishActiveTurn("aborted")

	ts, _ := parseClaudeTimestamp(record.CreatedAt)
	a.recordTimestamp(ts)
	if a.firstUserText == "" {
		a.firstUserText = titleFromTranscriptText(text)
	}
	addClaudeTranscriptCandidate(
		&a.transcriptCandidates,
		a.transcriptCandidateIndexes,
		"user",
		text,
		record.CreatedAt,
		"",
		fmt.Sprintf("step:%d", record.StepIndex),
		"",
	)
	a.activeTurn = &antigravityTurnAccumulator{
		TurnID:    fmt.Sprintf("step:%d", record.StepIndex),
		StartedAt: ts,
		Evidence:  []turnusage.Evidence{{Text: text, Weight: 5}},
	}
}

func (a *antigravityTranscriptAccumulator) handlePlannerResponse(record antigravityTranscriptRecord, status string) {
	modelName := strings.TrimSpace(record.Model)
	if modelName != "" {
		a.lastModel = modelName
	} else {
		modelName = a.lastModel
	}

	ts, hasTime := parseClaudeTimestamp(record.CreatedAt)
	if hasTime {
		a.recordTimestamp(ts)
	}

	if text := strings.TrimSpace(record.Content); text != "" {
		phase := transcriptSummaryPhaseProgress
		if len(record.ToolCalls) == 0 {
			phase = transcriptSummaryPhaseFinal
		}
		addClaudeTranscriptCandidate(
			&a.transcriptCandidates,
			a.transcriptCandidateIndexes,
			"assistant",
			text,
			record.CreatedAt,
			modelName,
			fmt.Sprintf("step:%d", record.StepIndex),
			phase,
		)
	}

	usage := antigravityRecordUsage(record)
	sig := antigravityStepSignature(record)
	if !usage.isZero() {
		a.session.StepSignatures[sig] = struct{}{}
		a.addModelUsage(modelName, ts, hasTime, usage)
	}

	if a.activeTurn != nil {
		if hasTime {
			if a.activeTurn.StartedAt.IsZero() {
				a.activeTurn.StartedAt = ts
			}
			a.activeTurn.EndedAt = ts
		}
		if modelName != "" {
			a.activeTurn.Model = modelName
		}
		if !usage.isZero() {
			day := ""
			if hasTime {
				day = ts.Format("2006-01-02")
			}
			a.activeTurn.Usage = a.activeTurn.Usage.add(usage)
			a.activeTurn.StepSignatures = append(a.activeTurn.StepSignatures, sig)
			a.activeTurn.StepUsages = append(a.activeTurn.StepUsages, antigravityStepUsage{
				StepIndex: record.StepIndex, Signature: sig, Model: modelName, Day: day, Usage: usage,
			})
		}
		a.activeTurn.Evidence = append(a.activeTurn.Evidence, antigravityToolEvidence(record.ToolCalls)...)
		if status == "ERROR" {
			a.finishActiveTurn("aborted")
		} else if len(record.ToolCalls) == 0 {
			a.finishActiveTurn("completed")
		}
		return
	}

	// Model invocation with no open human turn (e.g. system-triggered or standalone).
	if !usage.isZero() && hasTime {
		turnStatus := "completed"
		if status == "ERROR" {
			turnStatus = "aborted"
		}
		day := ts.Format("2006-01-02")
		a.session.Turns = append(a.session.Turns, antigravityTurnUsage{
			TurnID:         fmt.Sprintf("internal:%d", record.StepIndex),
			Status:         turnStatus,
			StartedAt:      ts,
			EndedAt:        ts,
			Model:          modelName,
			Usage:          usage,
			Evidence:       antigravityToolEvidence(record.ToolCalls),
			StepSignatures: []string{sig},
			StepUsages: []antigravityStepUsage{{
				StepIndex: record.StepIndex, Signature: sig, Model: modelName, Day: day, Usage: usage,
			}},
		})
	}
}

func (a *antigravityTranscriptAccumulator) handleCheckpoint(record antigravityTranscriptRecord) {
	usage := antigravityRecordUsage(record)
	if usage.isZero() {
		return
	}
	modelName := strings.TrimSpace(record.Model)
	if modelName == "" {
		modelName = a.lastModel
	}
	ts, hasTime := parseClaudeTimestamp(record.CreatedAt)
	if hasTime {
		a.recordTimestamp(ts)
	}
	sig := antigravityStepSignature(record)
	a.session.StepSignatures[sig] = struct{}{}
	a.addModelUsage(modelName, ts, hasTime, usage)

	day := ""
	if hasTime {
		day = ts.Format("2006-01-02")
	}
	stepUsage := antigravityStepUsage{
		StepIndex: record.StepIndex, Signature: sig, Model: modelName, Day: day, Usage: usage,
	}

	if a.activeTurn != nil {
		if hasTime {
			if a.activeTurn.StartedAt.IsZero() {
				a.activeTurn.StartedAt = ts
			}
			a.activeTurn.EndedAt = ts
		}
		if a.activeTurn.Model == "" && modelName != "" {
			a.activeTurn.Model = modelName
		}
		a.activeTurn.Usage = a.activeTurn.Usage.add(usage)
		a.activeTurn.StepSignatures = append(a.activeTurn.StepSignatures, sig)
		a.activeTurn.StepUsages = append(a.activeTurn.StepUsages, stepUsage)
		return
	}

	if hasTime {
		a.session.Turns = append(a.session.Turns, antigravityTurnUsage{
			TurnID:         fmt.Sprintf("checkpoint:%d", record.StepIndex),
			Status:         "completed",
			StartedAt:      ts,
			EndedAt:        ts,
			Model:          modelName,
			Usage:          usage,
			StepSignatures: []string{sig},
			StepUsages:     []antigravityStepUsage{stepUsage},
		})
	}
}

func (a *antigravityTranscriptAccumulator) addModelUsage(modelName string, ts time.Time, hasTime bool, usage claudeAssistantUsage) {
	a.session.AssistantEvents++
	if modelName != "" {
		a.modelsSeen[modelName] = struct{}{}
	}
	day := ""
	if hasTime {
		day = ts.Format("2006-01-02")
	}
	key := claudeModelDayKey{Model: modelName, Day: day}
	a.session.ByModelDay[key] = a.session.ByModelDay[key].add(usage)
	a.session.Total = a.session.Total.add(usage)
}

func (a *antigravityTranscriptAccumulator) recordTimestamp(ts time.Time) {
	if ts.IsZero() {
		return
	}
	if a.session.FirstEventAt.IsZero() || ts.Before(a.session.FirstEventAt) {
		a.session.FirstEventAt = ts
	}
	if ts.After(a.session.LastEventAt) {
		a.session.LastEventAt = ts
	}
}

func (a *antigravityTranscriptAccumulator) finishActiveTurn(status string) {
	if a.activeTurn == nil {
		return
	}
	active := a.activeTurn
	a.activeTurn = nil
	if active.Usage.isZero() || active.StartedAt.IsZero() || active.EndedAt.Before(active.StartedAt) {
		return
	}
	a.session.Turns = append(a.session.Turns, antigravityTurnUsage{
		TurnID:         active.TurnID,
		Status:         status,
		StartedAt:      active.StartedAt,
		EndedAt:        active.EndedAt,
		Model:          active.Model,
		Usage:          active.Usage,
		Evidence:       active.Evidence,
		StepSignatures: active.StepSignatures,
		StepUsages:     active.StepUsages,
	})
}

func (a *antigravityTranscriptAccumulator) result() (antigravitySessionUsage, bool) {
	if strings.TrimSpace(a.session.Title) == "" {
		a.session.Title = a.firstUserText
	}
	a.session.Messages, a.session.TranscriptTruncated = claudeTranscriptMessagesFromCandidates(a.transcriptCandidates)
	session := a.session
	if session.SessionID == "" || (session.AssistantEvents == 0 && len(session.Messages) == 0) {
		return antigravitySessionUsage{}, false
	}
	for name := range a.modelsSeen {
		session.Models = append(session.Models, name)
	}
	sort.Strings(session.Models)

	// Backfill any early CHECKPOINT that lacked a preceding PLANNER_RESPONSE model.
	if len(session.Models) > 0 {
		primary := session.Models[0]
		for i := range session.Turns {
			if session.Turns[i].Model == "" {
				session.Turns[i].Model = primary
			}
			for j := range session.Turns[i].StepUsages {
				if session.Turns[i].StepUsages[j].Model == "" {
					session.Turns[i].StepUsages[j].Model = primary
				}
			}
		}
		if emptyKey := firstEmptyModelKey(session.ByModelDay); emptyKey != nil {
			for key, usage := range session.ByModelDay {
				if key.Model != "" {
					continue
				}
				delete(session.ByModelDay, key)
				target := claudeModelDayKey{Model: primary, Day: key.Day}
				session.ByModelDay[target] = session.ByModelDay[target].add(usage)
			}
		}
	}
	return session, true
}

func firstEmptyModelKey(byModelDay map[claudeModelDayKey]claudeAssistantUsage) *claudeModelDayKey {
	for key := range byModelDay {
		if key.Model == "" {
			k := key
			return &k
		}
	}
	return nil
}

// applyAntigravityForkSuppression suppresses copied prefix turns on forked
// child conversations whose parent_conversation_id is known locally, keeping
// turn.usage and usage.summary aligned with the parent-child boundary.
func applyAntigravityForkSuppression(sessions []antigravitySessionUsage) {
	byID := make(map[string]antigravitySessionUsage, len(sessions))
	for _, s := range sessions {
		byID[s.SessionID] = s
	}
	for i := range sessions {
		parentID := strings.TrimSpace(sessions[i].ParentSessionID)
		if parentID == "" {
			continue
		}
		parent, ok := byID[parentID]
		if !ok || len(parent.StepSignatures) == 0 {
			continue
		}
		for t := range sessions[i].Turns {
			turn := &sessions[i].Turns[t]
			if len(turn.StepSignatures) == 0 {
				continue
			}
			allInherited := true
			for _, sig := range turn.StepSignatures {
				if _, exists := parent.StepSignatures[sig]; !exists {
					allInherited = false
					break
				}
			}
			if !allInherited {
				break
			}
			turn.AccountingInherited = true
			for _, su := range turn.StepUsages {
				subtractAntigravityUsage(&sessions[i], su)
			}
		}
		// Use the earliest non-inherited turn timestamp as the session's
		// accounting start so a fork created after cursor initialization is not
		// mistaken for a pre-cutover historical session.
		var childStart time.Time
		for _, turn := range sessions[i].Turns {
			if turn.AccountingInherited || turn.StartedAt.IsZero() {
				continue
			}
			if childStart.IsZero() || turn.StartedAt.Before(childStart) {
				childStart = turn.StartedAt
			}
		}
		if !childStart.IsZero() {
			sessions[i].AccountingFirstEventAt = childStart
		}
	}
}

func subtractAntigravityUsage(session *antigravitySessionUsage, su antigravityStepUsage) {
	key := claudeModelDayKey{Model: su.Model, Day: su.Day}
	if cur, ok := session.ByModelDay[key]; ok {
		next := claudeAssistantUsage{
			InputTokens:         max(cur.InputTokens-su.Usage.InputTokens, 0),
			OutputTokens:        max(cur.OutputTokens-su.Usage.OutputTokens, 0),
			CacheCreationTokens: max(cur.CacheCreationTokens-su.Usage.CacheCreationTokens, 0),
			CacheReadTokens:     max(cur.CacheReadTokens-su.Usage.CacheReadTokens, 0),
		}
		if next.isZero() {
			delete(session.ByModelDay, key)
		} else {
			session.ByModelDay[key] = next
		}
	}
	session.Total = claudeAssistantUsage{
		InputTokens:         max(session.Total.InputTokens-su.Usage.InputTokens, 0),
		OutputTokens:        max(session.Total.OutputTokens-su.Usage.OutputTokens, 0),
		CacheCreationTokens: max(session.Total.CacheCreationTokens-su.Usage.CacheCreationTokens, 0),
		CacheReadTokens:     max(session.Total.CacheReadTokens-su.Usage.CacheReadTokens, 0),
	}
}

func antigravityRecordUsage(record antigravityTranscriptRecord) claudeAssistantUsage {
	return claudeAssistantUsage{
		InputTokens:         max(record.InputTokens, 0),
		OutputTokens:        max(record.OutputTokens, 0),
		CacheReadTokens:     max(record.CacheReadTokens, 0),
		CacheCreationTokens: 0,
	}
}

func antigravityStepSignature(record antigravityTranscriptRecord) string {
	return util.HashString(strings.Join([]string{
		strconv.Itoa(record.StepIndex),
		strings.ToUpper(strings.TrimSpace(record.Type)),
		strings.TrimSpace(record.CreatedAt),
		strconv.FormatInt(max(record.InputTokens, 0), 10),
		strconv.FormatInt(max(record.CacheReadTokens, 0), 10),
		strconv.FormatInt(max(record.OutputTokens, 0), 10),
	}, "\x00"))
}

func antigravityToolEvidence(calls []antigravityToolCallRef) []turnusage.Evidence {
	var evidence []turnusage.Evidence
	for _, call := range calls {
		if name := strings.TrimSpace(call.Name); name != "" {
			evidence = append(evidence, turnusage.Evidence{Text: name, Weight: 3})
		}
		if call.Args != nil {
			if raw, err := json.Marshal(call.Args); err == nil && string(raw) != "null" && string(raw) != "{}" {
				evidence = append(evidence, turnusage.Evidence{Text: string(raw), Weight: 7})
			}
		}
	}
	return evidence
}

func antigravityModelProvider(modelName string) string {
	lower := strings.ToLower(strings.TrimSpace(modelName))
	switch {
	case strings.Contains(lower, "gemini"):
		return "google"
	case strings.Contains(lower, "claude"):
		return "anthropic"
	case strings.Contains(lower, "gpt"), strings.HasPrefix(lower, "o1"), strings.HasPrefix(lower, "o3"), strings.HasPrefix(lower, "o4"):
		return "openai"
	default:
		return ""
	}
}

// extractAntigravityUserText unwraps the Antigravity and T3 Code ACP XML
// envelopes around user messages so titles, transcripts, and work-type
// classifiers see the user's actual request instead of system boilerplate.
func extractAntigravityUserText(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if inner, ok := extractXMLTag(text, "user_request"); ok {
		text = inner
	} else if inner, ok := extractXMLTag(text, "USER_REQUEST"); ok {
		text = inner
	} else {
		// Handle truncated envelopes where closing tags were cut off.
		text = strings.TrimSpace(strings.TrimPrefix(text, "<USER_REQUEST>"))
		text = strings.TrimSpace(strings.TrimPrefix(text, "<user_request>"))
	}
	text = stripXMLTagBlock(text, "t3_code_instructions")
	text = stripXMLTagBlock(text, "t3_context")
	text = stripXMLTagBlock(text, "ADDITIONAL_METADATA")
	text = stripXMLTagBlock(text, "USER_SETTINGS_CHANGE")
	text = stripXMLTagBlock(text, "runtime_info")
	text = stripXMLTagBlock(text, "workspace_folders")
	text = extractT3UserText(text)
	return strings.TrimSpace(text)
}

func extractXMLTag(text, tag string) (string, bool) {
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	start := strings.Index(text, openTag)
	if start < 0 {
		return "", false
	}
	contentStart := start + len(openTag)
	end := strings.LastIndex(text[contentStart:], closeTag)
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(text[contentStart : contentStart+end]), true
}

func stripXMLTagBlock(text, tag string) string {
	openPrefix := "<" + tag
	closeTag := "</" + tag + ">"
	for {
		start := strings.Index(text, openPrefix)
		if start < 0 {
			break
		}
		// Ensure exact tag name boundary (> or space).
		after := start + len(openPrefix)
		if after >= len(text) || (text[after] != '>' && text[after] != ' ' && text[after] != '\n' && text[after] != '\t') {
			break
		}
		end := strings.Index(text[after:], closeTag)
		if end < 0 {
			break
		}
		text = text[:start] + text[after+end+len(closeTag):]
	}
	return text
}
