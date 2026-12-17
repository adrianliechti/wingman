package responses

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/web"
)

type WebFilters struct {
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
}

type WebSearchCall struct {
	Type   string         `json:"type"`
	ID     string         `json:"id"`
	Status string         `json:"status"`
	Action map[string]any `json:"action,omitzero"`
}

func (h *Handler) configureWeb(ctx context.Context, req ResponsesRequest, opts *provider.CompleteOptions, messages []provider.Message) error {

	forced := req.ToolChoice != nil && req.ToolChoice.Hosted != nil && (req.ToolChoice.Hosted.Type == "web_search" || req.ToolChoice.Hosted.Type == "web_search_preview")
	for _, t := range req.Tools {
		if t.Type != ToolTypeWebSearch && t.Type != "web_search_preview" {
			continue
		}
		services := h.WebServices(ctx)
		// Codex advertises search even on deployments without a searcher.
		if services.Searcher == nil && services.Researcher == nil && !forced {
			continue
		}
		if t.ExternalWebAccess != nil && !*t.ExternalWebAccess {
			return fmt.Errorf("cached-only web search is unavailable")
		}
		settings := web.Options{Limit: req.MaxToolCalls}
		if t.Filters != nil {
			settings.Allowed, settings.Blocked = t.Filters.AllowedDomains, t.Filters.BlockedDomains
		}
		if t.UserLocation != nil {
			settings.Location = t.UserLocation.Country
		}
		if err := services.Attach(opts, messages, web.Search, settings); err != nil {
			return err
		}
	}
	if forced {
		if opts.HostedTools[web.Search] == nil {
			return fmt.Errorf("tool_choice requires web_search")
		}
		opts.ToolOptions = &provider.ToolOptions{Choice: provider.ToolChoiceAny, Allowed: []string{web.Search}}
	}
	return nil
}

func webItem(r *provider.ToolResult, include bool) *WebSearchCall {
	data := web.Read(r)
	item := &WebSearchCall{Type: "web_search_call", ID: "ws_" + r.ID, Status: "completed", Action: map[string]any{"type": "search", "query": data.Query}}
	if data.Error != "" {
		item.Status = "failed"
	}
	if include {
		sources := []map[string]string{}
		for _, s := range data.Sources {
			sources = append(sources, map[string]string{"type": "url", "url": s.URL})
		}
		item.Action["sources"] = sources
	}
	return item
}

func webEvents(w http.ResponseWriter, e StreamEvent, next func() int, include bool) error {
	item := webItem(e.ToolResult, include)
	added := e.Type == StreamEventToolSearchResultAdded
	output := func(kind string) error {
		return writeEvent(w, kind, map[string]any{"type": kind, "sequence_number": next(), "output_index": e.OutputIndex, "item": item})
	}
	progress := func(status string) error {
		kind := "response.web_search_call." + status
		return writeEvent(w, kind, map[string]any{"type": kind, "sequence_number": next(), "output_index": e.OutputIndex, "item_id": item.ID})
	}
	if added {
		item.Status = "in_progress"
		item.Action = nil
		if err := output("response.output_item.added"); err != nil {
			return err
		}
		if err := progress("in_progress"); err != nil {
			return err
		}
		return progress("searching")
	}
	if item.Status == "completed" {
		if err := progress("completed"); err != nil {
			return err
		}
	}
	return output("response.output_item.done")
}

// Only cite source links actually present in the answer. Offsets are in
// Unicode characters, independent of how the upstream split the text.
func webAnnotations(text string, sources []web.Source) []any {
	out := []any{}
	for _, s := range sources {
		if s.URL == "" {
			continue
		}
		index := strings.Index(text, s.URL)
		if index < 0 {
			continue
		}
		end := index + len(s.URL)
		if end < len(text) && !strings.ContainsAny(text[end:end+1], " \t\n)]>.,;") {
			continue
		}
		start := utf8.RuneCountInString(text[:index])
		out = append(out, map[string]any{"type": "url_citation", "url": s.URL, "title": s.Title, "start_index": start, "end_index": start + utf8.RuneCountInString(s.URL)})
	}
	slices.SortStableFunc(out, func(a, b any) int {
		return a.(map[string]any)["start_index"].(int) - b.(map[string]any)["start_index"].(int)
	})
	return out
}
