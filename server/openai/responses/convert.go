package responses

import (
	"cmp"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"mime"
	"path"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
	"github.com/adrianliechti/wingman/pkg/provider/tools/texteditor"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"
	"github.com/adrianliechti/wingman/pkg/tool"
	"github.com/adrianliechti/wingman/server/files"
	"github.com/adrianliechti/wingman/server/openai/shared"
)

func toToolOptions(v *ToolChoice) *provider.ToolOptions {
	if v == nil {
		return nil
	}

	choice := provider.ToolChoiceAuto

	switch v.Mode {
	case ToolChoiceModeNone:
		choice = provider.ToolChoiceNone
	case ToolChoiceModeRequired:
		choice = provider.ToolChoiceAny
	}

	if v.Hosted != nil && v.Hosted.Type == string(ToolTypeComputerPreview) {
		return &provider.ToolOptions{Choice: provider.ToolChoiceAny, Allowed: []string{computeruse.Name}}
	}
	var allowed []string

	for _, t := range v.AllowedTools {
		if t.Type == string(ToolTypeFunction) && t.Name != "" {
			allowed = append(allowed, t.Name)
		}
	}

	return &provider.ToolOptions{Choice: choice, Allowed: allowed}
}

func toMessages(items []InputItem, instructions string) ([]provider.Message, error) {
	result := make([]provider.Message, 0)

	if instructions != "" {
		result = append(result, provider.Message{
			Role:    provider.MessageRoleSystem,
			Content: []provider.Content{provider.TextContent(instructions)},
		})
	}

	var pendingReasoning []provider.Content
	var pendingCalls []provider.Content
	var pendingResults []provider.Content
	var hostedSearchIDs []string
	var implicitNamespaces map[string]bool
	var localShellIDs map[string]string

	flushCalls := func() {
		if len(pendingCalls) == 0 && len(pendingReasoning) == 0 {
			return
		}

		result = append(result, provider.Message{
			Role:    provider.MessageRoleAssistant,
			Content: append(pendingReasoning, pendingCalls...),
		})

		pendingReasoning = nil
		pendingCalls = nil
	}

	flushResults := func() {
		if len(pendingResults) == 0 {
			return
		}

		result = append(result, provider.Message{
			Role:    provider.MessageRoleUser,
			Content: pendingResults,
		})

		pendingResults = nil
	}

	for i, item := range items {
		switch item.Type {
		case InputItemTypeMessage:
			if item.InputMessage == nil {
				continue
			}

			m := item.InputMessage

			role := toMessageRole(m.Role)
			if role == "" {
				return nil, &shared.Error{
					Param:   fmt.Sprintf("input[%d].role", i),
					Message: fmt.Sprintf("Invalid value: '%s'. Supported values are: 'system', 'developer', 'user', 'assistant'.", m.Role),
				}
			}

			content, err := toInputContent(m.Content)
			if err != nil {
				return nil, err
			}

			if role == provider.MessageRoleAssistant {
				// Calls preceding this message must stay ahead of its text.
				if len(pendingCalls) > 0 {
					flushCalls()
				}
				flushResults()

				content = append(pendingReasoning, content...)
				pendingReasoning = nil

				if len(content) > 0 {
					result = append(result, provider.Message{
						Role:    provider.MessageRoleAssistant,
						Phase:   provider.MessagePhase(m.Phase),
						Content: content,
					})
				}
			} else {
				flushCalls()
				flushResults()

				if len(content) > 0 {
					result = append(result, provider.Message{
						Role:    role,
						Content: content,
					})
				}
			}

		case InputItemTypeReasoning:
			if item.InputReasoning == nil {
				continue
			}

			signature, redacted, err := parseReasoningEncryptedContent(item.InputReasoning.EncryptedContent)
			if err != nil {
				return nil, err
			}
			r := provider.Reasoning{ID: item.InputReasoning.ID, Signature: signature, Redacted: redacted}

			for _, part := range item.InputReasoning.Summary {
				if part.Type == "summary_text" {
					r.Summary = append(r.Summary, provider.Part{Index: len(r.Summary), Text: part.Text})
				}
			}

			if len(item.InputReasoning.Content) > 0 && string(item.InputReasoning.Content) != "null" {
				var parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}

				if err := json.Unmarshal(item.InputReasoning.Content, &parts); err == nil {
					for _, part := range parts {
						if part.Type == "reasoning_text" {
							r.Content = append(r.Content, provider.Part{Index: len(r.Content), Text: part.Text})
						}
					}
				}
			}

			if r.Signature == "" && r.SummaryText() == "" && r.Text() == "" {
				continue
			}

			// Signed reasoning belongs at this point in the timeline, not
			// ahead of earlier calls or results buffered for grouping.
			if len(pendingCalls) > 0 {
				flushCalls()
			}
			flushResults()
			pendingReasoning = append(pendingReasoning, provider.ReasoningContent(r))

		case InputItemTypeCompaction:
			if item.InputCompaction == nil {
				continue
			}

			flushCalls()
			flushResults()

			if item.InputCompaction.Content != "" || item.InputCompaction.EncryptedContent != "" {
				result = append(result, provider.Message{
					Role: provider.MessageRoleAssistant,
					Content: []provider.Content{
						provider.CompactionContent(provider.Compaction{
							ID:        item.InputCompaction.ID,
							Content:   item.InputCompaction.Content,
							Signature: item.InputCompaction.EncryptedContent,
						}),
					},
				})
			}

		case InputItemTypeAdditionalTools:
			addition := item.InputAdditionalTools
			if addition == nil {
				continue
			}
			if addition.Role != "" && addition.Role != MessageRoleDeveloper {
				return nil, &shared.Error{Param: fmt.Sprintf("input[%d].role", i), Message: "additional_tools requires the developer role"}
			}
			var portable []Tool
			for _, t := range addition.Tools {
				if supportedToolType(t.Type) {
					portable = append(portable, t)
				}
			}
			tools, err := toTools(portable)
			if err != nil {
				return nil, err
			}
			if len(tools) > 0 {
				flushCalls()
				flushResults()
				result = append(result, provider.Message{Content: []provider.Content{
					{AdditionalTools: &provider.AdditionalTools{ID: addition.ID, Tools: tools}},
				}})
			}

		case InputItemTypeConfigurationUpdate:
			if item.InputConfigurationUpdate == nil {
				continue
			}

			flushCalls()
			flushResults()

			result = append(result, provider.Message{
				Content: []provider.Content{
					provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{
						ReasoningEffort: provider.Effort(item.InputConfigurationUpdate.Reasoning.Effort),
					}),
				},
			})

		case InputItemTypeFunctionCall:
			if item.InputFunctionCall == nil {
				continue
			}

			flushResults()

			call := item.InputFunctionCall
			// Responses gives loaded top-level functions an implicit
			// namespace. Other backends would flatten lookup into lookup_lookup.
			namespace := call.Namespace
			if namespace == call.Name && implicitNamespaces[call.Name] {
				namespace = ""
			}

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        call.CallID,
				Async:     call.Async,
				Name:      call.Name,
				Namespace: namespace,
				Arguments: call.Arguments,
			}))

		case InputItemTypeFunctionCallOutput:
			if item.InputFunctionCallOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputFunctionCallOutput
			if output.CallID == "" && output.Name == "" {
				return nil, &shared.Error{
					Param:   "input",
					Message: "A function call output without a call_id requires a name.",
				}
			}

			parts, err := toParts(output.Output)
			if err != nil {
				return nil, err
			}

			pendingResults = append(pendingResults, provider.ToolResultContent(provider.ToolResult{
				ID:        output.CallID,
				Name:      output.Name,
				Namespace: output.Namespace,
				Parts:     parts,
			}))

		case InputItemTypeApplyPatchCall:
			if item.InputApplyPatchCall == nil {
				continue
			}

			flushResults()

			call := item.InputApplyPatchCall
			args := (texteditor.Operation{Type: call.Operation.Type, Path: call.Operation.Path, Diff: call.Operation.Diff}).Args()

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        call.CallID,
				Kind:      provider.ToolKindTextEditor,
				Name:      "apply_patch",
				Arguments: args,
			}))

		case InputItemTypeApplyPatchCallOutput:
			if item.InputApplyPatchCallOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputApplyPatchCallOutput

			parts, err := toParts(output.Output)
			if err != nil {
				return nil, err
			}

			result := provider.ToolResult{ID: output.CallID, Kind: provider.ToolKindTextEditor, Parts: parts}
			if output.Status == "failed" {
				result.Status = provider.ToolResultFailed
			}
			pendingResults = append(pendingResults, provider.ToolResultContent(result))

		case InputItemTypeCustomToolCall:
			if item.InputCustomToolCall == nil {
				continue
			}

			flushResults()

			call := item.InputCustomToolCall

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        call.CallID,
				Async:     call.Async,
				Kind:      provider.ToolKindCustom,
				Name:      call.Name,
				Namespace: call.Namespace,
				Arguments: call.Input,
			}))

		case InputItemTypeCustomToolCallOutput:
			if item.InputCustomToolCallOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputCustomToolCallOutput

			parts, err := toParts(output.Output)
			if err != nil {
				return nil, err
			}

			result := provider.ToolResult{
				ID:    output.CallID,
				Kind:  provider.ToolKindCustom,
				Parts: parts,
			}
			if output.Status == "failed" || output.Status == "incomplete" {
				result.Status = provider.ToolResultFailed
			}
			pendingResults = append(pendingResults, provider.ToolResultContent(result))

		case "web_search_call":
			flushCalls()
			flushResults()
			if item.WebSearch != nil {
				action, _ := json.Marshal(item.WebSearch.Action, json.Deterministic(true))
				result = append(result, provider.AssistantMessage("[web_search "+item.WebSearch.Status+"] "+string(action)))
			}
		case InputItemTypeComputerCall:
			if item.InputComputerCall == nil {
				continue
			}

			flushResults()

			call := item.InputComputerCall
			args, err := toComputerCallArgs(i, call)
			if err != nil {
				return nil, err
			}

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        call.CallID,
				Kind:      provider.ToolKindComputer,
				Name:      computeruse.Name,
				Arguments: args,
			}))

		case InputItemTypeComputerCallOutput:
			if item.InputComputerCallOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputComputerCallOutput
			parts, err := computerOutputParts(output.Output)
			if err != nil {
				return nil, err
			}

			result := provider.ToolResult{
				ID:    output.CallID,
				Kind:  provider.ToolKindComputer,
				Parts: parts,
			}

			if output.Status == "failed" || output.Status == "incomplete" {
				result.Status = provider.ToolResultFailed
			}
			if len(output.AcknowledgedSafetyChecks) > 0 {
				result.Payload, _ = json.Marshal(output.AcknowledgedSafetyChecks)
			}

			pendingResults = append(pendingResults, provider.ToolResultContent(result))

		case InputItemTypeShellCall, InputItemTypeLocalShellCall:
			if item.InputShellCall == nil {
				continue
			}

			flushResults()

			call := item.InputShellCall

			name := shell.NameShell
			if item.Type == InputItemTypeLocalShellCall {
				name = shell.NameLocalShell
				if call.ID != "" && call.CallID != "" {
					if localShellIDs == nil {
						localShellIDs = make(map[string]string)
					}
					localShellIDs[call.ID] = call.CallID
				}
			}

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        cmp.Or(call.CallID, call.ID),
				Kind:      provider.ToolKindShell,
				Name:      name,
				Arguments: string(call.Action),
			}))

		case InputItemTypeShellCallOutput, InputItemTypeLocalShellCallOutput:
			if item.InputShellCallOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputShellCallOutput

			result := provider.ToolResult{ID: cmp.Or(output.CallID, output.ID), Kind: provider.ToolKindShell}
			if output.Status == "failed" || output.Status == "incomplete" {
				result.Status = provider.ToolResultFailed
			}
			var text string
			if item.Type == InputItemTypeLocalShellCallOutput {
				result.ID = cmp.Or(output.CallID, localShellIDs[output.ID], output.ID)
				if output.Output.Kind() != '"' || json.Unmarshal(output.Output, &text) != nil {
					return nil, fmt.Errorf("local_shell_call_output requires text output")
				}
			} else {
				// Keep each stdout, stderr and outcome together in the function result.
				var chunks []struct {
					Outcome struct {
						Type     string `json:"type"`
						ExitCode int    `json:"exit_code"`
					} `json:"outcome"`
				}
				if output.Output.Kind() != '[' || json.Unmarshal(output.Output, &chunks) != nil {
					return nil, fmt.Errorf("shell_call_output requires an output array")
				}
				for _, c := range chunks {
					if c.Outcome.Type == "timeout" || c.Outcome.ExitCode != 0 {
						result.Status = provider.ToolResultFailed
					}
				}
				data, err := json.Marshal(struct {
					Output          jsontext.Value `json:"output"`
					MaxOutputLength *int           `json:"max_output_length,omitzero"`
				}{output.Output, output.MaxOutputLength})
				if err != nil {
					return nil, err
				}
				text = string(data)
			}
			result.Parts = []provider.Part{{Text: text}}
			pendingResults = append(pendingResults, provider.ToolResultContent(result))

		case InputItemTypeToolSearchCall:
			if item.InputToolSearchCall == nil {
				continue
			}

			flushResults()

			call := item.InputToolSearchCall
			searchCallID := call.CallID
			if searchCallID == "" {
				// Hosted calls have a null call_id. Retain their order when
				// several searches run before the first result.
				searchCallID = strings.TrimPrefix(call.ID, "tsc_")
				if searchCallID == "" {
					searchCallID = fmt.Sprintf("search_%d", i)
				}
				hostedSearchIDs = append(hostedSearchIDs, searchCallID)
			}

			pendingCalls = append(pendingCalls, provider.ToolCallContent(provider.ToolCall{
				ID:        searchCallID,
				Kind:      provider.ToolKindToolSearch,
				Name:      "tool_search",
				Execution: call.Execution,
				Arguments: string(call.Arguments),
			}))

		case InputItemTypeToolSearchOutput:
			if item.InputToolSearchOutput == nil {
				continue
			}

			flushCalls()

			output := item.InputToolSearchOutput
			id := output.CallID
			if id == "" && len(hostedSearchIDs) > 0 {
				id, hostedSearchIDs = hostedSearchIDs[0], hostedSearchIDs[1:]
			}

			result := toolsearch.Result(id, output.Execution, output.Status, output.Tools)
			for _, loaded := range toolsearch.Tools(result.Payload) {
				if len(loaded.Tools) == 0 {
					if implicitNamespaces == nil {
						implicitNamespaces = map[string]bool{}
					}
					implicitNamespaces[loaded.Name] = true
				}
			}
			pendingResults = append(pendingResults, provider.ToolResultContent(result))

		case InputItemTypeCompactionTrigger:
			flushCalls()
			flushResults()

			result = append(result, provider.Message{
				Content: []provider.Content{provider.CompactionTriggerContent()},
			})
		}
	}

	flushCalls()
	flushResults()

	return result, nil
}

