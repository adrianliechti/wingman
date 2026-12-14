# Provider compatibility

Reviewed on December 12, 2026. This is a contract review of Wingman's upstream adapters. The linked specifications describe provider behavior. The checks below distinguish local tests from live calls.

## Switching models

For the widest compatibility, use named functions with JSON object parameters, keep the original call IDs and replay the conversation. The [tool adapter](../pkg/provider/tools/adapter.go) runs after routing, so a failed attempt cannot replace the history used by the next upstream. The application executes the functions.

| Upstream | What changes when routing |
| --- | --- |
| [OpenAI Responses](https://developers.openai.com/api/docs/guides/async-tool-calling) | Known GPT-6 Astra models accept async declarations. [Hosted search](https://developers.openai.com/api/docs/guides/tools-tool-search) starts at GPT-5.4. Opaque deployment names use the portable path. |
| [Anthropic Messages](https://platform.claude.com/docs/en/agents-and-tools/tool-use/async-tools) | Supported models accept running results and a wait tool. [Each call gets one result per turn](https://platform.claude.com/docs/en/agents-and-tools/tool-use/async-tool-errors). [Hosted search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) starts at Claude 4.5. |
| [Gemini Interactions](https://ai.google.dev/gemini-api/docs/function-calling) | Functions and results stay paired. Wingman flattens namespaces and presents wait as a function. Google will [redirect Argon requests to Carbon](https://ai.google.dev/gemini-api/docs/deprecations) on December 15, 2026. The live tests target Carbon directly. |
| [Bedrock Converse](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolResultBlock.html) | Uses the same paired history. Only Nova and Claude 3 and 4 receive a tool result status. Other models receive errors as text. |
| [xAI](https://docs.x.ai/developers/tools/function-calling) and [Chat Completions](https://developers.openai.com/api/docs/guides/function-calling) | Ordinary functions carry pending work, progress and final outcomes. Hosted discovery becomes an inline catalog. |

Wingman also sends Responses requests to [Azure OpenAI](https://learn.microsoft.com/en-us/azure/ai-foundry/openai/how-to/responses), [Mistral](https://docs.mistral.ai/inference/conversations/responses), [OpenRouter](https://openrouter.ai/docs/api/reference/responses/overview), [NVIDIA NIM](https://docs.nvidia.com/nim/large-language-models/latest/api-reference.html), [Ollama](https://docs.ollama.com/api/openai-compatibility) and [llama.cpp](https://github.com/ggml-org/llama.cpp/tree/master/tools/server). Support depends on the server version and model. In particular, Mistral documents client functions only, and Ollama Cloud excludes custom tool replay. Use `openai-compatible` for the Chat Completions transport.

With [OpenAI Realtime](https://developers.openai.com/api/docs/guides/realtime-conversations) and [Nova 2 Sonic](https://docs.aws.amazon.com/nova/latest/nova2-userguide/sonic-async-tools.html), clients can omit `async`. [Gemini Live](https://ai.google.dev/gemini-api/docs/live-api/tools#async-function-calling) varies by model and thinking mode. See the [session settings and replay examples](../API.md#asynchronous-tools). A live connection belongs to one upstream.

## Other adapter contracts

| Area | Upstream references and constraints |
| --- | --- |
| Decisions | [OpenAI](https://developers.openai.com/api/docs/guides/decisions), [Gemini](https://ai.google.dev/api/decisions) and [TypeSafe](https://api.typesafe.ai/openapi.json) use distinct question and answer formats. Gemini requires one shared input and does not accept box questions. |
| Speech | [Azure transcription](https://learn.microsoft.com/en-us/azure/ai-services/speech-service/rest-speech-to-text) uses `2025-10-15`. [Azure synthesis](https://learn.microsoft.com/en-us/azure/ai-services/speech-service/rest-text-to-speech) uses SSML. [Mistral speech](https://docs.mistral.ai/studio/audio/text-to-speech/generate-speech) returns base64 audio. [xAI](https://docs.x.ai/developers/model-capabilities/audio/text-to-speech), [OpenRouter](https://openrouter.ai/docs/guides/overview/multimodal/audio) and [OpenAI](https://developers.openai.com/api/docs/guides/audio) have separate format mappings. |
| Images and video | [xAI edits](https://docs.grok.com/developers/model-capabilities/images/multi-image-editing) accept five sources including guides. [OpenRouter](https://openrouter.ai/docs/api/api-reference/video-generation/list-videos-content) and [OpenAI](https://developers.openai.com/api/docs/guides/video-generation) expose authenticated video downloads by job ID. Wingman uses [Gemini Omni](https://ai.google.dev/gemini-api/docs/video) through Interactions and downloads the generated file. |
| Hosted research | Claude offers newer [web fetch](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool) and [web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool) schemas dated 2026-03-18. The [research adapter](../pkg/researcher/anthropic/client.go) retains basic fetch and dynamic search because filtering fetched pages substantially slowed earlier tests. OpenAI uses the [Responses web search tool](https://developers.openai.com/api/docs/guides/tools-web-search). |
| Search and extraction | [Exa search](https://exa.ai/docs/reference/search) also powers hosted Exa research. [Exa deprecations](https://exa.ai/docs/reference/deprecations), [Tavily search](https://docs.tavily.com/documentation/api-reference/endpoint/search) and [extract](https://docs.tavily.com/documentation/api-reference/endpoint/extract) cover retrieval. DuckDuckGo uses HTML, which can change independently of versioned APIs. Document extraction also uses [Azure](https://learn.microsoft.com/en-us/azure/ai-services/document-intelligence/versioning/changelog-release-history), [Mistral OCR](https://docs.mistral.ai/capabilities/document_ai/basic_ocr), [Docling](https://github.com/docling-project/docling-serve) and [Kreuzberg](https://docs.kreuzberg.dev/guides/api-server/). |
| Translation and local bridges | [Google](https://docs.cloud.google.com/translate/docs/reference/rest), [DeepL](https://developers.deepl.com/api-reference/translate) and [Azure](https://learn.microsoft.com/en-us/azure/ai-services/translator/document-translation/reference/translate-document) provide translation. [Reranking](../pkg/provider/adapter/reranker) and [signature scoping](../pkg/provider/adapter/signatures) wrap existing providers. [MCP](https://modelcontextprotocol.io/specification/2026-07-28/server/tools) retains its own tool error flag. |

## SDK baseline

The reviewed Go SDKs match the published [OpenAI v4.6.0](https://github.com/openai/openai-go/releases/tag/v4.6.0), [Anthropic v2.21.0](https://github.com/anthropics/anthropic-sdk-go/releases/tag/v2.21.0), [Google Gen AI v1.82.0](https://github.com/googleapis/go-genai/releases/tag/v1.82.0) and [MCP v1.9.1](https://github.com/modelcontextprotocol/go-sdk/releases/tag/v1.9.1) releases. AWS Bedrock Runtime is pinned at v1.65.0. See [go.mod](../go.mod) for the current pins.

## Verification

- Local protocol and failover tests inspect the outbound requests, including the call IDs, deferred schemas and final outcomes. Run `go test -skip 'Live|Integration' ./pkg/provider/... ./server/... ./test/protocol`.
- `task test:async` is paid and opt-in. It exercises both client APIs against OpenAI, Claude and Gemini, plus supported realtime sessions. Each case uses synthetic prompts. A missing credential skips that route. Nova Sonic needs AWS credentials capable of SigV4 signing.
- These tests do not certify every model or deployment. To qualify a failover pair, repeat a representative tool workflow on both models and verify that the client can use the same transcript after switching.
