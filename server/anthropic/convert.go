package anthropic

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/anthropic"
	"github.com/adrianliechti/wingman/pkg/provider/tools/computeruse"
	"github.com/adrianliechti/wingman/pkg/provider/tools/shell"
	"github.com/adrianliechti/wingman/pkg/provider/tools/texteditor"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"
	"github.com/adrianliechti/wingman/pkg/tool"
	"github.com/adrianliechti/wingman/server/files"
)

// blockCacheControl turns a cache_control breakpoint into the provider's
// marker; a 1h TTL asks for extended retention at that breakpoint.
func blockCacheControl(control *CacheControlParam) *provider.CacheControl {
	if control == nil {
		return nil
	}
	result := &provider.CacheControl{}
	if control.TTL == "1h" {
		result.Retention = provider.CacheRetentionExtended
	} else if control.TTL == "5m" {
		result.Retention = provider.CacheRetentionStandard
	}
	return result
}

// systemCacheControl returns the breakpoint of the last system block that
// carries one; the system prompt is one part for the provider.
func systemCacheControl(system any) *provider.CacheControl {
	blocks, err := parseContentBlocks(system)
	if err != nil {
		return nil
	}
	var control *provider.CacheControl
	for _, block := range blocks {
		if block.CacheControl != nil {
			control = blockCacheControl(block.CacheControl)
		}
	}
	return control
}

func toMessages(system string, messages []MessageParam, tools ...ToolParam) ([]provider.Message, error) {
	var result []provider.Message
	var declared map[string]bool
	callKinds := make(map[string]provider.ToolKind)
	hasComputer := slices.ContainsFunc(tools, func(t ToolParam) bool {
		return strings.HasPrefix(t.Type, "computer_") && computeruse.ToolsetName(t.Type) == ""
	})
	hasBash := slices.ContainsFunc(tools, func(t ToolParam) bool { return strings.HasPrefix(t.Type, "bash") })
	hasEditor := slices.ContainsFunc(tools, func(t ToolParam) bool { return strings.HasPrefix(t.Type, "text_editor") })
	validateReference := func(i int, name string) error {
		if declared == nil {
			declared = make(map[string]bool, len(tools))
			for _, tool := range tools {
				declared[tool.Name] = true
				if name := computeruse.ToolsetName(tool.Type); name != "" {
					declared[name] = true
				}
			}
		}
		if !declared[name] {
			return fmt.Errorf("messages.%d: tool reference %q not found in tools", i, name)
		}
		return nil
	}

	if system != "" {
		result = append(result, provider.SystemMessage(system))
	}

	members := make(map[string]provider.ToolCall)
	for i, m := range messages {
		if len(members) > 0 && m.Role != MessageRoleUser {
			return nil, fmt.Errorf("messages.%d: missing toolset results", i)
		}
		message, err := convertMessage(i, m, members)

		if err != nil {
			return nil, err
		}

		for _, content := range message.Content {
			if call := content.ToolCall; call != nil {
				if call.Namespace != "" {
					continue
				}
				if hasComputer && call.Name == computeruse.Name {
					call.Kind = provider.ToolKindComputer
				}
				if hasEditor && call.Name == texteditor.NameTextEditor {
					call.Kind = provider.ToolKindTextEditor
				}
				if hasBash && call.Name == shell.NameBash {
					call.Kind = provider.ToolKindShell
				}
				if call.Kind != provider.ToolKindFunction {
					callKinds[call.ID] = call.Kind
				}
			}
			output := content.ToolResult
			if output == nil {
				continue
			}
			if output.Kind == provider.ToolKindToolSearch {
				for _, t := range toolsearch.Tools(output.Payload) {
					if err := validateReference(i, t.Name); err != nil {
						return nil, err
					}
				}
				continue
			}
			switch callKinds[output.ID] {
			case provider.ToolKindToolSearch:
				return nil, fmt.Errorf("messages.%d: cannot return a tool_result for server_tool_use %q", i, output.ID)
			case provider.ToolKindTextEditor, provider.ToolKindShell, provider.ToolKindComputer:
				output.Kind = callKinds[output.ID]
			}
			for _, part := range output.Parts {
				if part.ToolReference != "" {
					if err := validateReference(i, part.ToolReference); err != nil {
						return nil, err
					}
				}
			}
		}
		if m.Role == MessageRoleUser && len(members) > 0 {
			return nil, fmt.Errorf("messages.%d: missing toolset results", i)
		}
		result = append(result, *message)
	}

	if len(members) > 0 {
		return nil, fmt.Errorf("messages: missing toolset results")
	}
	return result, nil
}

