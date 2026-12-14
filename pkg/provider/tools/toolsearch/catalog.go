package toolsearch

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// Payload uses the existing tool-search result catalog format. Keeping named
// definitions here lets providers with references and providers with inline
// schemas share ToolResult without carrying an opaque provider response.
func Payload(tools []provider.Tool) ([]byte, error) {
	items := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		item := map[string]any{"name": tool.Name}
		if len(tool.Tools) == 0 {
			item["type"] = "function"
			setDefinition(item, tool)
		} else {
			children, err := Payload(tool.Tools)
			if err != nil {
				return nil, err
			}
			item["type"], item["tools"] = "namespace", jsontext.Value(children)
			if tool.Description != "" {
				item["description"] = tool.Description
			}
		}
		items = append(items, item)
	}
	return json.Marshal(items, json.Deterministic(true))
}

// Use the same fields for inline definitions and expanded references.
func setDefinition(item map[string]any, tool provider.Tool) {
	item["defer_loading"] = true
	if tool.Description != "" {
		item["description"] = tool.Description
	}
	if tool.Parameters != nil {
		item["parameters"] = tool.Parameters
	}
	if tool.Strict != nil {
		item["strict"] = *tool.Strict
	}
	if tool.Async != nil {
		item["async"] = *tool.Async
	}
}

func indexCatalog(catalog []provider.Tool) map[string]provider.Tool {
	definitions := map[string]provider.Tool{}
	for _, tool := range provider.FlattenTools(catalog) {
		definitions[tool.Name] = tool
	}
	return definitions
}

// LoadReferences adapts a custom search for backends that accept definitions
// but cannot expand a name inside a function result. Keep the original call
// and result paired. Without a built-in search, only referenced deferred
// functions should become available.
func LoadReferences(messages []provider.Message, options *provider.CompleteOptions) *provider.CompleteOptions {
	var search, deferred bool
	for _, t := range provider.FlattenTools(options.Tools) {
		search = search || t.Kind == provider.ToolKindToolSearch
		deferred = deferred || t.Deferred != nil && *t.Deferred
	}
	if !deferred {
		return options
	}

	loaded := make(map[string]bool)
	for _, message := range messages {
		for _, part := range message.Content {
			if result := part.ToolResult; result != nil && result.Status == provider.ToolResultCompleted {
				for _, p := range result.Parts {
					if p.ToolReference != "" {
						loaded[p.ToolReference] = true
					}
				}
			}
		}
	}
	if search && len(loaded) == 0 {
		return options
	}

	updated := *options
	updated.Tools = selectDefinitions(options.Tools, "", func(name string, t *provider.Tool) bool {
		if t.Deferred == nil || !*t.Deferred {
			return true
		}
		if loaded[name] {
			t.Deferred = nil
			return true
		}
		return search
	})
	return &updated
}

// Match flattened references without changing the original catalog or
// losing namespace boundaries. Drop a namespace if no members remain.
func selectDefinitions(catalog []provider.Tool, namespace string, keep func(string, *provider.Tool) bool) []provider.Tool {
	var result []provider.Tool
	for _, t := range catalog {
		if len(t.Tools) > 0 {
			t.Tools = selectDefinitions(t.Tools, t.Name, keep)
			if len(t.Tools) == 0 {
				continue
			}
		} else {
			name := provider.FlattenToolName(provider.ToolCall{Namespace: namespace, Name: t.Name})
			if !keep(name, &t) {
				continue
			}
		}
		result = append(result, t)
	}
	return result
}