func requestTools(tools []Tool, items []InputItem) []Tool {
	result := append([]Tool(nil), tools...)

	for _, item := range items {
		if item.Type != InputItemTypeAdditionalTools || item.InputAdditionalTools == nil {
			continue
		}

		for _, additionalTool := range item.InputAdditionalTools.Tools {
			if supportedToolType(additionalTool.Type) {
				result = append(result, additionalTool)
			}
		}
	}

	return result
}

func supportedToolType(toolType ToolType) bool {
	switch toolType {
	case ToolTypeFunction,
		ToolTypeCustom,
		ToolTypeApplyPatch,
		ToolTypeComputer, ToolTypeComputerPreview,
		ToolTypeShell,
		ToolTypeLocalShell,
		ToolTypeNamespace,
		ToolTypeToolSearch:
		return true
	default:
		return false
	}
}

// Wire format verified against the OpenAI Responses API (2026-08): nameless
// function/custom/namespace tools return 400 invalid_request_error with code
// "missing_required_parameter" and these exact params and messages.
func missingToolName(index int) error {
	return &shared.Error{
		Param:   fmt.Sprintf("tools[%d].name", index),
		Message: fmt.Sprintf("Missing required parameter: 'tools[%d].name'.", index),
		Code:    "missing_required_parameter",
	}
}