func toMessage(index int, m MessageParam) (*provider.Message, error) {
	return convertMessage(index, m, make(map[string]provider.ToolCall))
}

func convertMessage(index int, m MessageParam, members map[string]provider.ToolCall) (*provider.Message, error) {
	if m.ClearAt != "" && (m.Role != MessageRoleSystem || (m.ClearAt != "never" && m.ClearAt != "next_user_message")) {
		return nil, fmt.Errorf("messages.%d.clear_at: requires a system message and either never or next_user_message", index)
	}
	if m.ClearAt == "next_user_message" && m.OutputConfig != nil {
		return nil, fmt.Errorf("messages.%d.output_config: turn-scoped instructions support only text", index)
	}
	blocks, err := parseContentBlocks(m.Content)

	if err != nil {
		return nil, fmt.Errorf("messages.%d.content: %w", index, err)
	}

	var role provider.MessageRole

	switch m.Role {
	case MessageRoleSystem:
		role = provider.MessageRoleSystem

	case MessageRoleUser:
		role = provider.MessageRoleUser

	case MessageRoleAssistant:
		role = provider.MessageRoleAssistant

	default:
		return nil, fmt.Errorf(
			"messages.%d: Unexpected role %q. Allowed roles are \"system\", \"user\" or \"assistant\"",
			index, m.Role,
		)
	}

	var content []provider.Content
	if m.OutputConfig != nil {
		if m.Role != MessageRoleSystem || m.OutputConfig.Format != nil || len(m.OutputConfig.TaskBudget) > 0 || !validEffort(m.OutputConfig.Effort) {
			return nil, fmt.Errorf("messages.%d.output_config: requires a system message and a valid effort", index)
		}
		content = append(content, provider.ConfigurationUpdateContent(provider.ConfigurationUpdate{ReasoningEffort: provider.Effort(m.OutputConfig.Effort)}))
	}

	for j, block := range blocks {
		path := fmt.Sprintf("messages.%d.content.%d", index, j)
		if m.Role == MessageRoleSystem && block.Type != "text" {
			return nil, fmt.Errorf("%s: system messages support only text and output_config.effort", path)
		}
		if block.Caller != nil && block.Caller.Type != "direct" {
			return nil, fmt.Errorf("%s.caller: only direct tool calls are supported", path)
		}

		if block.ToolsetName != "" && block.Type != "tool_use" && block.Type != "tool_result" {
			return nil, fmt.Errorf("%s.toolset_name: expected a tool call or result", path)
		}
		switch block.Type {
		case "search_result":
			parts, err := searchResultParts(path, block)
			if err != nil {
				return nil, err
			}
			for _, part := range parts {
				content = append(content, provider.TextContent(part.Text))
			}
		case "text":
			if m.Role == MessageRoleSystem {
				scope := provider.InstructionScopeConversation
				if m.ClearAt == "next_user_message" {
					scope = provider.InstructionScopeTurn
				}
				instructions := provider.InstructionsContent(provider.Instructions{Text: block.Text, Scope: scope})
				instructions.CacheControl = blockCacheControl(block.CacheControl)
				content = append(content, instructions)
			} else {
				text := provider.TextContent(block.Text)
				text.CacheControl = blockCacheControl(block.CacheControl)
				content = append(content, text)
			}

		case "image":
			if block.Source != nil {
				file, err := toFile(block.Source)

				if err != nil {
					return nil, fmt.Errorf("%s.source: %w", path, err)
				}

				c := provider.FileContent(file)
				c.CacheControl = blockCacheControl(block.CacheControl)
				content = append(content, c)
			}

		case "document":
			if block.Source == nil {
				continue
			}

			// Plain-text documents inline as text — portable across providers
			// that don't have a dedicated document block (OpenAI, Bedrock, …).
			if block.Source.Type == "text" {
				if block.Source.Data != "" {
					c := provider.TextContent(block.Source.Data)
					c.CacheControl = blockCacheControl(block.CacheControl)
					content = append(content, c)
				}
				continue
			}

			file, err := toFile(block.Source)
			if err != nil {
				return nil, fmt.Errorf("%s.source: %w", path, err)
			}

			c := provider.FileContent(file)
			c.CacheControl = blockCacheControl(block.CacheControl)
			content = append(content, c)

		case "thinking":
			// Round-trip reasoning across turns: signature is the verifiable
			// blob Anthropic re-validates on the next call.
			id, signature := provider.UnwrapReasoningID(block.Signature)

			r := provider.Reasoning{
				Content:   provider.TextParts(block.Thinking),
				Signature: signature,
			}

			// A wrapped id marks an ID-keyed backend item (OpenAI, Gemini
			// Interactions): its visible text was the summary.
			if id != "" {
				r.ID = id
				r.Content, r.Summary = nil, provider.TextParts(block.Thinking)
			}

			content = append(content, provider.ReasoningContent(r))

		case "redacted_thinking":
			// Encrypted thinking block — only the opaque `data` blob round-trips.
			content = append(content, provider.ReasoningContent(provider.Reasoning{
				Signature: block.Data,
				Redacted:  true,
			}))

		case "tool_use":
			// Tool use in assistant message (for multi-turn conversations)
			args, err := toJSONString(block.Input)

			if err != nil {
				return nil, err
			}

			call := provider.ToolCall{ID: block.ID, Name: block.Name, Namespace: block.ToolsetName, Arguments: args}
			if call.Namespace != "" {
				if m.Role != MessageRoleAssistant || call.Namespace != "browser" && call.Namespace != "computer" || call.ID == "" || call.Name == "" || members[call.ID].ID != "" {
					return nil, fmt.Errorf("%s: invalid or duplicate toolset call", path)
				}
				if _, ok := block.Input.(map[string]any); !ok {
					return nil, fmt.Errorf("%s.input: expected object", path)
				}
				members[call.ID] = call
			}
			content = append(content, provider.ToolCallContent(call))

		case "tool_result":
			member := members[block.ToolUseID]
			if block.ToolsetName != member.Namespace {
				return nil, fmt.Errorf("%s.toolset_name: result must match the call", path)
			}
			if member.Namespace != "" {
				if m.Role != MessageRoleUser {
					return nil, fmt.Errorf("%s: expected user tool result", path)
				}
				if err := convertMemberResult(&block, member); err != nil {
					return nil, fmt.Errorf("%s: %w", path, err)
				}
				delete(members, block.ToolUseID)
			}
			output, err := toToolResult(path, block)
			if err != nil {
				return nil, err
			}
			result := provider.ToolResultContent(output)
			result.CacheControl = blockCacheControl(block.CacheControl)
			content = append(content, result)

		case "compaction":
			compaction := provider.Compaction{
				Signature: block.EncryptedContent,
			}
			if block.Signature != "" {
				compaction.Signature = anthropic.WrapCompactionSignature(block.Signature)
			}

			if compactionContent, ok := block.Content.(string); ok {
				compaction.Content = compactionContent
			}

			if compaction.Content != "" || compaction.Signature != "" {
				content = append(content, provider.CompactionContent(compaction))
			}

		case "server_tool_use":
			if strings.HasPrefix(block.Name, "tool_search_tool_") {
				args, err := toJSONString(block.Input)
				if err != nil {
					return nil, err
				}
				content = append(content, provider.ToolCallContent(provider.ToolCall{ID: block.ID, Name: block.Name, Kind: provider.ToolKindToolSearch, Execution: "server", Arguments: args}))
				break
			}
			if marker := serverToolUseMarker(block); marker != "" {
				content = append(content, provider.TextContent(marker))
			}
		case "tool_search_tool_result":
			data, err := json.Marshal(block.Content)
			if err != nil {
				return nil, err
			}
			result, err := parseToolSearchResult(block.ToolUseID, data)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			content = append(content, provider.ToolResultContent(result))

		case "web_search_tool_result":
			if marker := webSearchResultMarker(block); marker != "" {
				content = append(content, provider.TextContent(marker))
			}

		case "web_fetch_tool_result":
			if marker := webFetchResultMarker(block); marker != "" {
				content = append(content, provider.TextContent(marker))
			}

		default:
			return nil, fmt.Errorf(
				"%s: Input tag '%s' found using 'type' does not match any of the expected tags: 'compaction', 'document', 'image', 'redacted_thinking', 'server_tool_use', 'text', 'thinking', 'tool_result', 'tool_use', 'web_fetch_tool_result', 'web_search_tool_result'",
				path, block.Type,
			)
		}
	}

	return &provider.Message{
		Role:    role,
		Content: content,
	}, nil
}

