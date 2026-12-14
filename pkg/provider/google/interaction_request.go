package google

import (
	"encoding/base64"
	"fmt"
	"mime"
	"slices"
	"strings"

	"github.com/adrianliechti/wingman/pkg/jsonutil"
	"github.com/adrianliechti/wingman/pkg/provider"
	"github.com/adrianliechti/wingman/pkg/provider/tools"
	"github.com/adrianliechti/wingman/pkg/provider/tools/custom"
	"github.com/adrianliechti/wingman/pkg/provider/tools/toolsearch"

	"google.golang.org/genai/interactions/models/interactions"
)

// Google's documented placeholder permits replaying tool traces from other
// models that cannot provide Gemini thought signatures. Real signatures are
// always replayed unchanged. The Interactions API accepts it on thought steps.
const unsignedThoughtSignature = "skip_thought_signature_validator"

func convertInteraction(model string, messages []provider.Message, options *provider.CompleteOptions) (*interactions.CreateModelInteraction, error) {
	messages, err := toolsearch.ResolveResults(messages, options.Tools)
	if err != nil {
		return nil, err
	}
	steps, err := convertMessages(messages)
	if err != nil {
		return nil, err
	}
	flatTools := provider.FlattenTools(options.Tools)
	// Client retrieval only accepts definitions in function_result. Keep
	// deferred tools in the local catalog for reference resolution above.
	if slices.ContainsFunc(flatTools, func(t provider.Tool) bool {
		return t.Kind == provider.ToolKindToolSearch && t.Execution == "client"
	}) {
		flatTools = slices.DeleteFunc(slices.Clone(flatTools), func(t provider.Tool) bool {
			return value(t.Deferred)
		})
	}
	tools, err := convertTools(flatTools)
	if err != nil {
		return nil, err
	}
	config := &interactions.GenerationConfig{
		MaxOutputTokens:   options.MaxTokens,
		StopSequences:     options.Stop,
		ThinkingSummaries: new(interactions.ThinkingSummariesNone),
	}
	if reasoning := options.ReasoningOptions; reasoning != nil {
		level, err := thinkingLevel(model, reasoning)
		if err != nil {
			return nil, err
		}
		config.ThinkingLevel = level
		if reasoning.IncludeSummary && reasoning.Type != provider.ReasoningTypeDisabled {
			config.ThinkingSummaries = new(interactions.ThinkingSummariesAuto)
		}
	}
	if len(tools) > 0 {
		choice := interactions.ToolChoiceTypeAuto
		if options.ToolOptions != nil && options.ToolOptions.Choice != "" {
			choice = interactions.ToolChoiceType(options.ToolOptions.Choice)
		}
		if choice == interactions.ToolChoiceTypeAuto {
			for _, tool := range flatTools {
				if tool.Strict != nil && *tool.Strict {
					choice = interactions.ToolChoiceTypeValidated
					break
				}
			}
		}
		selection := interactions.NewToolChoice(choice)
		if options.ToolOptions != nil && len(options.ToolOptions.Allowed) > 0 && choice == interactions.ToolChoiceTypeAny {
			selection = interactions.NewToolChoice(interactions.ToolChoiceConfig{
				AllowedTools: &interactions.AllowedTools{Mode: &choice, Tools: options.ToolOptions.Allowed},
			})
		}
		config.ToolChoice = &selection
	}
	request := &interactions.CreateModelInteraction{
		Model:            interactions.Model(strings.TrimPrefix(model, "models/")),
		Input:            new(interactions.NewInteractionsInput(steps)),
		GenerationConfig: config,
		Tools:            tools,
		Store:            new(false),
		Stream:           new(true),
		ServiceTier:      serviceTier(options.Tier),
	}
	var instructions []string
	for _, message := range messages {
		if message.Role == provider.MessageRoleSystem {
			for _, part := range message.Content {
				if part.Text != "" {
					instructions = append(instructions, part.Text)
				}
			}
		}
	}
	if len(instructions) > 0 {
		request.SystemInstruction = new(strings.Join(instructions, "\n\n"))
	}
	var formats []interactions.ResponseFormat
	if options.OutputOptions != nil {
		for _, modality := range options.OutputOptions.Modalities {
			switch modality {
			case provider.OutputText:
				formats = append(formats, interactions.NewResponseFormat(interactions.TextResponseFormat{}))
			case provider.OutputImage:
				formats = append(formats, interactions.NewResponseFormat(interactions.ImageResponseFormat{}))
			case provider.OutputAudio:
				formats = append(formats, interactions.NewResponseFormat(interactions.AudioResponseFormat{}))
			case provider.OutputVideo:
				formats = append(formats, interactions.NewResponseFormat(interactions.VideoResponseFormat{}))
			default:
				return nil, fmt.Errorf("gemini: unsupported response modality %q", modality)
			}
		}
	}
	if options.Schema != nil {
		if len(formats) > 0 && !slices.Equal(options.OutputOptions.Modalities, []provider.OutputModality{provider.OutputText}) {
			return nil, fmt.Errorf("gemini: JSON output requires the text modality")
		}
		format := interactions.NewResponseFormat(interactions.TextResponseFormat{
			MimeType: new(interactions.TextResponseFormatMimeTypeApplicationJSON),
			Schema:   options.Schema.Properties,
		})
		request.ResponseFormat = new(interactions.NewCreateModelInteractionResponseFormat(format))
	} else if len(formats) == 1 {
		request.ResponseFormat = new(interactions.NewCreateModelInteractionResponseFormat(formats[0]))
	} else if len(formats) > 1 {
		request.ResponseFormat = new(interactions.NewCreateModelInteractionResponseFormat(formats))
	}
	return request, nil
}

