package anthropic

import (
	"encoding/json/v2"
	"fmt"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

func parseToolSearchResult(id string, data []byte) (provider.ToolResult, error) {
	var content anthropic.BetaToolSearchToolResultBlockContentUnion
	if err := json.Unmarshal(data, &content); err != nil {
		return provider.ToolResult{}, err
	}
	result := provider.ToolResult{ID: id, Kind: provider.ToolKindToolSearch, Execution: "server"}
	switch content.Type {
	case "tool_search_tool_search_result":
		var tools []provider.Tool
		for _, reference := range content.ToolReferences {
			tools = append(tools, provider.Tool{Name: reference.ToolName})
		}
		payload, err := toolsearch.Payload(tools)
		result.Payload = payload
		return result, err
	case "tool_search_tool_result_error":
		result.Status = provider.ToolResultFailed
		result.Payload, _ = json.Marshal(map[string]string{"code": string(content.ErrorCode), "message": content.ErrorMessage})
		result.Parts = []provider.Part{{Text: content.ErrorMessage}}
		return result, nil
	default:
		return result, fmt.Errorf("unsupported tool search result %q", content.Type)
	}
}

func toolSearchResultContent(result provider.ToolResult) anthropic.BetaToolSearchToolResultBlockParamContentUnion {
	if result.Status == provider.ToolResultFailed {
		var detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		json.Unmarshal(result.Payload, &detail)
		if detail.Code == "" {
			detail.Code = "unavailable"
		}
		error := &anthropic.BetaToolSearchToolResultErrorParam{ErrorCode: anthropic.BetaToolSearchToolResultErrorParamErrorCode(detail.Code)}
		if detail.Message != "" {
			error.ErrorMessage = anthropic.String(detail.Message)
		}
		return anthropic.BetaToolSearchToolResultBlockParamContentUnion{OfRequestToolSearchToolResultError: error}
	}
	references := []anthropic.BetaToolReferenceBlockParam{}
	for _, tool := range provider.FlattenTools(toolsearch.Tools(result.Payload)) {
		references = append(references, anthropic.BetaToolReferenceBlockParam{ToolName: tool.Name})
	}
	return anthropic.BetaToolSearchToolResultBlockParamContentUnion{OfRequestToolSearchToolSearchResultBlock: &anthropic.BetaToolSearchToolSearchResultBlockParam{ToolReferences: references}}
}