// WithDiscovered registers definitions introduced by a search on backends
// that require a request-wide catalog. Keep namespaces for the stream
// decoder and never replace a declaration already supplied by the caller.
func WithDiscovered(messages []provider.Message, options *provider.CompleteOptions) *provider.CompleteOptions {
	var defined map[string]bool
	var extra []provider.Tool
	for _, m := range messages {
		for _, part := range m.Content {
			output := part.ToolResult
			if output == nil || output.Kind != provider.ToolKindToolSearch || output.Status != provider.ToolResultCompleted {
				continue
			}
			if defined == nil {
				defined = make(map[string]bool)
				for _, tool := range provider.FlattenTools(options.Tools) {
					defined[tool.Name] = true
				}
			}
			found := selectDefinitions(Tools(output.Payload), "", func(name string, t *provider.Tool) bool {
				if t.Name == "" || defined[name] {
					return false
				}
				if t.Parameters == nil {
					// A bare hosted reference cannot declare a new function.
					// Client definitions may omit parameters for zero-argument tools.
					if output.Execution != "client" {
						return false
					}
					t.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
				}
				defined[name] = true
				// Keep a usable catalog even if the client omitted all
				// declarations on this turn.
				if len(options.Tools) > 0 {
					t.Deferred = new(true)
				}
				return true
			})
			extra = append(extra, found...)
		}
	}
	if len(extra) == 0 {
		return options
	}
	cloned := *options
	cloned.Tools = slices.Concat(options.Tools, extra)
	return &cloned
}

func hasSearchHistory(messages []provider.Message) bool {
	for _, message := range messages {
		for i := range message.Content {
			p := &message.Content[i]
			if p.ToolCall != nil && p.ToolCall.Kind == provider.ToolKindToolSearch ||
				p.ToolResult != nil && p.ToolResult.Kind == provider.ToolKindToolSearch {
				return true
			}
		}
	}
	return false
}

// HasAsyncResults checks declarations supplied by a search, which need not
// appear in the request's top-level tools.
func HasAsyncResults(messages []provider.Message) bool {
	for _, message := range messages {
		for i := range message.Content {
			result := message.Content[i].ToolResult
			if result == nil || result.Kind != provider.ToolKindToolSearch {
				continue
			}
			for _, tool := range provider.FlattenTools(Tools(result.Payload)) {
				if tool.Async != nil {
					return true
				}
			}
		}
	}
	return false
}

// ResolvePayload expands references and restores namespaces flattened by
// other providers. Complete definitions keep their original fields.
func ResolvePayload(payload []byte, catalog []provider.Tool) ([]byte, error) {
	resolver := newResolver(catalog)
	return resolver(payload)
}

func newResolver(catalog []provider.Tool) func([]byte) ([]byte, error) {
	definitions := indexCatalog(catalog)
	aliases := provider.ToolAliases(catalog)
	namespaces := map[string]provider.Tool{}
	for _, tool := range catalog {
		if len(tool.Tools) > 0 {
			namespaces[tool.Name] = tool
		}
	}
	return func(payload []byte) ([]byte, error) {
		if len(payload) == 0 {
			return []byte("[]"), nil
		}
		var items []map[string]any
		if err := decodeJSON(payload, &items); err != nil {
			return nil, err
		}
		changed := false
		normalized := make([]map[string]any, 0, len(items))
		groups := map[string]map[string]any{}
		for _, item := range items {
			if item["type"] != "function" {
				normalized = append(normalized, item)
				continue
			}
			name, _ := item["name"].(string)
			if definition, ok := definitions[name]; ok && item["parameters"] == nil {
				setDefinition(item, definition)
				changed = true
			}
			if alias, ok := aliases[name]; ok {
				item["name"] = alias.Name
				group := groups[alias.Namespace]
				if group == nil {
					description := namespaces[alias.Namespace].Description
					if description == "" {
						description = "Tools in the " + alias.Namespace + " namespace."
					}
					group = map[string]any{"type": "namespace", "name": alias.Namespace, "description": description, "tools": []any{}}
					groups[alias.Namespace] = group
					normalized = append(normalized, group)
				}
				group["tools"] = append(group["tools"].([]any), item)
				changed = true
			} else {
				normalized = append(normalized, item)
			}
		}
		if changed {
			return json.Marshal(normalized, json.Deterministic(true))
		}
		return payload, nil
	}
}

