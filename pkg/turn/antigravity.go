package turn

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gesta-run/gesta-agent/pkg/atomicfile"
	"github.com/gesta-run/gesta-agent/pkg/util"
)

const antigravityCursorFile = "antigravity-turn-cursors-v1.json"

type AntigravitySession struct {
	SessionIDHash string
	FirstEventAt  time.Time
	SeedOnly      bool
	Turns         []AntigravityTurn
}

type AntigravityTurn struct {
	TurnID        string
	Status        string
	Title         string
	StartedAt     time.Time
	EndedAt       time.Time
	Model         string
	Repo          string
	Tokens        TokenTotals
	Evidence      []Evidence
	ModelProvider string
	Inherited     bool
}

func CollectAntigravity(cfg Config, sessions []AntigravitySession, observedAt time.Time) ([]Usage, func() error, error) {
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	store, err := loadAntigravityCursorStore(cfg.DataDir)
	if err != nil {
		return nil, nil, err
	}
	firstCollection := strings.TrimSpace(store.InitializedAt) == ""
	initializedAt, _ := time.Parse(time.RFC3339Nano, store.InitializedAt)
	next := cloneClaudeCursorStore(store)
	dirty := firstCollection
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].SessionIDHash < sessions[j].SessionIDHash })

	var events []Usage
	for _, session := range sessions {
		if strings.TrimSpace(session.SessionIDHash) == "" {
			continue
		}
		cursor, exists := next.Sessions[session.SessionIDHash]
		if cursor.SeenTurnHashes == nil {
			cursor.SeenTurnHashes = map[string]bool{}
		}
		emit := !session.SeedOnly && !firstCollection && (exists || !session.FirstEventAt.Before(initializedAt))
		if !exists {
			dirty = true
		}
		sort.Slice(session.Turns, func(i, j int) bool {
			if !session.Turns[i].EndedAt.Equal(session.Turns[j].EndedAt) {
				return session.Turns[i].EndedAt.Before(session.Turns[j].EndedAt)
			}
			return session.Turns[i].TurnID < session.Turns[j].TurnID
		})
		for _, turn := range session.Turns {
			turnIDHash := util.HashString(strings.TrimSpace(turn.TurnID))
			if turn.TurnID == "" || turn.Tokens.Total() <= 0 || turn.StartedAt.IsZero() || turn.EndedAt.Before(turn.StartedAt) {
				continue
			}
			if !claudeTurnAfterCursor(cursor, turn.EndedAt, turnIDHash) {
				continue
			}
			if emit && !turn.Inherited {
				status := strings.ToLower(strings.TrimSpace(turn.Status))
				if status != "aborted" {
					status = "completed"
				}
				events = append(events, Usage{
					EventID:       stableEventID(cfg.DaemonID, session.SessionIDHash, turnIDHash),
					SessionIDHash: session.SessionIDHash,
					TurnIDHash:    turnIDHash,
					Status:        status,
					Title:         turn.Title,
					StartedAt:     turn.StartedAt.UTC(),
					EndedAt:       turn.EndedAt.UTC(),
					Model:         turn.Model,
					Repo:          turn.Repo,
					ModelProvider: turn.ModelProvider,
					Tokens:        turn.Tokens,
					WorkType:      classifyEvidence(turn.Evidence),
					TotalEncoding: cfg.TotalEncoding,
				})
			}
			advanceClaudeCursor(&cursor, turn.EndedAt, turnIDHash)
			dirty = true
		}
		next.Sessions[session.SessionIDHash] = cursor
	}
	if firstCollection {
		next.InitializedAt = observedAt.UTC().Format(time.RFC3339Nano)
	}
	if !dirty {
		return events, nil, nil
	}
	return events, func() error { return saveAntigravityCursorStore(cfg.DataDir, next) }, nil
}

func loadAntigravityCursorStore(dataDir string) (claudeCursorStore, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, antigravityCursorFile))
	if os.IsNotExist(err) {
		return claudeCursorStore{Sessions: map[string]claudeSessionCursor{}}, nil
	}
	if err != nil {
		return claudeCursorStore{}, err
	}
	var store claudeCursorStore
	if err := json.Unmarshal(data, &store); err != nil {
		return claudeCursorStore{}, err
	}
	if store.Sessions == nil {
		store.Sessions = map[string]claudeSessionCursor{}
	}
	return store, nil
}

func saveAntigravityCursorStore(dataDir string, store claudeCursorStore) error {
	return atomicfile.WriteJSON(filepath.Join(dataDir, antigravityCursorFile), store)
}