func missingNamespaceToolName(index, inner int) error {
	return &shared.Error{
		Param:   fmt.Sprintf("tools[%d].tools[%d].name", index, inner),
		Message: fmt.Sprintf("Missing required parameter: 'tools[%d].tools[%d].name'.", index, inner),
		Code:    "missing_required_parameter",
	}
}

// Functions and custom tools carry the same execution and discovery
// settings at the top level and inside a namespace.
func clientTool(t Tool) provider.Tool {
	result := provider.Tool{
		Name: t.Name, Description: t.Description,
		Deferred: t.DeferLoading, Async: t.Async,
	}
	if t.Type == ToolTypeCustom {
		result.Kind = provider.ToolKindCustom
		if t.Format != nil {
			result.Format = &provider.ToolFormat{
				Type: t.Format.Type, Syntax: t.Format.Syntax, Definition: t.Format.Definition,
			}
		}
	} else {
		result.Strict = t.Strict
		result.Parameters = tool.NormalizeSchema(t.Parameters)
	}
	return result
}

func toTools(tools []Tool) ([]provider.Tool, error) {
	var result []provider.Tool

	for i, t := range tools {
		switch t.Type {
		case ToolTypeFunction, ToolTypeCustom:
			if t.Name == "" {
				return nil, missingToolName(i)
			}
			converted := clientTool(t)
			// Codex's top-level freeform patch tool keeps its grammar.
			if t.Type == ToolTypeCustom && t.Name == texteditor.NameApplyPatch {
				converted.Description = texteditor.FreeformDescription
			}
			result = append(result, converted)

		case ToolTypeApplyPatch:
			result = append(result, provider.Tool{
				Name: "apply_patch",
				Kind: provider.ToolKindTextEditor,
			})

		case ToolTypeComputer, ToolTypeComputerPreview:
			dialect := computeruse.DialectOpenAI
			if t.Type == ToolTypeComputerPreview {
				dialect = computeruse.DialectOpenAIPreview
			}
			for _, seen := range result {
				if seen.Kind == provider.ToolKindComputer {
					return nil, &shared.Error{Param: fmt.Sprintf("tools[%d]", i), Code: "invalid_value", Message: "Declare only one computer tool."}
				}
			}
			environment, ok := t.Environment.(string)
			if !ok && t.Environment != nil {
				return nil, &shared.Error{Param: fmt.Sprintf("tools[%d].environment", i), Code: "invalid_value", Message: "Expected a computer environment name."}
			}
			result = append(result, provider.Tool{
				Name:    computeruse.Name,
				Kind:    provider.ToolKindComputer,
				Dialect: dialect,
				Display: &provider.Display{
					Width:       t.DisplayWidth,
					Height:      t.DisplayHeight,
					Environment: environment,
				},
			})

		case ToolTypeShell, ToolTypeLocalShell:
			if t.Environment != nil {
				env, _ := t.Environment.(map[string]any)
				if t.Type != ToolTypeShell || env["type"] != "local" || len(env) != 1 {
					return nil, &shared.Error{Param: fmt.Sprintf("tools[%d].environment", i), Code: "invalid_value", Message: "Only client-executed shell tools with a local environment are supported."}
				}
			}
			result = append(result, provider.Tool{Name: string(t.Type), Kind: provider.ToolKindShell})

		case ToolTypeToolSearch:
			if t.Execution != "" && t.Execution != "server" && t.Execution != "client" {
				return nil, &shared.Error{
					Param: fmt.Sprintf("tools[%d].execution", i), Code: "invalid_value",
					Message: "Tool search execution must be 'server' or 'client'.",
				}
			}
			search := provider.Tool{
				Kind:        provider.ToolKindToolSearch,
				Description: t.Description,
				Execution:   t.Execution,
			}

			// Client-executed searches can supply their own schema.
			if len(t.Parameters) > 0 {
				search.Parameters = tool.NormalizeSchema(t.Parameters)
			}

			result = append(result, search)

		case ToolTypeNamespace:
			if t.Name == "" {
				return nil, missingToolName(i)
			}
			var children []provider.Tool
			for j, inner := range t.Tools {
				switch inner.Type {
				case ToolTypeFunction, ToolTypeCustom, "":
					if inner.Name == "" {
						return nil, missingNamespaceToolName(i, j)
					}
					children = append(children, clientTool(inner))
				}
			}
			if len(children) == 0 {
				continue
			}
			result = append(result, provider.Tool{
				Name:        t.Name,
				Description: t.Description,
				Tools:       children,
			})

		case ToolTypeWebSearch, "web_search_preview":
			// The handler resolves configured services after parsing client tools.
			continue

		default:
			return nil, &shared.Error{
				Param:   fmt.Sprintf("tools[%d].type", i),
				Message: fmt.Sprintf("Invalid value: '%s'. Supported values are: 'function', 'custom', 'apply_patch', 'computer', 'shell', 'local_shell', 'namespace', 'tool_search'.", t.Type),
			}
		}
	}

	return result, nil
}

