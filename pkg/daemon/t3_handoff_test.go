package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestT3HandoffTranscripts(t *testing.T) {
	request := "Continue the parser fix."
	history := "Context handoff (full_thread_summary):\n" + strings.Repeat("Old completed work.\n", 1000)
	for _, test := range []struct {
		name string
		text string
		want string
	}{
		{"long combined handoff", history + "\nUser message:\n" + request, request},
		{"context only", history, ""},
		{"delta only", "Context handoff (delta_since_target_last_seen):\nOld work.", ""},
		{"historical user", "[Historical user; user_message; thread=example; item=example]\nOld request.", ""},
		{"historical assistant", "[Historical assistant; assistant_message; same thread and run; item=example]\nOld answer.", ""},
		{"plain request", request, request},
		{"ordinary mention", "Explain Context handoff (full_thread_summary): in T3.", "Explain Context handoff (full_thread_summary): in T3."},
		{"ordinary heading", "Context handoff is the issue.\nPlease inspect it.", "Context handoff is the issue.\nPlease inspect it."},
		{"quoted history", "[Historical user; example]\nExplain this notation.", "[Historical user; example]\nExplain this notation."},
		{"windows newlines", "Context handoff (full_thread_summary):\r\nOld work.\r\nUser message:\r\n" + request, request},
	} {
		t.Run(test.name, func(t *testing.T) {
			codex, _ := codexTranscriptMessages([]codexTranscriptCandidate{{Role: "user", Text: test.text}})
			claude, _ := claudeTranscriptMessagesFromCandidates([]claudeTranscriptCandidate{{Role: "user", Text: test.text}})
			for provider, messages := range map[string][]map[string]interface{}{"codex": codex, "claude": claude} {
				if test.want == "" {
					if len(messages) != 0 {
						t.Fatalf("%s replayed historical context: %#v", provider, messages)
					}
				} else if len(messages) != 1 || messages[0]["text"] != test.want {
					t.Fatalf("%s lost the current request: %#v", provider, messages)
				}
			}
		})
	}
}

func TestT3HandoffPreservesAssistantMessages(t *testing.T) {
	text := "Context handoff (full_thread_summary):\nAn explanation of the format."
	codex, _ := codexTranscriptMessages([]codexTranscriptCandidate{{Role: "assistant", Text: text, MessageID: "answer", Phase: "final_answer"}})
	claude, _ := claudeTranscriptMessagesFromCandidates([]claudeTranscriptCandidate{{Role: "assistant", Text: text, MessageID: "answer", SummaryPhase: "final"}})
	for provider, messages := range map[string][]map[string]interface{}{"codex": codex, "claude": claude} {
		if len(messages) != 1 || messages[0]["text"] != text || messages[0]["message_id"] != "answer" {
			t.Fatalf("%s changed an assistant response: %#v", provider, messages)
		}
	}
}

func TestClaudeT3HandoffTitleAndUsage(t *testing.T) {
	request := "Fix the parser."
	handoff := "Context handoff (full_thread_summary):\n<cwd>/old/repo</cwd><current_date>2026-01-01</current_date>\n" + strings.Repeat("Old work.\n", 2000) + "\nUser message:\n" + request
	parse := func(prompt string) claudeSessionUsage {
		t.Helper()
		userText, err := json.Marshal(prompt)
		if err != nil {
			t.Fatal(err)
		}
		path := writeClaudeTranscript(t, t.TempDir(), claudeSessionUUID, []string{
			`{"type":"user","uuid":"request","sessionId":"` + claudeSessionUUID + `","timestamp":"2026-08-04T10:00:00Z","message":{"role":"user","content":` + string(userText) + `}}`,
			`{"type":"assistant","sessionId":"` + claudeSessionUUID + `","timestamp":"2026-08-04T10:01:00Z","message":{"id":"answer","model":"claude-test","stop_reason":"end_turn","content":[{"type":"text","text":"Done."}],"usage":{"input_tokens":123,"output_tokens":7,"cache_read_input_tokens":11}}}`,
		})
		session, ok := parseClaudeTranscript(path)
		if !ok {
			t.Fatal("transcript did not parse")
		}
		return session
	}
	plain, wrapped := parse(request), parse(handoff)
	if wrapped.Title != plain.Title || len(wrapped.Messages) != 2 || wrapped.Messages[0]["text"] != request {
		t.Fatalf("handoff polluted title or messages: title=%q messages=%#v", wrapped.Title, wrapped.Messages)
	}
	if !reflect.DeepEqual(wrapped.Total, plain.Total) || !reflect.DeepEqual(wrapped.ByModelDay, plain.ByModelDay) || !reflect.DeepEqual(wrapped.Invocations, plain.Invocations) {
		t.Fatal("stripping context changed token accounting")
	}
	if len(wrapped.Turns) != len(plain.Turns) {
		t.Fatal("stripping context changed turn accounting")
	}
}

func TestCodexT3HandoffTranscriptParsing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	lines := []string{
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Context handoff (delta_since_target_last_seen):\nHistorical context only."}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Context handoff (full_thread_summary):\n<cwd>/old/repo</cwd><current_date>2026-01-01</current_date>\nUser message:\nInspect the parser."}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Continue the fix."}]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","id":"answer","phase":"final_answer","content":[{"type":"output_text","text":"Done."}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	messages, truncated, err := readCodexTranscript(path)
	if err != nil || truncated || len(messages) != 3 || messages[0]["text"] != "Inspect the parser." || messages[1]["text"] != "Continue the fix." || messages[2]["message_id"] != "answer" {
		t.Fatalf("parsed messages=%#v truncated=%v err=%v", messages, truncated, err)
	}
}