func toFile(source *BlockSource) (*provider.File, error) {
	if source == nil {
		return nil, nil
	}

	file := &provider.File{
		ContentType: source.MediaType,
	}

	switch source.Type {
	case "base64":
		data, err := base64.StdEncoding.DecodeString(source.Data)

		if err != nil {
			return nil, err
		}

		file.Content = data

	case "url":
		// No provider consumes raw URLs — fetch the content here so URL
		// sources work across all backends.
		fetched, err := files.FromURL(source.URL)

		if err != nil {
			return nil, err
		}

		file.Content = fetched.Content

		if file.ContentType == "" {
			file.ContentType = fetched.ContentType
		}

	case "text":
		// Plain-text document source — pass the bytes through.
		file.Content = []byte(source.Data)
		if file.ContentType == "" {
			file.ContentType = "text/plain"
		}

	default:
		// Files API references and custom-content documents cannot be
		// bridged to other backends.
		return nil, fmt.Errorf("source type '%s' is not supported; expected 'base64', 'url' or 'text'", source.Type)
	}

	return file, nil
}

func toToolResult(path string, block ContentBlockParam) (provider.ToolResult, error) {
	result := provider.ToolResult{ID: block.ToolUseID}
	if block.Status != "" && block.IsError != nil {
		return result, fmt.Errorf("%s: status and is_error are mutually exclusive", path)
	}
	parts, err := toToolResultParts(path+".tool_result.content", block.Content)
	if err != nil {
		return result, err
	}
	result.Parts = parts
	status := block.Status
	if block.IsError != nil && *block.IsError {
		status = "failed"
	}
	switch status {
	case "", "completed":
	case "running":
		result.Status = provider.ToolResultRunning
	case "failed":
		if len(parts) == 0 {
			return result, fmt.Errorf("%s.content: a failed result requires error text", path)
		}
		for _, part := range parts {
			if part.File != nil || part.ToolReference != "" || part.Text == "" {
				return result, fmt.Errorf("%s.content: a failed result requires error text", path)
			}
		}
		result.Status = provider.ToolResultFailed
	default:
		return result, fmt.Errorf("%s.status: expected running, completed or failed", path)
	}
	return result, nil
}