// Only wrap the exact tool the client declared. An unrelated function
// can have the same name as another protocol's built-in tool.
func outputKind(name string, tools []Tool) provider.ToolKind {
	for _, t := range tools {
		switch t.Type {
		case ToolTypeApplyPatch:
			if name == texteditor.NameApplyPatch {
				return provider.ToolKindTextEditor
			}
		case ToolTypeCustom:
			if t.Name == name {
				return provider.ToolKindCustom
			}
		case ToolTypeComputer, ToolTypeComputerPreview:
			if name == "computer" {
				return provider.ToolKindComputer
			}
		case ToolTypeShell, ToolTypeLocalShell:
			if name == string(t.Type) {
				return provider.ToolKindShell
			}
		case ToolTypeFunction:
			if t.Name == name {
				return provider.ToolKindFunction
			}
		}
	}

	return provider.ToolKindFunction
}

func isApplyPatchToolCall(call provider.ToolCall) bool {
	return call.Namespace == "" && call.Name == texteditor.NameApplyPatch
}

// Check the full batch before output_item.done makes any client action executable.
// A function schema cannot require diff for updates and omit it for deletes.
// A truncated response still checks every call it marks completed.
func (o responseOutputOptions) finish(acc *StreamingAccumulator) error {
	switch acc.status {
	case "", provider.CompletionStatusCompleted, provider.CompletionStatusIncomplete:
		for _, call := range acc.toolCalls {
			if acc.toolCallIncomplete(call.ID) {
				continue
			}
			if err := o.validateCall(call.ToolCall); err != nil {
				return err
			}
		}
		for _, part := range acc.output {
			if part.ToolCall == nil || acc.toolCallIncomplete(part.ToolCall.ID) {
				continue
			}
			if err := o.validateCall(*part.ToolCall); err != nil {
				return err
			}
		}
	}
	return acc.Complete()
}

