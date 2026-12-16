package daemon

import "strings"

// extractT3UserText extracts the current request without replaying prior turns.
// Call this before redaction and truncation so a long handoff cannot hide it.
func extractT3UserText(raw string) string {
	text := strings.TrimSpace(raw)
	heading, _, _ := strings.Cut(text, "\n")
	heading = strings.TrimSuffix(heading, "\r")
	if strings.HasPrefix(heading, "[Historical ") && strings.HasSuffix(heading, "]") &&
		(strings.Contains(heading, "; item=") || strings.Contains(heading, "; thread=")) {
		return ""
	}
	if !strings.HasPrefix(heading, "Context handoff (") || !strings.HasSuffix(heading, "):") {
		return text
	}
	// A context-only message has no current request. T3 also sends the request
	// separately in newer handoff formats.
	text = strings.ReplaceAll(text, "\r\n", "\n")
	const marker = "\nUser message:\n"
	if index := strings.LastIndex(text, marker); index >= 0 {
		return strings.TrimSpace(text[index+len(marker):])
	}
	return ""
}