func toToolResultParts(path string, content any) ([]provider.Part, error) {
	if content == nil {
		return nil, nil
	}

	switch v := content.(type) {
	case string:
		return []provider.Part{{Text: v}}, nil

	case []any:
		var parts []provider.Part
		references := 0

		for j, item := range v {
			data, err := json.Marshal(item)

			if err != nil {
				return nil, err
			}

			var block ContentBlockParam

			if err := json.Unmarshal(data, &block); err != nil {
				return nil, err
			}

			switch block.Type {
			case "tool_reference":
				if block.ToolName == "" {
					return nil, fmt.Errorf("%s.%d.tool_name: required for tool_reference", path, j)
				}
				// Backends without references join the names as text.
				text := block.ToolName
				if references > 0 {
					text = "\n" + text
				}
				references++
				parts = append(parts, provider.Part{ToolReference: block.ToolName, Text: text})
			case "search_result":
				result, err := searchResultParts(fmt.Sprintf("%s.%d", path, j), block)
				if err != nil {
					return nil, err
				}
				parts = append(parts, result...)
			case "text":
				if block.Text != "" {
					parts = append(parts, provider.Part{Text: block.Text})
				}

			case "image":
				if block.Source != nil {
					file, err := toFile(block.Source)
					if err != nil {
						return nil, fmt.Errorf("%s.%d.source: %w", path, j, err)
					}
					parts = append(parts, provider.Part{File: file})
				}

			case "document":
				if block.Source == nil {
					continue
				}
				// Plain-text documents inline as text (portable across providers
				// that don't have a dedicated document block).
				if block.Source.Type == "text" {
					if block.Source.Data != "" {
						parts = append(parts, provider.Part{Text: block.Source.Data})
					}
					continue
				}
				file, err := toFile(block.Source)
				if err != nil {
					return nil, fmt.Errorf("%s.%d.source: %w", path, j, err)
				}
				parts = append(parts, provider.Part{File: file})

			default:
				return nil, fmt.Errorf(
					"%s.%d: Input tag '%s' found using 'type' does not match any of the expected tags: 'document', 'image', 'search_result', 'text', 'tool_reference'",
					path, j, block.Type,
				)
			}
		}
		if references > 0 && references != len(v) {
			return nil, fmt.Errorf("%s: tool_reference cannot be mixed with other content", path)
		}
		return parts, nil

	default:
		data, err := json.Marshal(v, json.Deterministic(true))

		if err != nil {
			return nil, err
		}

		return []provider.Part{{Text: string(data)}}, nil
	}
}