func (o responseOutputOptions) validateCall(call provider.ToolCall) error {
	kind := o.kind(call.Kind, call.Name, call.Namespace)
	if kind == provider.ToolKindToolSearch && !jsontext.Value(call.Arguments).IsValid() {
		return provider.InvalidResponse("invalid tool search arguments")
	}
	if kind == provider.ToolKindComputer {
		if o.previewComputer() {
			return computeruse.Validate(computeruse.DialectOpenAIPreview, call.Arguments)
		}
		return computeruse.Validate(computeruse.DialectOpenAI, call.Arguments)
	}
	if kind == provider.ToolKindShell {
		_, err := shell.Action(call.Name, call.Arguments)
		return err
	}
	if !isApplyPatchToolCall(call) {
		return nil
	}
	switch kind {
	case provider.ToolKindTextEditor:
		op := toolCallToApplyPatchCall(call, "completed").Operation
		if op.Path == "" {
			return provider.InvalidResponse("missing apply_patch path")
		}
		switch op.Type {
		case "create_file", "update_file":
			if op.Diff == "" {
				return provider.InvalidResponse("missing apply_patch diff")
			}
		case "delete_file":
			if op.Diff != "" {
				return provider.InvalidResponse("unexpected diff on delete_file")
			}
		default:
			return provider.InvalidResponse("unknown apply_patch operation")
		}
	case provider.ToolKindCustom:
		input := strings.TrimSpace(toolCallToCustomToolCall(call, "completed").Input)
		if !strings.HasPrefix(input, "*** Begin Patch\n") || !strings.HasSuffix(input, "\n*** End Patch") {
			return provider.InvalidResponse("invalid apply_patch envelope")
		}
	}
	return nil
}