// Low is the common floor for Gemini text models: several models do not
// support minimal or disabling thinking. An omitted effort keeps the default.
func thinkingLevel(model string, reasoning *provider.ReasoningOptions) (*interactions.ThinkingLevel, error) {
	if reasoning.Type == provider.ReasoningTypeDisabled {
		return new(interactions.ThinkingLevelLow), nil
	}
	switch reasoning.Effort {
	case "":
		return nil, nil
	case provider.EffortMinimal, provider.EffortLow:
		return new(interactions.ThinkingLevelLow), nil
	case provider.EffortMedium:
		return new(interactions.ThinkingLevelMedium), nil
	case provider.EffortXHigh, provider.EffortMax:
		switch strings.TrimPrefix(model, "models/") {
		case "gemini-4-neon", "gemini-4-hydrogen":
			// The SDK does not yet name the fourth thinking level.
			return new(interactions.ThinkingLevel("xhigh")), nil
		}
		return new(interactions.ThinkingLevelHigh), nil
	case provider.EffortHigh:
		return new(interactions.ThinkingLevelHigh), nil
	default:
		return nil, fmt.Errorf("gemini: unsupported reasoning effort %q", reasoning.Effort)
	}
}

// convertMessages preserves content order by flushing text/media at each
// thought or tool boundary. Tool results are independent execution steps.
func convertMessages(messages []provider.Message) ([]interactions.Step, error) {
	names := map[string]string{}
	for _, message := range messages {
		for _, part := range message.Content {
			if call := part.ToolCall; call != nil {
				id, _, _ := parseToolID(call.ID)
				names[id] = provider.FlattenToolName(*call)
			}
		}
	}
	steps := make([]interactions.Step, 0, len(messages))
	// Responses can split one assistant turn across several messages. A
	// signature covers its parallel calls until a user input or tool result.
	hasSignature := false
	for _, message := range messages {
		if message.Role != provider.MessageRoleUser && message.Role != provider.MessageRoleAssistant {
			continue
		}
		var content []interactions.Content
		flush := func() {
			if len(content) == 0 {
				return
			}
			if message.Role == provider.MessageRoleAssistant {
				// Thinking turns must begin with a thought, including when
				// imported text precedes a later summary or tool call.
				if !hasSignature {
					steps = append(steps, interactions.NewStep(interactions.ThoughtStep{Signature: new(unsignedThoughtSignature)}))
					hasSignature = true
				}
				steps = append(steps, interactions.NewStep(interactions.ModelOutputStep{Content: content}))
			} else {
				steps = append(steps, interactions.NewStep(interactions.UserInputStep{Content: content}))
				hasSignature = false
			}
			content = nil
		}
		for _, part := range message.Content {
			if part.Text != "" {
				content = append(content, interactions.NewContent(interactions.TextContent{Text: part.Text}))
			}
			if part.File != nil {
				media, err := fileContent(part.File)
				if err != nil {
					return nil, err
				}
				content = append(content, media)
			}
			if reasoning := part.Reasoning; reasoning != nil && message.Role == provider.MessageRoleAssistant {
				flush()
				thought := interactions.ThoughtStep{}
				if reasoning.Signature != "" {
					thought.Signature = new(reasoning.Signature)
				}
				parts := reasoning.Summary
				if reasoning.SummaryText() == "" {
					parts = reasoning.Content
				}
				for _, part := range parts {
					if part.Text == "" {
						continue
					}
					thought.Summary = append(thought.Summary, interactions.NewThoughtSummaryContent(interactions.TextContent{Text: part.Text}))
				}
				if thought.Signature != nil || len(thought.Summary) > 0 {
					if thought.Signature == nil {
						thought.Signature = new(unsignedThoughtSignature)
					}
					steps = append(steps, interactions.NewStep(thought))
					hasSignature = true
				}
			}
			if call := part.ToolCall; call != nil {
				flush()
				if call.Kind == provider.ToolKindToolSearch && call.Execution != "client" {
					step, err := searchCallStep(call)
					if err != nil {
						return nil, err
					}
					steps = append(steps, step)
					continue
				}
				arguments := call.Arguments
				if call.Kind == provider.ToolKindCustom && !custom.IsWrapped(arguments) {
					arguments = custom.Wrap(arguments)
				}
				if arguments == "" {
					arguments = "{}"
				}
				data, err := toolArguments(arguments)
				if err != nil {
					return nil, fmt.Errorf("gemini: tool call %q arguments must be a JSON object", call.ID)
				}
				id, encodedName, signature := parseToolID(call.ID)
				name := provider.FlattenToolName(*call)
				if name == "" {
					name = encodedName
				}
				// Older Wingman histories put the signature on the tool ID.
				// Interactions represents it as a preceding thought step.
				if signature != "" {
					steps = append(steps, interactions.NewStep(interactions.ThoughtStep{Signature: &signature}))
					hasSignature = true
				}
				if !hasSignature {
					steps = append(steps, interactions.NewStep(interactions.ThoughtStep{Signature: new(unsignedThoughtSignature)}))
					hasSignature = true
				}
				steps = append(steps, interactions.NewStep(interactions.FunctionCallStep{ID: id, Name: name, Arguments: data}))
			}
			if result := part.ToolResult; result != nil {
				flush()
				if result.Kind == provider.ToolKindToolSearch {
					step, err := searchResultStep(result)
					if err != nil {
						return nil, err
					}
					steps = append(steps, step)
					// Search signatures do not cover a following function call.
					hasSignature = false
					continue
				}
				id, name, _ := parseToolID(result.ID)
				if name == "" {
					name = names[id]
				}
				parts := make([]interactions.FunctionResultSubcontent, 0, len(result.Parts))
				var text strings.Builder
				var hasMedia bool
				for _, part := range result.Parts {
					if part.Text != "" {
						text.WriteString(part.Text)
						parts = append(parts, interactions.NewFunctionResultSubcontent(interactions.TextContent{Text: part.Text}))
					}
					if part.File != nil {
						media, err := fileContent(part.File)
						if err != nil {
							return nil, err
						}
						switch {
						case media.ImageContent != nil:
							hasMedia = true
							parts = append(parts, interactions.NewFunctionResultSubcontent(*media.ImageContent))
						case media.DocumentContent != nil:
							hasMedia = true
							parts = append(parts, interactions.NewFunctionResultSubcontent(*media.DocumentContent))
						case media.AudioContent != nil:
							hasMedia = true
							parts = append(parts, interactions.NewFunctionResultSubcontent(*media.AudioContent))
						case media.VideoContent != nil:
							hasMedia = true
							parts = append(parts, interactions.NewFunctionResultSubcontent(*media.VideoContent))
						case media.TextContent != nil:
							text.WriteString(media.TextContent.Text)
							parts = append(parts, interactions.NewFunctionResultSubcontent(*media.TextContent))
						default:
							return nil, fmt.Errorf("gemini: tool results do not support %q files", part.File.ContentType)
						}
					}
				}
				// A text result is a string. Content arrays are multimodal,
				// which older models reject even if every element is text.
				output := interactions.NewFunctionResultStepResultUnion(text.String())
				if hasMedia {
					output = interactions.NewFunctionResultStepResultUnion(parts)
				}
				response := interactions.FunctionResultStep{
					CallID: id, IsError: new(result.Status == provider.ToolResultFailed),
					Result: output,
				}
				if name != "" {
					response.Name = &name
				}
				steps = append(steps, interactions.NewStep(response))
				hasSignature = false
			}
		}
		flush()
	}
	return steps, nil
}