func searchResultParts(path string, block ContentBlockParam) ([]provider.Part, error) {
	if block.SearchSource == "" || block.Title == "" || block.Content == nil {
		return nil, fmt.Errorf("%s: search_result requires source, title and content", path)
	}
	parts, err := toToolResultParts(path+".content", block.Content)
	if err != nil {
		return nil, err
	}
	for _, part := range parts {
		if part.ToolReference != "" {
			return nil, fmt.Errorf("%s.content: tool_reference must be directly inside a tool_result", path)
		}
	}
	return append([]provider.Part{{Text: block.Title + "\n" + block.SearchSource}}, parts...), nil
}

func toJSONString(v any) (string, error) {
	if v == nil {
		return "{}", nil
	}

	if s, ok := v.(string); ok {
		return s, nil
	}

	// These bytes become conversation text; their order must survive replay.
	data, err := json.Marshal(v, json.Deterministic(true))

	if err != nil {
		return "", err
	}

	return string(data), nil
}

func toTools(tools []ToolParam) ([]provider.Tool, error) {
	var result []provider.Tool
	deferred := 0

	for i, t := range tools {
		if t.DeferLoading {
			if t.CacheControl != nil {
				return nil, fmt.Errorf("tools.%d: cache_control is incompatible with defer_loading", i)
			}
			deferred++
			if deferred > 10000 {
				return nil, fmt.Errorf("tools: at most 10000 tools can be deferred")
			}
		}
		switch {
		case webName(t) != "":
			if t.Name != webName(t) || t.DeferLoading {
				return nil, fmt.Errorf("tools.%d: invalid %s declaration", i, t.Type)
			}
			// The handler attaches configured functions once it has the history.
			continue
		case t.Type == "wait_20261101":
			if t.Name != "wait" {
				return nil, fmt.Errorf("tools.%d.name: wait_20261101 requires name wait", i)
			}
			result = append(result, provider.Tool{
				Name: t.Name, Kind: provider.ToolKindWait, MaxWaitSeconds: t.MaxWaitSeconds,
			})

		case computeruse.ToolsetName(t.Type) != "":
			group, err := toToolset(t, tools)
			if err != nil {
				return nil, fmt.Errorf("tools.%d: %w", i, err)
			}
			result = append(result, group)
		case strings.Contains(t.Type, "_toolset_"):
			// Tool collections require shared member identities and result types.
			// Other backends cannot emulate this protocol as a legacy tool.
			return nil, fmt.Errorf(
				"tools.%d: Tool type '%s' is not supported; use the single-tool 'computer_*', 'bash_*' or 'text_editor_*' types",
				i, t.Type,
			)

		case strings.HasPrefix(t.Type, "text_editor"):
			result = append(result, provider.Tool{
				Name:          texteditor.NameTextEditor,
				Kind:          provider.ToolKindTextEditor,
				MaxCharacters: t.MaxCharacters,
			})

		case strings.HasPrefix(t.Type, "computer"):
			if t.EnableZoom && t.Type != "computer_20251124" {
				return nil, fmt.Errorf("tools.%d: enable_zoom requires computer_20251124", i)
			}
			result = append(result, provider.Tool{
				Name:    computeruse.Name,
				Kind:    provider.ToolKindComputer,
				Dialect: computeruse.DialectAnthropic,
				Display: &provider.Display{
					EnableZoom: t.EnableZoom,
					Width:      t.DisplayWidthPx,
					Height:     t.DisplayHeightPx,
				},
			})

		case strings.HasPrefix(t.Type, "bash"):
			result = append(result, provider.Tool{
				Name: shell.NameBash,
				Kind: provider.ToolKindShell,
			})

		case strings.HasPrefix(t.Type, "tool_search_tool"):
			result = append(result, provider.Tool{
				Name:      t.Name,
				Kind:      provider.ToolKindToolSearch,
				Execution: "server",
			})

		case t.Type == "" || t.Type == "custom":
			converted := provider.Tool{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  tool.NormalizeSchema(t.InputSchema),
				Strict:      t.Strict,
			}

			if t.DeferLoading {
				converted.Deferred = new(true)
			}

			result = append(result, converted)

		default:
			return nil, fmt.Errorf(
				"tools.%d: Input tag '%s' found using 'type' does not match any of the expected tags: 'custom', 'text_editor_*', 'computer_*', 'bash_*', 'tool_search_tool_*', 'wait_20261101'",
				i, t.Type,
			)
		}
	}

	if err := checkToolsets(result); err != nil {
		return nil, err
	}
	if deferred > 0 && deferred == len(tools) {
		return nil, fmt.Errorf("tools: at least one tool must be non-deferred")
	}
	return result, nil
}