func toolCallToApplyPatchCall(call provider.ToolCall, status string) *ApplyPatchCallItem {
	item := &ApplyPatchCallItem{
		ID:     "apc_" + call.ID,
		Type:   "apply_patch_call",
		CallID: call.ID,
		Status: status,
	}

	op := texteditor.ParseOperation(call.Arguments)
	if texteditor.IsEnvelope(call.Arguments) {
		op = texteditor.ParseEnvelope(call.Arguments)
	}

	item.Operation = &ApplyPatchOperation{
		Type: op.Type,
		Path: op.Path,
		Diff: op.Diff,
	}

	return item
}

// Freeform edits use one JSON string upstream. Keep the raw patch on the
// client wire, including any partial input when generation was interrupted.
func toolCallToCustomToolCall(call provider.ToolCall, status string) *CustomToolCallItem {
	if isApplyPatchToolCall(call) {
		input := call.Arguments
		if !texteditor.IsEnvelope(input) {
			args := strings.TrimSpace(input)
			if patch, ok := custom.UnwrapPartial(args); ok {
				input = patch
			} else {
				// Older in-process completers may return a typed operation.
				op := toolCallToApplyPatchCall(call, status).Operation
				input = ""
				if op.Type != "" && op.Path != "" {
					input = texteditor.Operation{Type: op.Type, Path: op.Path, Diff: op.Diff}.Envelope()
				}
			}
		}

		return &CustomToolCallItem{
			ID:     "ctc_" + call.ID,
			Async:  call.Async,
			Type:   "custom_tool_call",
			CallID: call.ID,
			Status: status,
			Name:   texteditor.NameApplyPatch,
			Input:  input,
		}
	}

	return &CustomToolCallItem{
		ID:        "ctc_" + call.ID,
		Async:     call.Async,
		Type:      "custom_tool_call",
		CallID:    call.ID,
		Status:    status,
		Name:      call.Name,
		Namespace: call.Namespace,
		Input:     call.Arguments,
	}
}

// The ID travels on the call. Keep the original action order in the
// arguments and reject a malformed batch instead of replaying a subset.
func toComputerCallArgs(index int, call *InputComputerCall) (string, error) {
	var c computeruse.Call
	if call.Action != nil {
		if call.Actions != nil {
			return "", &shared.Error{Param: fmt.Sprintf("input[%d]", index), Message: "Expected either action or actions."}
		}
		c.Actions = []map[string]any{call.Action}
	}
	for i, raw := range call.Actions {
		action, ok := raw.(map[string]any)
		if !ok {
			return "", &shared.Error{
				Param:   fmt.Sprintf("input[%d].actions[%d]", index, i),
				Message: "Expected a computer action object.",
			}
		}
		c.Actions = append(c.Actions, action)
	}
	for _, check := range call.PendingSafetyChecks {
		c.PendingSafetyChecks = append(c.PendingSafetyChecks, computeruse.SafetyCheck(check))
	}
	return c.Args(), nil
}

// Keep the full batch in its original order.
func (o responseOutputOptions) previewComputer() bool {
	for _, t := range o.Tools {
		if t.Type == ToolTypeComputerPreview {
			return true
		}
	}
	return false
}

