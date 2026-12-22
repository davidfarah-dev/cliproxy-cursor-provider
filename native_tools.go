package main

import "fmt"

// Cursor can request its built-in workspace tools even when this client only
// advertises MCP tools. Answer explicitly so it can use the caller's tools.
// The proxy must not execute a command or read a caller path on the server.
func (p *pendingRun) rejectNativeTool(exec *execServerMessage) error {
	cause := fmt.Errorf("native operation %s is unavailable in this gateway; use an advertised MCP tool", exec.NativeKind)
	detail := map[string]any{"error": cause.Error(), "path": exec.NativeArgs["path"]}
	field, variant := "", "error"
	switch exec.NativeKind {
	case "readArgs":
		field = "readResult"
	case "redactedReadArgs":
		field = "redactedReadResult"
	case "writeArgs":
		field = "writeResult"
	case "grepArgs":
		field = "grepResult"
		delete(detail, "path")
	case "lsArgs":
		field = "lsResult"
	case "shellArgs":
		field, variant = "shellResult", "spawnError"
		detail = map[string]any{"command": exec.NativeArgs["command"], "workingDirectory": exec.NativeArgs["workingDirectory"], "error": cause.Error()}
	case "shellStreamArgs":
		field, variant = "shellStream", "rejected"
		detail = map[string]any{"command": exec.NativeArgs["command"], "workingDirectory": exec.NativeArgs["workingDirectory"], "reason": cause.Error()}
	default:
		return cause
	}
	if err := p.writeMessage(map[string]any{"execClientMessage": map[string]any{
		"id": exec.ID, "execId": exec.ExecID, field: map[string]any{variant: detail},
	}}); err != nil {
		return err
	}
	return p.writeMessage(map[string]any{"execClientControlMessage": map[string]any{"streamClose": map[string]any{"id": exec.ID}}})
}
