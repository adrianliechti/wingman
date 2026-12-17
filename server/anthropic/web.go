package anthropic

import (
	"context"
	"encoding/json/v2"
	"fmt"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/web"
)

func webName(t ToolParam) string {
	switch t.Type {
	case "web_search_20250305", "web_search_20260209", "web_search_20260318":
		return web.Search
	case "web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309", "web_fetch_20260318":
		return web.Fetch
	}
	return ""
}

func (h *Handler) configureWeb(ctx context.Context, tools []ToolParam, history []MessageParam, opts *provider.CompleteOptions, messages []provider.Message) error {
	for i, t := range tools {
		name := webName(t)
		if name == "" {
			continue
		}
		o := web.Options{Allowed: t.AllowedDomains, Blocked: t.BlockedDomains, Limit: t.MaxUses, MaxTokens: t.MaxContentTokens}
		if name == web.Fetch {
			o.MaxURLLength = 250
			o.PriorURLs = webResultURLs(history)
		}
		if t.Citations != nil {
			o.Citations = t.Citations.Enabled
		}
		if t.UserLocation != nil {
			o.Location = t.UserLocation.Country
		}
		for source, filter := range t.URLSources {
			if filter.Type != "none" && filter.Type != "all" {
				return fmt.Errorf("tools.%d.url_sources: only all and none are supported", i)
			}
			switch source {
			case "user_input":
				o.NoUserURLs = filter.Type == "none"
			case "client_tool_results":
				o.NoClientURLs = filter.Type == "none"
			case "server_tool_results":
				o.NoServerURLs = filter.Type == "none"
			default:
				return fmt.Errorf("tools.%d.url_sources: unknown source", i)
			}
		}
		if err := h.WebServices(ctx).Attach(opts, messages, name, o); err != nil {
			return fmt.Errorf("tools.%d (%s): %w", i, t.Type, err)
		}
	}
	return nil
}

// Replayed assistant prose never authorizes a URL. Only the URL
// fields of structured web results carry over to the next request.
func webResultURLs(history []MessageParam) []string {
	var urls []string
	for _, m := range history {
		if m.Role != MessageRoleAssistant {
			continue
		}
		blocks, _ := parseContentBlocks(m.Content)
		for _, b := range blocks {
			var items []any
			switch b.Type {
			case "web_search_tool_result":
				items, _ = b.Content.([]any)
			case "web_fetch_tool_result":
				items = []any{b.Content}
			}
			for _, item := range items {
				obj, _ := item.(map[string]any)
				if raw, ok := obj["url"].(string); ok {
					urls = append(urls, raw)
				}
			}
		}
	}
	return urls
}

type ServerToolUsage struct {
	Search int `json:"web_search_requests"`
	Fetch  int `json:"web_fetch_requests"`
}

func webUsage(m *provider.Message) *ServerToolUsage {
	var u ServerToolUsage
	if m != nil {
		for _, p := range m.Content {
			if r := p.ToolResult; r != nil && r.Kind == provider.ToolKindHosted {
				if r.Name == web.Search {
					u.Search++
				} else {
					u.Fetch++
				}
			}
		}
	}
	if u.Search+u.Fetch == 0 {
		return nil
	}
	return &u
}

func webBlocks(r *provider.ToolResult) []ContentBlock {
	data := web.Read(r)
	id := "srvtoolu_" + r.ID
	call := ContentBlock{ID: id, Type: "server_tool_use", Name: r.Name, Caller: &BlockCaller{Type: "direct"}}
	output := ContentBlock{Type: r.Name + "_tool_result", ToolUseID: id}
	if r.Name == web.Search {
		call.Input = map[string]string{"query": data.Query}
	} else {
		call.Input = map[string]string{"url": data.URL}
	}
	switch {
	case data.Error != "":
		output.Content = map[string]any{"type": r.Name + "_tool_result_error", "error_code": data.Error}
	case r.Name == web.Search:
		results := []map[string]any{}
		for _, s := range data.Sources {
			results = append(results, map[string]any{"type": "web_search_result", "url": s.URL, "title": s.Title, "encrypted_content": ""})
		}
		output.Content = results
	case len(data.Sources) > 0:
		s := data.Sources[0]
		output.Content = map[string]any{"type": "web_fetch_result", "url": data.URL, "retrieved_at": data.RetrievedAt, "content": map[string]any{
			"type": "document", "title": s.Title, "citations": map[string]bool{"enabled": data.Citations}, "source": map[string]string{"type": "text", "media_type": "text/plain", "data": s.Text},
		}}
	}
	return []ContentBlock{call, output}
}

func (s *StreamingAccumulator) webResult(r *provider.ToolResult) error {
	blocks := webBlocks(r)
	input, err := json.Marshal(blocks[0].Input)
	if err != nil {
		return err
	}
	blocks[0].Input = map[string]any{}
	for i := range blocks {
		index, err := s.startBlock(&blocks[i])
		if err != nil {
			return err
		}
		if i == 0 {
			if err := s.emitEvent(StreamEvent{Type: StreamEventContentBlockDelta, Index: index, Delta: &Delta{Type: "input_json_delta", PartialJSON: string(input)}}); err != nil {
				return err
			}
		}
		if err := s.stopBlock(index); err != nil {
			return err
		}
	}
	return nil
}