func (o responseOutputOptions) computerCall(call provider.ToolCall, status string) *ComputerCallItem {
	item := &ComputerCallItem{
		ID:     "cu_" + call.ID,
		Type:   "computer_call",
		CallID: call.ID,
		Status: status,

		Actions:             []any{},
		PendingSafetyChecks: []SafetyCheck{},
	}

	c := computeruse.ParseCall(call.Arguments)

	if o.previewComputer() {
		item.Actions = nil
		if len(c.Actions) == 1 {
			item.Action = c.Actions[0]
		}
	} else {
		for _, action := range c.Actions {
			item.Actions = append(item.Actions, action)
		}
	}

	for _, check := range c.PendingSafetyChecks {
		item.PendingSafetyChecks = append(item.PendingSafetyChecks, SafetyCheck(check))
	}

	return item
}

func shellOutputType(name string) ResponseOutputType {
	if name == shell.NameLocalShell {
		return ResponseOutputTypeLocalShellCall
	}
	return ResponseOutputTypeShellCall
}

// shellLocalEnvironment is the environment for shell calls executed by the
// client, the only mode wingman supports.
var shellLocalEnvironment = jsontext.Value(`{"type":"local"}`)

// emptyShellAction is the placeholder action for a call whose commands are
// not yet known (output_item.added) or were lost to truncation.
func emptyShellAction(itemType ResponseOutputType) jsontext.Value {
	if itemType == ResponseOutputTypeLocalShellCall {
		return jsontext.Value(`{"type":"exec","command":[],"env":{}}`)
	}

	return jsontext.Value(`{"commands":[]}`)
}

func toolCallToShellCall(call provider.ToolCall, status string) *ShellCallItem {
	itemType := shellOutputType(call.Name)
	item := &ShellCallItem{
		ID:     "sh_" + call.ID,
		Type:   string(itemType),
		CallID: call.ID,
		Status: status,
	}

	if itemType == ResponseOutputTypeShellCall {
		item.Environment = shellLocalEnvironment
	}
	if action, err := shell.Action(call.Name, call.Arguments); err == nil {
		item.Action, _ = json.Marshal(action)
	} else {
		item.Action = emptyShellAction(itemType)
	}

	return item
}

func toolCallToToolSearchCall(call provider.ToolCall, status string) *ToolSearchCallItem {
	item := &ToolSearchCallItem{
		ID:        "tsc_" + call.ID,
		Type:      "tool_search_call",
		CallID:    call.ID,
		Status:    status,
		Execution: call.Execution,
		Arguments: jsontext.Value("{}"),
	}
	if item.Execution == "" {
		item.Execution = "server"
	}
	// Truncated arguments cannot be embedded in the item.
	if jsontext.Value(call.Arguments).IsValid() {
		item.Arguments = jsontext.Value(call.Arguments)
	}
	return item
}

func toolResultToToolSearchOutput(result provider.ToolResult) *InputToolSearchOutput {
	status, tools := toolsearch.Output(result)
	execution := result.Execution
	if execution == "" {
		execution = "server"
	}
	return &InputToolSearchOutput{ID: "tso_" + result.ID, CallID: result.ID, Status: status, Execution: execution, Tools: tools}
}

// computerOutputParts maps a computer_call_output.output object to Parts.
// Per the OpenAI Responses spec the payload is a computer_screenshot with
// either an image_url (often a data URL) or a file_id. Falls back to a JSON
// text part for any other shape so callers can still inspect the payload.
func computerOutputParts(output any) ([]provider.Part, error) {
	data, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}

	var screenshot struct {
		Type     string `json:"type"`
		ImageURL string `json:"image_url"`
		FileID   string `json:"file_id"`
	}
	if err := json.Unmarshal(data, &screenshot); err == nil && screenshot.Type == "computer_screenshot" {
		if screenshot.ImageURL != "" {
			file, err := files.FromURL(screenshot.ImageURL)
			if err != nil {
				return nil, err
			}
			return []provider.Part{{File: file}}, nil
		}
		if screenshot.FileID != "" {
			return []provider.Part{{Text: string(data)}}, nil
		}
	}

	return []provider.Part{{Text: string(data)}}, nil
}

func toParts(items []InputContent) ([]provider.Part, error) {
	var result []provider.Part

	for _, c := range items {
		if c.PromptCacheBreakpoint != nil {
			if _, err := shared.CacheRetention(c.PromptCacheBreakpoint.TTL); err != nil {
				return nil, err
			}
		}
		switch c.Type {
		case InputContentText, OutputContentText, "":
			if c.Text != "" {
				result = append(result, provider.Part{Text: c.Text})
			}

		case InputContentImage:
			file, err := imageFromInputContent(c)
			if err != nil {
				return nil, err
			}

			result = append(result, provider.Part{File: file})

		case InputContentFile:
			file, err := fileFromInputContent(c)
			if err != nil {
				return nil, err
			}
			result = append(result, provider.Part{File: file})
		}
	}

	return result, nil
}

