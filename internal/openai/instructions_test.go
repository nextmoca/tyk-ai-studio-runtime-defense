package openai

import (
	"encoding/json"
	"os"
	"testing"
)

// contextRecords drops instruction records, which instructions_test.go covers.
func contextRecords(records []Record) []Record {
	var out []Record
	for _, record := range records {
		if record.Kind != "instruction" {
			out = append(out, record)
		}
	}
	return out
}

// The shared OpenAI chat fixture names every instruction record the plugin
// must send: source_kind, the exact 0-based field path, and the field written
// back. Tyk AI Studio is OpenAI-compatible, so only that dialect applies.
func TestInstructionRecordsMatchTheSharedFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/instructions/openai_chat.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Body         json.RawMessage `json:"body"`
		Instructions []struct {
			SourceKind string `json:"source_kind"`
			Source     string `json:"source"`
			Path       []any  `json:"path"`
		} `json:"instructions"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	request, support, err := Parse(fixture.Body)
	if err != nil || support != Supported {
		t.Fatalf("Parse() = %v, %v", support, err)
	}
	var instructions []Record
	for _, record := range request.Records() {
		if record.Kind == "instruction" {
			instructions = append(instructions, record)
		}
	}
	if len(instructions) != len(fixture.Instructions) || request.InstructionCount() != len(fixture.Instructions) {
		t.Fatalf("instructions = %#v", instructions)
	}
	texts := map[string]string{}
	for i, want := range fixture.Instructions {
		got := instructions[i]
		if got.SourceKind != want.SourceKind || got.Source != want.Source {
			t.Fatalf("instruction %d = %+v, want %+v", i, got, want)
		}
		texts[got.ID] = "[rewritten]"
	}
	rewritten, changed, err := request.RewriteInstructions(fixture.Body, texts)
	if err != nil || !changed {
		t.Fatalf("RewriteInstructions() = %v, %v", changed, err)
	}
	root, _ := decodeAny(rewritten)
	for _, want := range fixture.Instructions {
		var node any = root
		for _, part := range want.Path {
			switch key := part.(type) {
			case string:
				node = node.(map[string]any)[key]
			case float64:
				node = node.([]any)[int(key)]
			}
		}
		if node != "[rewritten]" {
			t.Fatalf("%v = %v after rewrite", want.Path, node)
		}
	}
	same, changed, err := request.RewriteInstructions(fixture.Body, map[string]string{})
	if err != nil || changed || string(same) != string(fixture.Body) {
		t.Fatal("a rewrite with no entries changed the body")
	}
}