func toolArguments(arguments string) (map[string]any, error) {
	var object map[string]any
	if err := jsonutil.Unmarshal([]byte(arguments), &object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, fmt.Errorf("expected a JSON object")
	}
	return object, nil
}

// documentTypes are the formats Gemini's document parser accepts, inline or
// by URI. Other text formats are sent as plain text.
var documentTypes = map[string]bool{
	"application/pdf": true,
	"text/csv":        true,

	"application/msword": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template": true,
	"application/vnd.oasis.opendocument.text":                                 true,

	"application/vnd.ms-powerpoint":                                             true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.oasis.opendocument.presentation":                           true,

	"application/vnd.ms-excel": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": true,
	"application/vnd.oasis.opendocument.spreadsheet":                    true,
}

func fileContent(file *provider.File) (interactions.Content, error) {
	mediaType, params, err := mime.ParseMediaType(file.ContentType)
	if err != nil {
		return interactions.Content{}, fmt.Errorf("gemini: invalid file content type %q", file.ContentType)
	}
	var data, uri *string
	if reference := file.URI(); reference != "" {
		uri = &reference
	} else {
		content := file.Content
		// Interactions has no sample rate field. A WAV header preserves
		// the rate without changing the PCM samples.
		if mediaType == "audio/pcm" {
			rate, err := provider.PCMRate(params)
			if err != nil {
				return interactions.Content{}, err
			}
			content = encodeWAV(content, audioFormat{sampleRate: rate, channels: 1, bitsPerSample: 16})
			mediaType = "audio/wav"
		}
		data = new(base64.StdEncoding.EncodeToString(content))
	}
	switch {
	case strings.HasPrefix(mediaType, "image/"):
		return interactions.NewContent(interactions.ImageContent{Data: data, URI: uri, MimeType: new(interactions.ImageContentMimeType(mediaType))}), nil
	case strings.HasPrefix(mediaType, "audio/"):
		return interactions.NewContent(interactions.AudioContent{Data: data, URI: uri, MimeType: new(interactions.AudioContentMimeType(mediaType))}), nil
	case strings.HasPrefix(mediaType, "video/"):
		return interactions.NewContent(interactions.VideoContent{Data: data, URI: uri, MimeType: new(interactions.VideoContentMimeType(mediaType))}), nil
	case documentTypes[mediaType]:
		return interactions.NewContent(interactions.DocumentContent{Data: data, URI: uri, MimeType: new(interactions.DocumentContentMimeType(mediaType))}), nil
	case strings.HasPrefix(mediaType, "text/") || mediaType == "application/json":
		return interactions.NewContent(interactions.TextContent{Text: string(file.Content)}), nil
	default:
		return interactions.Content{}, fmt.Errorf("gemini: unsupported file content type %q", file.ContentType)
	}
}

func convertTools(definitions []provider.Tool) ([]interactions.Tool, error) {
	var functions []interactions.Tool
	for _, tool := range definitions {
		if tool.Kind == provider.ToolKindToolSearch {
			functions = append(functions, searchTool(tool))
			continue
		}
		tool, err := tools.Function(tool)
		if err != nil {
			return nil, err
		}
		functions = append(functions, interactions.NewTool(interactions.Function{
			Name: new(tool.Name), Description: new(tool.Description), Parameters: tool.Parameters, DeferLoading: tool.Deferred,
		}))
	}
	return functions, nil
}
