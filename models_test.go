package main

import (
	"reflect"
	"testing"
)

func TestCanonicalCatalogFoldsReasoningVariants(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	available := []cursorModel{
		{ModelID: "composer-2.5", DisplayName: "Composer 2.5"},
		{ModelID: "claude-opus-5-thinking-low", DisplayName: "Claude Opus 5 Thinking Low"},
		{ModelID: "claude-opus-5-thinking-high", DisplayName: "Claude Opus 5 Thinking High"},
		{ModelID: "claude-opus-5-thinking-xhigh", DisplayName: "Claude Opus 5 Thinking Xhigh"},
		{ModelID: "gemini-3.7-flash-low", DisplayName: "Gemini 3.7 Flash Low"},
		{ModelID: "gemini-3.7-flash-medium", DisplayName: "Gemini 3.7 Flash Medium"},
		{ModelID: "gemini-3.7-flash-high", DisplayName: "Gemini 3.7 Flash High"},
		{ModelID: "cursor-grok-4.6-high", DisplayName: "Grok 4.6 High"},
		{ModelID: "cursor-grok-4.6-xhigh", DisplayName: "Grok 4.6 Xhigh"},
	}

	catalog := canonicalCatalog(available)
	byID := map[string][]string{}
	for _, model := range catalog {
		if model.Thinking != nil {
			byID[model.ID] = model.Thinking.Levels
		} else {
			byID[model.ID] = nil
		}
	}

	if _, ok := byID["claude-opus-5-thinking-high"]; ok {
		t.Fatal("catalog still publishes a reasoning-specific Claude id")
	}
	if _, ok := byID["gemini-3.7-flash-high"]; ok {
		t.Fatal("catalog still publishes a reasoning-specific Gemini id")
	}
	if _, ok := byID["cursor-grok-4.6-high"]; ok {
		t.Fatal("catalog still publishes Cursor's provider-prefixed Grok id")
	}
	for id, want := range map[string][]string{
		"opus-5":           {"low", "high", "xhigh"},
		"gemini-3.7-flash": {"low", "medium", "high"},
		"grok-4.6":         {"high", "xhigh"},
	} {
		if got := byID[id]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s reasoning levels = %v; want %v", id, got, want)
		}
	}
	if _, ok := byID["composer-2.5"]; !ok {
		t.Fatal("catalog dropped a native model without reasoning suffixes")
	}
}

func TestResolveModelUsesReasoningEffort(t *testing.T) {
	t.Cleanup(func() { current = config{} })

	available := []cursorModel{
		{ModelID: "claude-opus-5-thinking-low"},
		{ModelID: "claude-opus-5-thinking-high"},
		{ModelID: "claude-opus-5-thinking-xhigh"},
		{ModelID: "gemini-3.7-flash-low"},
		{ModelID: "gemini-3.7-flash-medium"},
		{ModelID: "gemini-3.7-flash-high"},
		{ModelID: "cursor-grok-4.6-high"},
		{ModelID: "cursor-grok-4.6-xhigh"},
	}

	for _, tc := range []struct{ model, effort, want string }{
		{"opus-5", "high", "claude-opus-5-thinking-high"},
		{"opus-5", "xhigh", "claude-opus-5-thinking-xhigh"},
		{"gemini-3.7-flash", "medium", "gemini-3.7-flash-medium"},
		{"gemini-3.7-flash", "max", "gemini-3.7-flash-high"},
		{"grok-4.6", "xhigh", "cursor-grok-4.6-xhigh"},
		{"composer-2.5", "high", "composer-2.5"},
	} {
		if got := resolveModel(available, tc.model, tc.effort); got != tc.want {
			t.Errorf("resolveModel(%q, %q) = %q; want %q", tc.model, tc.effort, got, tc.want)
		}
	}
}