func toContentBlocks(content []provider.Content) []ContentBlock {
	result := make([]ContentBlock, 0, len(content))

	for _, c := range content {
		if c.Reasoning != nil && (c.Reasoning.Text() != "" || c.Reasoning.SummaryText() != "" || c.Reasoning.Signature != "") {
			if c.Reasoning.Redacted {
				result = append(result, ContentBlock{
					Type: "redacted_thinking",
					Data: c.Reasoning.Signature,
				})
			} else {
				thinking := c.Reasoning.Text()
				if thinking == "" {
					thinking = c.Reasoning.SummaryText()
				}

				result = append(result, ContentBlock{
					Type:      "thinking",
					Thinking:  thinking,
					Signature: provider.WrapReasoningID(c.Reasoning.ID, c.Reasoning.Signature),
				})
			}
		}

		if c.Compaction != nil && (c.Compaction.Content != "" || c.Compaction.Signature != "") {
			block := ContentBlock{
				Type:             "compaction",
				Content:          c.Compaction.Content,
				EncryptedContent: c.Compaction.Signature,
			}
			if signature, signed := anthropic.UnwrapCompactionSignature(c.Compaction.Signature); signed {
				block.Signature, block.EncryptedContent = signature, ""
			}
			result = append(result, block)
		}

		if c.Text != "" || c.TextPresent {
			result = append(result, ContentBlock{
				Type: "text",
				Text: &c.Text,
			})
		}

		// The Messages API has no refusal block; the refusal text is the only
		// explanation the client gets, so surface it as text.
		if c.Refusal != "" {
			result = append(result, ContentBlock{
				Type: "text",
				Text: &c.Refusal,
			})
		}

		if c.ToolCall != nil {
			if c.ToolCall.IsHostedSearch() {
				// server-executed search — informational, no client response expected
				var input any
				if c.ToolCall.Arguments != "" {
					if err := decodeRequest(strings.NewReader(c.ToolCall.Arguments), &input); err != nil {
						input = nil
					}
				}
				if input == nil {
					input = map[string]any{}
				}

				name := c.ToolCall.Name
				if !strings.HasPrefix(name, "tool_search_tool_") {
					name = "tool_search_tool_regex"
				}
				result = append(result, ContentBlock{
					Type:   "server_tool_use",
					ID:     c.ToolCall.ID,
					Name:   name,
					Input:  input,
					Caller: &BlockCaller{Type: "direct"},
				})
				continue
			}

			name := c.ToolCall.Name
			var input any
			if c.ToolCall.Arguments != "" {
				if err := decodeRequest(strings.NewReader(c.ToolCall.Arguments), &input); err != nil {
					input = nil
				}
			}

			if input == nil {
				input = map[string]any{}
			}

			result = append(result, ContentBlock{
				Type: "tool_use",

				ID:          c.ToolCall.ID,
				ToolsetName: c.ToolCall.Namespace,
				Name:        name,
				Input:       input,

				Caller: &BlockCaller{Type: "direct"},
			})
		}
		if c.ToolResult != nil && c.ToolResult.Kind == provider.ToolKindHosted {
			result = append(result, webBlocks(c.ToolResult)...)
		}
		if c.ToolResult != nil && c.ToolResult.Kind == provider.ToolKindToolSearch && c.ToolResult.Execution != "client" {
			result = append(result, ContentBlock{Type: "tool_search_tool_result", ToolUseID: c.ToolResult.ID, Content: toolSearchResultContent(*c.ToolResult)})
		}
	}

	return result
}

