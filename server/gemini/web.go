package gemini

import (
	"context"
	"fmt"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/web"
)

type GoogleSearch struct {
	ExcludeDomains []string       `json:"excludeDomains,omitempty"`
	Unsupported    map[string]any `json:",unknown"`
}

func (h *Handler) configureWeb(ctx context.Context, tools []*Tool, opts *provider.CompleteOptions, messages []provider.Message) error {
	for i, t := range tools {
		if t == nil {
			continue
		}
		if g := t.GoogleSearch; g != nil {
			if len(g.Unsupported) > 0 {
				return fmt.Errorf("tools.%d: unsupported googleSearch settings", i)
			}
			if err := h.WebServices(ctx).Attach(opts, messages, web.Search, web.Options{Blocked: g.ExcludeDomains}); err != nil {
				return err
			}
		}
		if t.URLContext != nil {
			if len(t.URLContext) > 0 {
				return fmt.Errorf("tools.%d: unsupported urlContext settings", i)
			}
			if err := h.WebServices(ctx).Attach(opts, messages, web.Fetch, web.Options{}); err != nil {
				return err
			}
		}
	}
	return nil
}

type GroundingMetadata struct {
	Queries []string         `json:"webSearchQueries,omitempty"`
	Chunks  []map[string]any `json:"groundingChunks,omitempty"`
}

type URLContextMetadata struct {
	URLs []map[string]string `json:"urlMetadata"`
}

func (c *Candidate) addWebMetadata(content []provider.Content) {
	var search GroundingMetadata
	var fetch URLContextMetadata
	for _, p := range content {
		r := p.ToolResult
		if r == nil || r.Kind != provider.ToolKindHosted {
			continue
		}
		data := web.Read(r)
		switch r.Name {
		case web.Search:
			search.Queries = append(search.Queries, data.Query)
			for _, source := range data.Sources {
				search.Chunks = append(search.Chunks, map[string]any{"web": map[string]string{"uri": source.URL, "title": source.Title}})
			}
			c.GroundingMetadata = &search
		case web.Fetch:
			status := "URL_RETRIEVAL_STATUS_SUCCESS"
			if data.Error != "" {
				status = "URL_RETRIEVAL_STATUS_ERROR"
			}
			fetch.URLs = append(fetch.URLs, map[string]string{"retrievedUrl": data.URL, "urlRetrievalStatus": status})
			c.URLContextMetadata = &fetch
		}
	}
}
