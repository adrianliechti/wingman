package toolsearch

import (
	"cmp"
	"encoding/base64"
	"encoding/json/v2"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// session owns a single attempt. Retries on another backend start from the
// original declarations and the caller's history, never another user's index.
type session struct {
	options                 *provider.CompleteOptions
	hosted, client, variant string
	active, hasClient       bool
	searched                bool // the history holds a server search
	loaded                  map[string]bool
	declared                map[string]entry
	aliases                 map[string]string
	catalog                 []entry
	index                   *index
}

func deferred(t provider.Tool) bool { return t.Deferred != nil && *t.Deferred }

func searchable(t provider.Tool) bool {
	return deferred(t) && (t.Kind == provider.ToolKindFunction || t.Kind == provider.ToolKindCustom)
}

func newSession(messages []provider.Message, options *provider.CompleteOptions) *session {
	s := &session{
		options:  options,
		loaded:   map[string]bool{},
		declared: map[string]entry{},
		aliases:  map[string]string{},
	}
	s.register(options.Tools, false)
	for _, m := range messages {
		for _, p := range m.Content {
			if r := p.ToolResult; r != nil && r.Kind == provider.ToolKindToolSearch && r.Execution == "client" && r.Status == provider.ToolResultCompleted {
				s.register(Tools(r.Payload), true)
			}
		}
	}
	unique := func(name string) string {
		for {
			if _, ok := s.lookup(provider.ToolCall{Name: name}); !ok {
				return name
			}
			name = "_" + name
		}
	}
	s.hosted = unique("search_tools")
	s.client = unique(Name)
	for _, tool := range options.Tools {
		if tool.Kind == provider.ToolKindToolSearch && tool.Execution != "client" {
			s.variant = cmp.Or(tool.Name, Name)
		}
	}
	if choice := options.ToolOptions; choice != nil {
		if len(choice.Allowed) > 0 || choice.Choice == provider.ToolChoiceNone {
			s.variant = ""
		}
		for _, name := range choice.Allowed {
			s.loaded[name] = true
		}
	}
	return s
}

func (s *session) helper() provider.Tool {
	key, description := "query", "Search for available tools by exact function name or descriptive keywords. Call a matching function after it is loaded."
	if s.variant == "tool_search_tool_regex" {
		key, description = "pattern", "Find tools by a Go regular expression matching a tool name, description or parameter. Use (?i) for case-insensitive matching. Call a matching function after it is loaded."
	}
	return provider.Tool{Name: s.hosted, Description: description, Strict: new(false), Parameters: map[string]any{
		"type": "object", "properties": map[string]any{key: map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer", "minimum": 1}},
		"required": []string{key}, "additionalProperties": false,
	}}
}

// Only transmit eager schemas and functions discovered on this conversation.
// Keep namespaces on APIs that support them. The ordinary adapter flattens
// them for the remaining backends.
func (s *session) request(allowSearch bool) *provider.CompleteOptions {
	opts := *s.options
	opts.HostedTools = nil
	pending := false
	var visible selection
	for _, e := range s.catalog {
		t := *e.tool
		if !allowSearch && e.group == nil && s.options.HostedTools[t.Name] != nil {
			continue
		}
		if t.Kind == provider.ToolKindToolSearch {
			if t.Execution != "client" {
				continue
			}
			t = FunctionTool(t)
			t.Name = s.client
			s.hasClient = true
		}
		if searchable(t) && !s.loaded[e.name] {
			pending = true
			continue
		}
		if deferred(t) {
			t.InputScoped = false
		}
		t.Deferred = nil
		visible.add(t, e.group)
	}
	opts.Tools = visible.tools
	s.active = pending && allowSearch && s.variant != ""
	if s.active {
		opts.Tools = append(opts.Tools, s.helper())
	}
	return &opts
}

func (s *session) functionName(execution string) string {
	if execution == "client" {
		return s.client
	}
	return s.hosted
}

// Old Gemini search IDs contained two signatures. Preserve the original
// call ID for replay without forwarding either opaque value to a backend.
func legacyID(id string) string {
	if raw, ok := strings.CutPrefix(id, "wmts_"); ok {
		data, err := base64.RawURLEncoding.DecodeString(raw)
		var old struct{ ID, Call, Result string }
		if err == nil && json.Unmarshal(data, &old) == nil && old.ID != "" && old.Call != "" && old.Result != "" {
			return old.ID
		}
	}
	return id
}

// Make each discovery an ordinary call/result pair. A Messages assistant
// turn can contain several such pairs followed by an executable tool call.
// A separate user result resets Gemini's signature boundary each time.
func (s *session) history(messages []provider.Message) []provider.Message {
	var input []provider.Message
	for _, m := range messages {
		var current *provider.Message
		for _, part := range m.Content {
			role := m.Role
			if add := part.AdditionalTools; add != nil && slices.ContainsFunc(add.Tools, needsInline) {
				copy := *add
				copy.Tools = slices.DeleteFunc(slices.Clone(add.Tools), needsInline)
				if len(copy.Tools) == 0 {
					continue
				}
				part.AdditionalTools = &copy
			}
			if c := part.ToolCall; c != nil && c.Kind == provider.ToolKindHosted {
				part.ToolCall = new(*c)
				part.ToolCall.Kind = provider.ToolKindFunction
			}
			if c := part.ToolCall; c != nil && c.Kind == provider.ToolKindToolSearch {
				s.searched = s.searched || c.IsHostedSearch()
				part.ToolCall = &provider.ToolCall{ID: legacyID(c.ID), Name: s.functionName(c.Execution), Arguments: c.Arguments}
			}
			if r := part.ToolResult; r != nil {
				if r.Status == provider.ToolResultCompleted {
					for _, p := range r.Parts {
						if p.ToolReference != "" {
							s.loaded[p.ToolReference] = true
						}
					}
				}
				if r.Kind == provider.ToolKindHosted {
					role = provider.MessageRoleUser
					part.ToolResult = &provider.ToolResult{ID: r.ID, Status: r.Status, Parts: r.Parts}
				}
				if r.Kind == provider.ToolKindToolSearch {
					part.ToolResult = s.functionResult(*r)
					if m.Role == provider.MessageRoleAssistant {
						role = provider.MessageRoleUser
					}
				}
			}
			// Parallel calls share one result turn. A following assistant
			// call starts a fresh turn with its own signature boundary.
			if current == nil || current.Role != role {
				next := m
				next.Content = nil
				if role != m.Role {
					next = provider.Message{Role: role}
				}
				input = append(input, next)
				current = &input[len(input)-1]
			}
			current.Content = append(current.Content, part)
		}
	}
	return input
}

func (s *session) functionResult(result provider.ToolResult) *provider.ToolResult {
	text := "No matching tools found."
	if result.Status == provider.ToolResultFailed {
		text = "Tool search failed."
		if len(result.Parts) > 0 {
			text = result.Parts[0].Text
		}
	} else {
		var names []string
		for e := range entries(Tools(result.Payload)) {
			if _, exists := s.declared[e.name]; !exists {
				continue
			}
			s.loaded[e.name] = true
			names = append(names, e.name)
		}
		if len(names) > 0 {
			text = "Loaded functions: " + strings.Join(names, ", ")
		}
	}
	// Keep the execution mode so the adapter can distinguish a rendered
	// search result from an ordinary client function result.
	return &provider.ToolResult{ID: legacyID(result.ID), Status: result.Status, Execution: result.Execution, Parts: []provider.Part{{Text: text}}}
}

func failed(id, code, message string) provider.ToolResult {
	result := provider.ToolResult{ID: id, Kind: provider.ToolKindToolSearch, Execution: "server", Status: provider.ToolResultFailed}
	result.Parts = []provider.Part{{Text: message}}
	result.Payload, _ = json.Marshal(map[string]string{"code": code, "message": message})
	return result
}