// A regular function can have the same name as a built-in tool.
// A call cut off by max_tokens keeps its partial input, as on Anthropic. The
// stop reason tells the client not to run it.
func validateToolUse(call *provider.ToolCall, tools []provider.Tool, final *provider.Completion) error {
	if call == nil {
		return nil
	}
	if final != nil && toStopReason(final) == StopReasonMaxTokens {
		status := final.ToolStatuses[call.ID]
		if status == provider.CompletionStatusIncomplete || status == "" && !jsontext.Value(call.Arguments).IsValid() {
			return nil
		}
	}
	if call.Namespace != "" {
		for _, group := range tools {
			if group.Name != call.Namespace {
				continue
			}
			for _, m := range group.Tools {
				if m.Name == call.Name {
					return computeruse.ValidateMember(m, call.Arguments)
				}
			}
		}
		return provider.InvalidResponse("unknown or disabled toolset member %s.%s", call.Namespace, call.Name)
	}
	hasToolset := false
	for _, t := range tools {
		if len(t.Tools) > 0 {
			hasToolset = true
			continue
		}
		if t.Name != call.Name {
			continue
		}
		switch t.Kind {
		case provider.ToolKindComputer:
			return computeruse.ValidateTool(t, call.Arguments)
		case provider.ToolKindShell:
			_, err := shell.Action(t.Name, call.Arguments)
			return err
		}
		return nil
	}
	if hasToolset && call.Kind == provider.ToolKindFunction {
		return provider.InvalidResponse("undeclared function or missing toolset for %s", call.Name)
	}
	return nil
}

func toStopReason(completion *provider.Completion) StopReason {
	switch completion.StopReason {
	case provider.StopReasonEndTurn:
		return StopReasonEndTurn
	case provider.StopReasonMaxTokens:
		return StopReasonMaxTokens
	case provider.StopReasonStopSequence:
		return StopReasonStopSequence
	case provider.StopReasonToolUse:
		return StopReasonToolUse
	case provider.StopReasonPauseTurn:
		return StopReasonPauseTurn
	case provider.StopReasonCompaction:
		return StopReasonCompaction
	case provider.StopReasonRefusal:
		return StopReasonRefusal
	case provider.StopReasonContextExceeded:
		return StopReasonModelContextWindowExceeded
	}

	switch completion.Status {
	case provider.CompletionStatusIncomplete:
		return StopReasonMaxTokens
	case provider.CompletionStatusRefused:
		return StopReasonRefusal
	}

	if completion.Message != nil && completion.Message.HasCallerToolCalls() {
		return StopReasonToolUse
	}

	if completion.StopSequence != "" {
		return StopReasonStopSequence
	}

	return StopReasonEndTurn
}

func generateMessageID() string {
	return fmt.Sprintf("msg_%s", generateID(24))
}

func generateToolUseID() string {
	return fmt.Sprintf("toolu_%s", generateID(24))
}

func generateID(length int) string {
	bytes := make([]byte, length)
	rand.Read(bytes)

	return hex.EncodeToString(bytes)[:length]
}

func serverToolUseMarker(block ContentBlockParam) string {
	input, _ := block.Input.(map[string]any)
	if input == nil {
		if data, err := json.Marshal(block.Input, json.Deterministic(true)); err == nil {
			return fmt.Sprintf("[%s: %s]", block.Name, string(data))
		}
		return fmt.Sprintf("[%s]", block.Name)
	}

	if q, ok := input["query"].(string); ok && q != "" {
		return fmt.Sprintf("[%s: %q]", block.Name, q)
	}
	if u, ok := input["url"].(string); ok && u != "" {
		return fmt.Sprintf("[%s: %s]", block.Name, u)
	}

	data, _ := json.Marshal(input, json.Deterministic(true))
	return fmt.Sprintf("[%s: %s]", block.Name, string(data))
}

func webSearchResultMarker(block ContentBlockParam) string {
	items, _ := block.Content.([]any)
	if len(items) == 0 {
		return "[web_search_result: empty]"
	}

	var parts []string
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		title, _ := item["title"].(string)
		url, _ := item["url"].(string)
		if title == "" {
			title = url
		}
		if url != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", title, url))
		}
	}
	if len(parts) == 0 {
		return "[web_search_result: empty]"
	}
	return "[web_search_result: " + strings.Join(parts, "; ") + "]"
}

func webFetchResultMarker(block ContentBlockParam) string {
	item, _ := block.Content.(map[string]any)
	if item == nil {
		return "[web_fetch_result]"
	}

	url, _ := item["url"].(string)
	if url == "" {
		return "[web_fetch_result]"
	}
	return "[web_fetch_result: " + url + "]"
}
