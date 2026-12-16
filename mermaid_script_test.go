package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestSanitizeMermaidSource(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "semicolon in a mixed-case participant message",
			input: "sequenceDiagram\n  Alice->>Bob: Hello; how are you?",
			want:  "sequenceDiagram\n  Alice->>Bob: Hello, how are you?",
		},
		{
			name:  "uppercase participants still work",
			input: "sequenceDiagram\n  ALICE->>BOB: a; b",
			want:  "sequenceDiagram\n  ALICE->>BOB: a, b",
		},
		{
			name:  "every semicolon in the message is replaced",
			input: "sequenceDiagram\n  Alice->>Bob: a; b; c",
			want:  "sequenceDiagram\n  Alice->>Bob: a, b, c",
		},
		{
			name:  "dashed reply",
			input: "sequenceDiagram\n  Bob-->>Alice: a; b",
			want:  "sequenceDiagram\n  Bob-->>Alice: a, b",
		},
		{
			name:  "solid and dashed open arrows",
			input: "sequenceDiagram\n  Alice->Bob: a; b\n  Bob-->Alice: c; d",
			want:  "sequenceDiagram\n  Alice->Bob: a, b\n  Bob-->Alice: c, d",
		},
		{
			name:  "cross and async arrows",
			input: "sequenceDiagram\n  Alice-xBob: a; b\n  Alice--xBob: c; d\n  Alice-)Bob: e; f\n  Alice--)Bob: g; h",
			want:  "sequenceDiagram\n  Alice-xBob: a, b\n  Alice--xBob: c, d\n  Alice-)Bob: e, f\n  Alice--)Bob: g, h",
		},
		{
			name:  "activation markers",
			input: "sequenceDiagram\n  Alice->>+Bob: a; b\n  Bob-->>-Alice: c; d",
			want:  "sequenceDiagram\n  Alice->>+Bob: a, b\n  Bob-->>-Alice: c, d",
		},
		{
			name:  "indentation is preserved",
			input: "sequenceDiagram\n\t  Alice->>Bob: a; b",
			want:  "sequenceDiagram\n\t  Alice->>Bob: a, b",
		},
		{
			name:  "lines that are not messages are untouched",
			input: "sequenceDiagram\n  participant Alice\n  Note over Alice: a; b",
			want:  "sequenceDiagram\n  participant Alice\n  Note over Alice: a; b",
		},
		{
			name:  "other diagram types are untouched",
			input: "graph TD\n  Alice->>Bob: a; b",
			want:  "graph TD\n  Alice->>Bob: a; b",
		},
	}
	inputs := make([]string, len(tests))
	for i, tc := range tests {
		inputs[i] = tc.input
	}
	got := sanitizeInNode(t, inputs)
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if diff := cmp.Diff(tc.want, got[i]); diff != "" {
				t.Errorf("sanitized source mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// sanitizeInNode runs the embedded render-mermaid.js under Node, with the
// browser globals stubbed out, and returns sanitizeMermaidSource applied to
// each input. The test is skipped when Node is not installed.
func sanitizeInNode(t *testing.T, inputs []string) []string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	payload, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	const harness = `
const vm = require("vm");
const source = require("fs").readFileSync(0, "utf8");
const sandbox = {
  mermaid: { initialize() {} },
  matchMedia: () => ({ matches: false }),
  document: { querySelectorAll: () => [] },
};
vm.createContext(sandbox);
vm.runInContext(source, sandbox);
const inputs = JSON.parse(process.argv[1]);
console.log(JSON.stringify(inputs.map((input) => sandbox.sanitizeMermaidSource(input))));
`
	cmd := exec.CommandContext(t.Context(), node, "-e", harness, string(payload))
	cmd.Stdin = bytes.NewReader(renderMermaidScript)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, stderr.String())
	}
	var got []string
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode node output %q: %v", out, err)
	}
	return got
}