func imageFromInputContent(c InputContent) (*provider.File, error) {
	if c.Detail != nil && (!c.Detail.Valid() || *c.Detail == provider.ImageDetailDefault) {
		return nil, fmt.Errorf("invalid input_image detail %q", *c.Detail)
	}
	file, err := files.FromURL(c.ImageURL)
	if err != nil {
		return nil, err
	}
	if c.Detail != nil {
		file.ImageDetail = *c.Detail
	}
	return file, nil
}

// fileFromInputContent decodes an input_file content part into provider.File.
// FileData accepts either raw base64 (mime inferred from filename) or a full
// data URL (mime parsed from the URL prefix). FileURL is handled via
// files.FromURL which supports http/https + data URLs.
func fileFromInputContent(c InputContent) (*provider.File, error) {
	file := &provider.File{Name: c.Filename}

	if c.FileData != "" {
		if strings.HasPrefix(c.FileData, "data:") {
			f, err := files.FromURL(c.FileData)
			if err != nil {
				return nil, err
			}
			if file.Name == "" {
				file.Name = f.Name
			}
			file.Content = f.Content
			file.ContentType = f.ContentType
		} else {
			data, err := base64.StdEncoding.DecodeString(c.FileData)
			if err != nil {
				return nil, err
			}
			if mimeType := mime.TypeByExtension(path.Ext(c.Filename)); mimeType != "" {
				file.ContentType = mimeType
			}
			file.Content = data
		}
	}

	if c.FileURL != "" {
		f, err := files.FromURL(c.FileURL)
		if err != nil {
			return nil, err
		}
		if file.Name == "" {
			file.Name = f.Name
		}
		file.Content = f.Content
		file.ContentType = f.ContentType
	}

	return file, nil
}

func toInputContent(items []InputContent) ([]provider.Content, error) {
	var result []provider.Content

	for _, c := range items {
		if c.PromptCacheBreakpoint != nil {
			if _, err := shared.CacheRetention(c.PromptCacheBreakpoint.TTL); err != nil {
				return nil, err
			}
		}
		var part provider.Content
		var err error
		switch c.Type {
		case InputContentText, OutputContentText:
			part = provider.TextContent(c.Text)
		case InputContentRefusal:
			result = append(result, provider.RefusalContent(c.Refusal))
			continue
		case InputContentImage:
			part.File, err = imageFromInputContent(c)
		case InputContentAudio:
			part.File, err = audioFromInputContent(c)
		case InputContentFile:
			part.File, err = fileFromInputContent(c)
		default:
			continue
		}
		if err != nil {
			return nil, err
		}
		part.CacheControl = inputCacheControl(c.PromptCacheBreakpoint)
		result = append(result, part)
	}

	return result, nil
}

func audioFromInputContent(c InputContent) (*provider.File, error) {
	if !strings.HasPrefix(c.AudioURL, "data:audio/") {
		return nil, &shared.Error{Param: "audio_url", Message: "input_audio requires a base64 audio data URL"}
	}
	file, err := files.FromURL(c.AudioURL)
	if err != nil {
		return nil, &shared.Error{Param: "audio_url", Message: err.Error()}
	}
	if strings.EqualFold(file.ContentType, "audio/pcm") {
		format := c.AudioFormat
		if format == nil || format.Type != "audio/pcm" || format.SampleRate < 8000 || format.SampleRate > 48000 {
			return nil, &shared.Error{Param: "format", Message: "PCM audio requires format.type audio/pcm and format.sample_rate from 8000 to 48000 Hz"}
		}
		file.ContentType = fmt.Sprintf("audio/pcm;rate=%d", format.SampleRate)
	}
	return file, nil
}

// inputCacheControl turns a prompt_cache_breakpoint into the provider's
// breakpoint marker.
func inputCacheControl(breakpoint *PromptCacheBreakpoint) *provider.CacheControl {
	if breakpoint == nil {
		return nil
	}
	retention, _ := shared.CacheRetention(breakpoint.TTL)
	return &provider.CacheControl{Retention: retention}
}

func toMessageRole(r MessageRole) provider.MessageRole {
	switch r {
	case MessageRoleSystem, MessageRoleDeveloper:
		return provider.MessageRoleSystem
	case MessageRoleUser:
		return provider.MessageRoleUser
	case MessageRoleAssistant:
		return provider.MessageRoleAssistant
	default:
		return ""
	}
}
