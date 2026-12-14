// Package texteditor describes client-executed edits as ordinary functions.
// Keep typed patch operations, freeform patches and editor commands distinct
// so a provider switch never requires translating an edit.
package texteditor

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
)

const (
	// NameApplyPatch is the OpenAI apply_patch dialect ({type, path, diff}).
	NameApplyPatch = "apply_patch"

	// NameTextEditor is the Anthropic text editor dialect ({command, path, ...}).
	NameTextEditor = "str_replace_based_edit_tool"
)

// Operation is an apply_patch operation.
type Operation struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Diff string `json:"diff,omitzero"`
}

// ParseOperation also reads the operation name from an "operation" field,
// either flat or nested as on apply_patch_call items. GPT models use these
// shapes even when the function schema names the field "type".
func ParseOperation(args string) Operation {
	var input struct {
		Operation
		Alias jsontext.Value `json:"operation"`
	}
	if json.Unmarshal([]byte(args), &input) != nil {
		return Operation{}
	}
	op := input.Operation
	switch input.Alias.Kind() {
	case '"':
		if op.Type == "" && json.Unmarshal(input.Alias, &op.Type) != nil {
			return Operation{}
		}
	case '{':
		var nested Operation
		if json.Unmarshal(input.Alias, &nested) != nil {
			return Operation{}
		}
		op.Type, op.Path, op.Diff = cmp.Or(op.Type, nested.Type), cmp.Or(op.Path, nested.Path), cmp.Or(op.Diff, nested.Diff)
	}
	return op
}

func (op Operation) Args() string {
	data, _ := json.Marshal(op)
	return string(data)
}

// Envelope renders the operation as the raw patch envelope Codex's freeform
// apply_patch tool expects as the custom_tool_call input.
func (op Operation) Envelope() string {
	var b strings.Builder
	b.WriteString("*** Begin Patch\n")

	switch op.Type {
	case "create_file":
		b.WriteString("*** Add File: " + op.Path + "\n")
	case "delete_file":
		b.WriteString("*** Delete File: " + op.Path + "\n")
	default:
		b.WriteString("*** Update File: " + op.Path + "\n")
	}

	if op.Diff != "" {
		b.WriteString(op.Diff)
		if !strings.HasSuffix(op.Diff, "\n") {
			b.WriteString("\n")
		}
	}

	b.WriteString("*** End Patch\n")
	return b.String()
}

// IsEnvelope reports whether the input is a raw patch envelope rather than
// the {type, path, diff} JSON arguments form.
func IsEnvelope(input string) bool {
	return strings.HasPrefix(strings.TrimLeft(input, " \t\r\n"), "*** Begin Patch")
}

// ParseEnvelope is only for legacy single-file calls. Never convert a
// multi-file patch or a move into a partial edit.
func ParseEnvelope(input string) Operation {
	if strings.Contains(input, "\n*** Move to: ") {
		return Operation{}
	}
	ops := ParseEnvelopeOperations(input)

	if len(ops) != 1 {
		return Operation{}
	}

	return ops[0]
}

// ParseEnvelopeOperations extracts every file operation from a raw patch
// envelope. The grammar allows multiple Add/Update/Delete hunks per patch;
// body lines belong to the most recent file header. A "*** Move to:" line has
// no {type, path, diff} equivalent and is dropped.
func ParseEnvelopeOperations(input string) []Operation {
	var ops []Operation
	var body []string

	flush := func() {
		if len(ops) == 0 {
			if len(body) == 0 {
				return
			}
			// headerless body — preserve it as a bare update diff
			ops = append(ops, Operation{})
		}

		diff := strings.TrimRight(strings.Join(body, "\n"), "\n")
		if diff != "" {
			diff += "\n"
		}

		ops[len(ops)-1].Diff = diff
		body = nil
	}

	for line := range strings.SplitSeq(input, "\n") {
		switch {
		case strings.HasPrefix(line, "*** Begin Patch"):
			continue
		case strings.HasPrefix(line, "*** End Patch"):
			continue
		case strings.HasPrefix(line, "*** Add File: "):
			flush()
			ops = append(ops, Operation{Type: "create_file", Path: strings.TrimPrefix(line, "*** Add File: ")})
		case strings.HasPrefix(line, "*** Update File: "):
			flush()
			ops = append(ops, Operation{Type: "update_file", Path: strings.TrimPrefix(line, "*** Update File: ")})
		case strings.HasPrefix(line, "*** Delete File: "):
			flush()
			ops = append(ops, Operation{Type: "delete_file", Path: strings.TrimPrefix(line, "*** Delete File: ")})
		case strings.HasPrefix(line, "*** Move to: "):
			continue
		default:
			body = append(body, line)
		}
	}

	flush()
	return ops
}