func ResolveResults(messages []provider.Message, catalog []provider.Tool) ([]provider.Message, error) {
	if !hasSearchHistory(messages) {
		return messages, nil
	}
	resolve := newResolver(catalog)
	result := make([]provider.Message, len(messages))
	for i, message := range messages {
		message.Content = append([]provider.Content(nil), message.Content...)
		for j, part := range message.Content {
			if output := part.ToolResult; output != nil && output.Kind == provider.ToolKindToolSearch && output.Status == provider.ToolResultCompleted {
				copy := *output
				payload, err := resolve(output.Payload)
				if err != nil {
					return nil, err
				}
				copy.Payload = payload
				message.Content[j].ToolResult = &copy
			}
		}
		result[i] = message
	}
	return result, nil
}

// SplitResults exposes hosted results as separate items for APIs whose input
// distinguishes assistant calls from tool results, retaining their order.
func SplitResults(message provider.Message) []provider.Message {
	var result []provider.Message
	current := message
	current.Content = nil
	for _, part := range message.Content {
		if output := part.ToolResult; output != nil && output.Kind == provider.ToolKindToolSearch && output.Execution != "client" {
			if len(current.Content) > 0 {
				result = append(result, current)
				current.Content = nil
			}
			result = append(result, provider.Message{Role: provider.MessageRoleUser, Content: []provider.Content{part}})
		} else {
			current.Content = append(current.Content, part)
		}
	}
	if len(current.Content) > 0 {
		result = append(result, current)
	}
	return result
}

// Inline is the portable fallback for APIs without hosted discovery: expose
// the catalog as ordinary tools and remove already-executed search events.
// Client-executed search stays a normal function call with a JSON result.
func Inline(messages []provider.Message, options *provider.CompleteOptions) ([]provider.Message, *provider.CompleteOptions) {
	if options == nil {
		return messages, &provider.CompleteOptions{}
	}
	history := hasSearchHistory(messages)
	if !history && !needsInline(options.Tools) {
		return messages, options
	}
	options = WithDiscovered(messages, options)
	cloned := *options
	cloned.Tools = nil
	for _, tool := range options.Tools {
		if tool.Kind == provider.ToolKindToolSearch {
			if tool.Execution != "client" {
				continue
			}
			tool = FunctionTool(tool)
		}
		tool.Deferred = nil
		if len(tool.Tools) > 0 {
			tool.Tools = slices.Clone(tool.Tools)
			for i := range tool.Tools {
				tool.Tools[i].Deferred = nil
			}
		}
		cloned.Tools = append(cloned.Tools, tool)
	}
	if !history {
		return messages, &cloned
	}
	result := make([]provider.Message, 0, len(messages))
	for _, message := range messages {
		var content []provider.Content
		for _, part := range message.Content {
			if call := part.ToolCall; call != nil && call.Kind == provider.ToolKindToolSearch {
				if call.Execution != "client" {
					continue
				}
				copy := *call
				copy.Kind, copy.Name = provider.ToolKindFunction, Name
				part.ToolCall = &copy
			}
			if output := part.ToolResult; output != nil && output.Kind == provider.ToolKindToolSearch {
				if output.Execution != "client" {
					continue
				}
				copy := *output
				copy.Kind = provider.ToolKindFunction
				copy.Parts = []provider.Part{{Text: string(output.Payload)}}
				part.ToolResult = &copy
			}
			content = append(content, part)
		}
		if len(content) > 0 {
			message.Content = content
			result = append(result, message)
		}
	}
	return result, &cloned
}

func needsInline(tools []provider.Tool) bool {
	for _, tool := range tools {
		if tool.Kind == provider.ToolKindToolSearch || tool.Deferred != nil || needsInline(tool.Tools) {
			return true
		}
	}
	return false
}
