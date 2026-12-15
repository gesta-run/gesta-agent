package daemon

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/gesta-run/gesta-agent/pkg/model"
)

func TestClaudeAdapterNotFoundWithoutCLIOrProjects(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())

	result, events := ClaudeCodeAdapter{}.Collect(context.Background(), Config{DataDir: t.TempDir()})

	if result.Status.Detected || result.Status.Status != "not_found" {
		t.Fatalf("status = %#v, want not_found", result.Status)
	}
	if len(events) != 0 {
		t.Fatalf("events = %d, want none", len(events))
	}
}

func TestClaudeAdapterCollectsTranscriptsWithoutCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	writeClaudeTranscript(t, home, claudeSessionUUID, []string{
		claudeUserLine("first task"),
		claudeAssistantLine("claude-opus-4-8", "2026-06-20T10:01:00.000Z", 100, 200, 0, 0),
	})

	result, events := ClaudeCodeAdapter{}.Collect(context.Background(), Config{DataDir: t.TempDir()})

	if !result.Status.Detected || result.Status.Status != "transcript_only" || result.Status.Version != "" {
		t.Fatalf("status = %#v, want detected transcript_only without version", result.Status)
	}
	discovery := findClaudeAdapterEvent(t, events, "agent.discovery")
	if _, ok := discovery.Payload["binary_path_hash"]; ok {
		t.Fatalf("discovery payload = %#v, want no binary hash without a CLI", discovery.Payload)
	}
	findClaudeAdapterEvent(t, events, "claude_code.usage_summary")
}

func TestClaudeAdapterReportsCLIVersionWhenOnPATH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires a POSIX shell")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(claudeProjectsDir(), 0o755); err != nil {
		t.Fatalf("mkdir projects: %v", err)
	}
	binDir := t.TempDir()
	script := "#!/bin/sh\necho '9.9.9 (Claude Code)'\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(script), 0o700); err != nil {
		t.Fatalf("write claude stub: %v", err)
	}
	t.Setenv("PATH", binDir)

	result, events := ClaudeCodeAdapter{}.Collect(context.Background(), Config{DataDir: t.TempDir()})

	if result.Status.Status != "ok" || result.Status.Version == "" {
		t.Fatalf("status = %#v, want ok with version", result.Status)
	}
	discovery := findClaudeAdapterEvent(t, events, "agent.discovery")
	if discovery.Payload["binary_path_hash"] == nil {
		t.Fatalf("discovery payload = %#v, want binary hash", discovery.Payload)
	}
}

func findClaudeAdapterEvent(t *testing.T, events []model.EventEnvelope, eventType string) model.EventEnvelope {
	t.Helper()
	for _, event := range events {
		if event.EventType == eventType {
			return event
		}
	}
	t.Fatalf("missing %s event in %d events", eventType, len(events))
	return model.EventEnvelope{}
}
