package gemini

import (
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/stretchr/testify/require"
)

func TestGeminiComputerExclusions(t *testing.T) {
	var request GenerateContentRequest
	require.NoError(t, decodeRequest(strings.NewReader(`{"tools":{"computer_use":{"environment":"ENVIRONMENT_BROWSER","excluded_predefined_functions":"click"}}}`), &request))
	tools, err := requestTools(request.Tools, false)
	require.NoError(t, err)
	call := func(name, args string) *Candidate {
		return toCandidate([]provider.Content{provider.ToolCallContent(provider.ToolCall{ID: "c", Name: name, Arguments: args})}, FinishReasonStop, tools...)
	}
	for _, bad := range []*Candidate{call("click", `{"x":0,"y":1,"intent":"select"}`), call("move", `{"x":1000,"y":1,"intent":"move"}`), call("take_screenshot", `{"intent":"see","safety_decision":{"decision":"allowed"}}`)} {
		require.Equal(t, FinishReasonMalformedFunctionCall, bad.FinishReason)
		require.Nil(t, bad.Content)
	}
	out := call("move", `{"x":999,"y":1,"intent":"move"}`)
	require.Equal(t, "require_confirmation", out.Content.Parts[0].FunctionCall.Args["safety_decision"].(map[string]any)["decision"])
	custom := &Tool{FunctionDeclarations: []*FunctionDeclaration{{Name: "click"}}}
	tools, err = requestTools(append(request.Tools, custom), false)
	require.NoError(t, err)
	require.Equal(t, "custom", call("click", `{"behavior":"custom"}`).Content.Parts[0].FunctionCall.Args["behavior"])
	request.Tools[0].ComputerUse.ExcludedPredefinedFunctions = nil
	_, err = requestTools(append(request.Tools, custom), false)
	require.Error(t, err)
	request.Tools[0].ComputerUse.EnablePromptInjectionDetection = true
	_, err = requestTools(request.Tools, false)
	require.Error(t, err)
}
