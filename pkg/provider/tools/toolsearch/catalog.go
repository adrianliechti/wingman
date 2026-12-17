package toolsearch

import (
	"iter"
	"slices"

	"github.com/adrianliechti/wingman/pkg/provider"
)

// A catalog entry keeps the original declaration so a ranked lookup never
// needs to split a flattened name or scan the catalog for its namespace.
type entry struct {
	name        string
	tool, group *provider.Tool
}

func entries(tools []provider.Tool) iter.Seq[entry] {
	return func(yield func(entry) bool) {
		for i := range tools {
			t := &tools[i]
			// A deferred namespace is discovered as a single declaration.
			if len(t.Tools) == 0 || deferred(*t) {
				if !yield(entry{t.Name, t, nil}) {
					return
				}
				continue
			}
			for j := range t.Tools {
				child := &t.Tools[j]
				name := provider.FlattenToolName(provider.ToolCall{Namespace: t.Name, Name: child.Name})
				if !yield(entry{name, child, t}) {
					return
				}
			}
		}
	}
}

// Build partial namespaces in first-match order. A client result can
// introduce more members of a namespace already present in the request.
type selection struct {
	tools  []provider.Tool
	groups map[string]int
}

func (s *selection) add(t provider.Tool, group *provider.Tool) {
	if group == nil {
		s.tools = append(s.tools, t)
		return
	}
	if s.groups == nil {
		s.groups = make(map[string]int)
	}
	i, ok := s.groups[group.Name]
	if !ok {
		i = len(s.tools)
		s.groups[group.Name] = i
		ns := *group
		// A namespace with deferred members is supplied once, request-wide,
		// as its visible members change between generation rounds.
		if ns.InputScoped && needsInline(ns) {
			ns.InputScoped = false
		}
		ns.Tools = nil
		s.tools = append(s.tools, ns)
	}
	s.tools[i].Tools = append(s.tools[i].Tools, t)
}

func (s *session) register(tools []provider.Tool, client bool) {
	for e := range entries(tools) {
		if client {
			if _, exists := s.declared[e.name]; exists {
				continue
			}
			if e.tool.Parameters == nil && e.tool.Kind == provider.ToolKindFunction {
				e.tool.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
			}
		}
		s.declared[e.name] = e
		s.catalog = append(s.catalog, e)
		// Hidden tools are absent from the provider's declarations. Check
		// both flattened names and Responses' implicit functions namespace.
		if e.group != nil && e.group.Name == "functions" {
			s.aliases[e.tool.Name] = e.name
		}
		for _, member := range e.tool.Tools {
			flat := provider.FlattenToolName(provider.ToolCall{Namespace: e.name, Name: member.Name})
			s.aliases[flat] = e.name
			if e.name == "functions" {
				s.aliases[member.Name] = e.name
			}
		}
	}
}

func (s *session) lookup(call provider.ToolCall) (entry, bool) {
	if call.Namespace != "" {
		if group, ok := s.declared[call.Namespace]; ok && len(group.tool.Tools) > 0 {
			return group, true
		}
		e, ok := s.declared[provider.FlattenToolName(call)]
		return e, ok
	}
	if e, ok := s.declared[call.Name]; ok {
		return e, true
	}
	if name, ok := s.aliases[call.Name]; ok {
		return s.declared[name], true
	}
	return entry{}, false
}

func (s *session) payload(names []string) ([]byte, error) {
	var matches selection
	for _, name := range names {
		e := s.declared[name]
		if len(e.tool.Tools) > 0 && deferred(*e.tool) {
			matches.add(provider.Tool{Name: name}, nil)
			continue
		}
		matches.add(*e.tool, e.group)
	}
	return Payload(matches.tools)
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

func needsInline(t provider.Tool) bool {
	return t.Kind == provider.ToolKindToolSearch || deferred(t) || slices.ContainsFunc(t.Tools, needsInline)
}