// FreeformDescription keeps a patch in one custom tool input, including
// multiple file operations and renames.
const FreeformDescription = "Edit files by passing one complete patch in input. Start with *** Begin Patch and finish with *** End Patch. Include every file operation and any *** Move to: lines."

// FunctionTool uses the same schema on every upstream. Responses otherwise
// makes optional fields (such as insert_line on a view) required.
func FunctionTool(t provider.Tool) provider.Tool {
	fn := provider.Tool{
		Name: t.Name, Strict: new(false), Async: t.Async,
		Deferred: t.Deferred, InputScoped: t.InputScoped,
	}
	if t.Name == NameApplyPatch {
		fn.Description, fn.Parameters = applyPatchDescription, applyPatchSchema()
	} else {
		fn.Name, fn.Description, fn.Parameters = NameTextEditor, textEditorDescription, textEditorSchema()
		if t.MaxCharacters > 0 {
			fn.Description += fmt.Sprintf(" View results may be truncated to %d characters.", t.MaxCharacters)
		}
	}
	return fn
}

const applyPatchDescription = `Create, update, or delete one file per call in the workspace. ` +
	`Updates are expressed as V4A diffs: one or more hunks, each introduced by a line containing "@@" ` +
	`(optionally followed by the enclosing function or class as a locator), ` +
	`where removed lines start with "-", added lines with "+", and unchanged context lines with a single space. ` +
	`Include about 3 unchanged context lines around each change so the hunk applies unambiguously.`

func applyPatchSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"type": map[string]any{
				"type":        "string",
				"enum":        []string{"create_file", "update_file", "delete_file"},
				"description": "The operation to perform.",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Path of the file, relative to the workspace root.",
			},
			"diff": map[string]any{
				"type": "string",
				"description": "For create_file: the full contents of the new file, every line prefixed with \"+\". " +
					"For update_file: a V4A diff of the changes. Omit for delete_file.",
			},
		},
		"required": []string{"type", "path"},
	}
}

const textEditorDescription = `View and edit text files in the workspace. Supply only the parameters for the chosen command. ` +
	`Use "view" to read a file (optionally a line range) or list a directory, "create" to write a new file, ` +
	`"str_replace" to replace text that occurs exactly once in a file, and "insert" to add text after a given line. ` +
	`For str_replace, old_str must match the file contents exactly (including whitespace) at exactly one location; ` +
	`include enough surrounding lines to make it unique.`

func textEditorSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{
				"type":        "string",
				"enum":        []string{"view", "create", "str_replace", "insert"},
				"description": "The command to run.",
			},
			"path": map[string]any{
				"type":        "string",
				"description": "Path to the file or directory.",
			},
			"view_range": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "integer"},
				"description": "Optional [start, end] line range for view (1-indexed, -1 for end of file).",
			},
			"file_text": map[string]any{
				"type":        "string",
				"description": "Contents of the new file for create.",
			},
			"old_str": map[string]any{
				"type":        "string",
				"description": "Exact text to replace for str_replace.",
			},
			"new_str": map[string]any{
				"type":        "string",
				"description": "Replacement text for str_replace.",
			},
			"insert_line": map[string]any{
				"type":        "integer",
				"description": "Line number after which to insert text (0 for beginning of file).",
			},
			"insert_text": map[string]any{
				"type":        "string",
				"description": "Text to insert for insert.",
			},
		},
		"required": []string{"command", "path"},
	}
}
