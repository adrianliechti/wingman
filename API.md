# OpenAI Compatible API

Temperature, top-p, and top-k controls are unsupported across all endpoints; models use their default sampling behavior.

OpenAI-compatible endpoints are available under `/v1`. Set the OpenAI SDK base URL to `http://localhost:4242/v1`. See [OpenAI API Reference](https://platform.openai.com/docs/api-reference) for full documentation.

All API routes, including Anthropic, Gemini, and native routes, accept request
compression through `Content-Encoding: gzip`, `x-gzip`, or `zstd`, for both JSON
and multipart bodies. Only one encoding layer is accepted; unsupported or stacked
encodings return `415`. The zstd window is limited to 8 MiB. Requests are decoded
as a stream, preserving support for larger uploads.

## Models

**Endpoints:** `GET /v1/models`, `GET /v1/models/{id}`

List available models or get a specific model by ID.

`GET /v1/models` lists provider models first, followed by routers and then agents.
It preserves declaration order within each section, including the order of
providers and their models. Each ID appears once, at its first declaration.
Visibility and access policies filter the list. Setting `default: true` leaves
the order unchanged.

## Chat Completions

**Endpoint:** `POST /v1/chat/completions`

| Parameter                | Type         | Description                                         |
|--------------------------|--------------|-----------------------------------------------------|
| `model`                  | String       | Model ID                                            |
| `messages`               | Array        | Conversation messages                               |
| `stream`                 | Boolean      | Enable streaming                                    |
| `stream_options`         | Object       | Streaming options (`include_usage`)                 |
| `max_completion_tokens`  | Integer      | Maximum tokens to generate                          |
| `stop`                   | String/Array | Stop sequences                                      |
| `tools`                  | Array        | Available tools/functions                           |
| `tool_choice`            | String/Object| Tool selection mode (auto, none, required)          |
| `parallel_tool_calls`    | Boolean      | Enable parallel tool execution                      |
| `response_format`        | Object       | Response format (text, json_object, json_schema)    |
| `reasoning_effort`       | String       | Reasoning effort (none, minimal, low, medium, high, xhigh, max) |
| `verbosity`              | String       | Output verbosity (low, medium, high)                |
| `prompt_cache_key`       | String       | Groups requests sharing a prefix; forwarded to backends that route caches by key |
| `prompt_cache_retention` | String       | `24h` asks for extended cache retention where the backend offers it |
| `prompt_cache_options`   | Object       | `mode` `implicit` (default) or `explicit`; explicit caches only at `prompt_cache_breakpoint` parts |

Prompt caching is on by default on every backend that supports it: the stable prefix (instructions, tools, earlier turns) is cached automatically, as on OpenAI, and cached tokens are reported in the usage details. A `prompt_cache_breakpoint` on a content part marks the end of a reusable prefix: GPT-5.6 and later take it natively, Claude backends receive it as a cache breakpoint, and other backends keep caching implicitly.

## Responses

**Endpoint:** `POST /v1/responses`

The router preserves upstream assistant message phases. Claude and Gemini Responses can contain unphased text. A native tool-use stop sets `end_turn: false`. Return the pending tool results to continue. A native end-of-turn stop sets `end_turn: true`.

Wingman returns `store: false`. When the backend supplies encrypted reasoning, plain requests receive it in the reasoning item's `encrypted_content`. New clients can omit the legacy `reasoning.encrypted_content` include. Wingman forwards it to compatible backends when a client explicitly requests it. To continue a streamed turn, keep the items from `response.output_item.done` in output order and send them back with the next input. [OpenAI reasoning guide](https://developers.openai.com/api/docs/guides/reasoning) and [streaming replay guidance](https://developers.openai.com/api/reference/resources/responses/methods/create).

| Parameter              | Type         | Description                                         |
|------------------------|--------------|-----------------------------------------------------|
| `model`                | String       | Model ID                                            |
| `input`                | String/Array | Input text or conversation messages                 |
| `stream`               | Boolean      | Enable streaming                                    |
| `service_tier`         | String       | Best-effort processing tier: `auto`, `default`, `flex`, or `priority` |
| `max_output_tokens`    | Integer      | Maximum tokens to generate                          |
| `tools`                | Array        | Available tools/functions                           |
| `tool_choice`          | String/Object| Tool selection mode (auto, none, required)          |
| `parallel_tool_calls`  | Boolean      | Enable parallel tool execution                      |
| `instructions`         | String       | System instructions                                 |
| `reasoning`            | Object       | Reasoning configuration (`effort`, `summary`)       |
| `text`                 | Object       | Text format and verbosity configuration             |
| `context_management`   | Array        | Context management (compaction with threshold)      |
| `include`              | Array        | Include options (e.g. `reasoning.encrypted_content`)|
| `truncation`           | String       | Truncation mode (auto, disabled)                    |
| `prompt_cache_key`     | String       | Groups requests sharing a prefix; forwarded to backends that route caches by key |
| `prompt_cache_retention` | String     | `24h` asks for extended cache retention where the backend offers it |
| `prompt_cache_options` | Object       | `mode` `implicit` (default) or `explicit`; explicit caches only at `prompt_cache_breakpoint` parts |

Image content parts accept `detail`: `auto`, `low`, `high`, or `original`. Responses preserves this preference for user images and images in function or custom tool outputs when forwarding to an OpenAI Responses backend. Omission keeps the backend default.

For GPT-6.3 Astra and [Gemini models that accept audio](https://ai.google.dev/gemini-api/docs/audio), send an `input_audio` part in a user message. Set `audio_url` to a base64 data URL. WAV and MP3 need no other fields. For raw mono, signed 16-bit little-endian PCM, set `format.type` to `audio/pcm` and `format.sample_rate` to 8000–48000 Hz. Wingman passes PCM through to Astra and adds a WAV header for Gemini, preserving the samples and rate.

Prompt caching is on by default on every backend that supports it: the stable prefix is cached automatically, as on OpenAI, and cached tokens are reported in `usage.input_tokens_details.cached_tokens`. A `prompt_cache_breakpoint` on an input content part marks the end of a reusable prefix: GPT-5.6 and later take it natively, Claude backends receive it as a cache breakpoint, and other backends keep caching implicitly.

Processing tier preferences use `Tier` internally and `service_tier` on the OpenAI-compatible wire. `auto`, omission, and unknown values keep the backend's default and share the empty internal value. `default` explicitly requests standard processing. Known values map as follows; unsupported preferences are omitted:

| Provider | `auto` | `default` | `flex` | `priority` |
|----------|--------|-----------|--------|------------|
| OpenAI / Azure OpenAI | Omit | `default` | `flex` | `priority` |
| Gemini Interactions | Omit | `standard` | `flex` | `priority` |
| Bedrock Converse | Omit | `default` | `flex` | `priority` |
| Claude direct | Omit | `speed: standard` | Omit | `speed: fast` |
| xAI | Omit | `default` | Omit | `priority` |
| Other OpenAI-compatible endpoints | Pass through | Pass through | Pass through | Pass through |

Availability still depends on the model, account, and region. OpenAI-compatible endpoints that explicitly reject `service_tier` with HTTP 400/422 are retried once without it, before any output is delivered. OpenAI-compatible capacity errors such as HTTP 429 are returned normally. Mistral's native selectors are `auto` and `standard_only`; through the generic adapter, rejected common values fall back to omission. OpenRouter supports Flex routing and priority routing with its own fallback rules.

Claude's mapping uses fast inference rather than its legacy Priority Tier capacity. `usage.speed: fast` maps back to `priority`, and `standard` maps to `default`. Unsupported fast mode (HTTP 400/422 referring to speed/fast) or unavailable fast capacity (HTTP 429/529) triggers one retry at standard speed before any completion is delivered. Bedrock uses AWS's native processing tiers separately. See [Claude fast mode](https://platform.claude.com/docs/en/build-with-claude/fast-mode).

The response's `service_tier` reports the provider's effective tier, including downgrades. Native `standard` is returned as `default`. It is `null` before the provider reports it or when that metadata is unavailable; the requested preference is never used as proof of the tier actually served.

References (checked 2026-10-16): [OpenAI Flex](https://developers.openai.com/api/docs/guides/flex-processing), [OpenAI Priority/Fast](https://developers.openai.com/api/docs/guides/fast-mode), [Azure](https://learn.microsoft.com/en-us/azure/foundry/openai/how-to/flex-processing), [Gemini Flex](https://ai.google.dev/gemini-api/docs/flex-inference?hl=en), [Gemini Priority](https://ai.google.dev/gemini-api/docs/priority-inference), [Bedrock](https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ServiceTier.html), [Claude](https://platform.claude.com/docs/en/api/service-tiers), [xAI](https://docs.x.ai/developers/advanced-api-usage/priority-processing), [OpenRouter](https://openrouter.ai/docs/guides/features/service-tiers), [Mistral](https://docs.mistral.ai/inference/priority-tier).

## Switching completion providers

Wingman checks completed strict JSON answers against the original schema before
returning them. Gemini and Anthropic response schemas use strict validation by
default. Streaming clients receive the answer after validation. A failed check
can trigger failover before any answer is sent. Refusals, incomplete turns and tool requests keep their normal
completion status.

Function allowlists apply even when the upstream lacks a native allowlist.
Wingman limits the declarations and checks returned calls. The application
remains responsible for authorizing and executing tools.

When replaying compacted history on another model, include the readable
summary. Wingman can forward it as conversation text. Encrypted-only history
requires the original model. Once output reaches a streaming client, Wingman
cannot switch models. Chat, Messages and Gemini streams report an error if a
terminal correction would require replacing text or calls already sent.

## Tool support by provider

The HTTP servers translate each client's tool declarations and history into `provider.Tool`, `provider.ToolCall` and `provider.ToolResult`. The [shared adapter](pkg/provider/tools/adapter.go) prepares a copy for each upstream attempt, including tools discovered later. The provider encodes the resulting request in its own API. When a call comes back, the server uses the client's declaration and namespace to choose the response format.

| Feature | Upstream behavior |
| --- | --- |
| File edits, shell commands | Wingman supplies ordinary function schemas on every completion backend. The client approves and executes each action. |
| Tool search | Wingman handles discovery, or the client handles it when requested. Providers receive ordinary functions. |
| Computer and browser use | Functions carry individual actions or an ordered action list. The client approves and executes them. |
| Web search and fetch | Wingman calls a configured retrieval service and returns evidence to the model as a text tool result. |
| Freeform custom tools and grammars | A function carries one string. The schema describes the grammar. Clients must validate the text. |
| Async calls and `wait` | Supported Responses models carry `async`. Waits use synchronous functions on every completion route. Realtime models advertise their own async capabilities. |
| Namespaces and `additional_tools` | Responses supports namespaces and, where available, positional declarations. Other routes flatten names and use request-level declarations. |

Hosted file search, code interpreter, MCP and image generation have no completion tool implementation. Recognizing a `tool_choice` value alone does not enable a tool.

A call cut off by the output limit reaches the client unchecked: Responses marks the item `incomplete` and Messages ends with `stop_reason: "max_tokens"`. Do not run it. Retry with a higher limit instead.

## File editing tools

Wingman declares file edits as ordinary functions on every upstream, including OpenAI and Claude. Your client still authorizes and executes edits. Return the result with the original call ID and replay the history when switching providers.

| Client declaration | Client receives | Return the result as |
| --- | --- | --- |
| Responses [`apply_patch`](https://developers.openai.com/api/docs/guides/tools-apply-patch) | One `apply_patch_call` per file with a create, update or delete operation | `apply_patch_call_output` with `completed` or `failed` |
| Responses `custom` named `apply_patch` at the top level | A `custom_tool_call` containing the full patch text, including renames and multiple files | `custom_tool_call_output` |
| Messages [`text_editor_20250728`](https://platform.claude.com/docs/en/agents-and-tools/tool-use/text-editor-tool) | A `tool_use` for `str_replace_based_edit_tool` with `view`, `create`, `str_replace` or `insert` | A `tool_result` with `is_error: true` on failure |

Freeform patches travel upstream in one string parameter. A supplied grammar guides the model through the function description. Wingman checks patch boundaries and basic operation fields. The client must validate the full patch, paths and file contents before applying changes. For Messages, the client also applies `max_characters` when returning a view. See the [live comparisons](docs/tool-provider-comparison.md#file-editing).

## Shell tools

The client owns command execution, approval, limits and session state. Wingman supports local execution only. Omit the Responses shell environment or use `{"type":"local"}`. Requests for hosted containers return HTTP 400.

| Client declaration | Client receives | Return the result as |
| --- | --- | --- |
| Responses [`shell`](https://developers.openai.com/api/docs/guides/tools-shell) | `shell_call` with ordered `commands`, `timeout_ms` and `max_output_length`. Unset limits are `null`. | `shell_call_output` with `call_id`, one output per command and the requested `max_output_length` when present |
| Responses `local_shell` | `local_shell_call` with `type: "exec"`, an argument array and environment | `local_shell_call_output` with the item `id` and a string `output` |
| Messages [`bash_20250124`](https://platform.claude.com/docs/en/agents-and-tools/tool-use/bash-tool) | `tool_use` named `bash` with a command or `restart: true` | `tool_result` with `tool_use_id` and `is_error: true` on failure |

The adapter keeps argument arrays distinct from command strings. Shell replay preserves each command's stdout, stderr, exit code or timeout. See the [cross-provider comparisons](docs/tool-provider-comparison.md#shell-commands).

## Computer and custom tools

Choose the declaration for your client API. Any upstream that accepts the resulting functions and schemas can request these actions. Reading screenshots also requires image input. Routing can change models between turns. Keep the original client format, tool names and call IDs when replaying results.

| Client | Declaration | What the client receives and returns |
| --- | --- | --- |
| [Responses](https://developers.openai.com/api/docs/guides/tools-computer-use) | `computer` or `computer_use_preview` | A `computer_call` with ordered `actions`, or one `action` for preview. Reply with a `computer_call_output` containing the screenshot. |
| [Messages](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool) | `computer_20250124` or `computer_20251124` | One action per `tool_use`. The November version supports `enable_zoom: true`. Return a `tool_result` with the screenshot or error text. |
| Messages | `computer_toolset_20260801` | 17 desktop actions. Echo `toolset_name: "computer"` on the result and use `tool_use_id` to pair it with the call. |
| [Messages browser](https://platform.claude.com/docs/en/agents-and-tools/tool-use/browser-use-tool) | `browser_toolset_20260801` | 27 actions by default. Enable `javascript_exec`, `read_console`, `read_network` and `file_upload` individually in `configs`. Echo `toolset_name: "browser"`. Successful tab operations require one `browser_state`. |
| [Gemini generateContent](https://aistudio.google.com/docs/computer-use) | `computerUse` with `ENVIRONMENT_BROWSER`, `ENVIRONMENT_DESKTOP` or `ENVIRONMENT_MOBILE` | 20, 17 or 10 predefined functions respectively. Coordinates run from 0 to 999. Use `excludedPredefinedFunctions` to remove or replace actions. Reply with `functionResponse` and send screenshots in its `parts`. |

The two Messages toolsets can coexist. Declare each by `type` without a `name` or display dimensions. All enabled members within a toolset must share the same `defer_loading` setting. When discovery is enabled the entire group loads at once. Successful `screenshot` and `zoom` results require an image.

Wingman returns each action in your declaration's format. Null fields count as absent. Wingman fills a gap only when its meaning is plain: a click without a button is a left click, a double click without keys holds none and an omitted scroll axis does not move. It never supplies a missing position, so such a call fails the response. A Messages click or scroll may omit `coordinate`. Perform it at the cursor. Responses `computer` declares no display size, so Wingman tells the model the size of the latest screenshot.

**Your client must approve and execute computer actions.** Wingman checks action names and required fields. It preserves existing pending and acknowledged checks on replay. New calls use ordinary functions, so they receive no provider-generated safety checks. An empty `pending_safety_checks` list does not imply approval. Wingman asks for confirmation on every Gemini computer action. It rejects requests for native prompt-injection detection or disabled safety policies.

Responses [custom tools](https://developers.openai.com/api/docs/guides/function-calling) return `custom_tool_call` with raw text in `input`. Reply with `custom_tool_call_output` using the original `call_id`. Wingman wraps the text once in an ordinary function argument when sending history upstream, including text that looks like JSON. If Responses omits the `functions` namespace, Wingman restores it for declared members such as Codex's `functions.exec`. A top-level tool with the same name takes precedence on an unqualified call.

On OpenAI, Azure OpenAI and proxied GPT-5 and GPT-6 models, the function schema requires exactly one string field, `input`. An explicit `{"input":""}` carries empty text. A completed call with `{}` fails validation. Other backends can represent empty input with `{}`. Regex and Lark grammars guide the model through the field description. Clients must still validate the raw text against their grammar.

## Hosted web search and fetch

The client must declare the capability. Wingman passes a `web_search(query)` or `web_fetch(url)` function to the model. When the model calls it, Wingman sends the query or URL to the configured service, returns untrusted evidence as a text tool result with the same call ID, then resumes generation. Each extra round incurs model usage. Discovery and retrieval share a four-call limit per attempt. A call past the limit returns a `max_uses_exceeded` error to the model, which then answers without it. The response reports cumulative generation tokens.

| Client | Request | Response |
| --- | --- | --- |
| [Responses](https://developers.openai.com/api/docs/guides/tools-web-search) | `web_search` or `web_search_preview` | `web_search_call` with a search action. Add `web_search_call.action.sources` to `include` for source URLs. Exact links in the answer receive `url_citation` annotations. |
| [Messages search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool) | `web_search_20250305`, `web_search_20260209` or `web_search_20260318` named `web_search` | `server_tool_use` and `web_search_tool_result` with source titles and URLs or an error. |
| [Messages fetch](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool) | `web_fetch_20250910`, `web_fetch_20260209`, `web_fetch_20260309` or `web_fetch_20260318` named `web_fetch` | `server_tool_use` and `web_fetch_tool_result` with a text document or an error. |
| [Gemini generateContent](https://aistudio.google.com/api-reference/generate-content) | `googleSearch` or `urlContext` | `groundingMetadata` with queries and source links, or `urlContextMetadata` with retrieval status. |

Search uses the default searcher. If only a researcher is configured for search, Wingman sends its report and explicit source links to the model. Domain filters and location hints require a searcher. Fetch requires a scraper. With no search service, Responses ignores an optional search declaration for Codex compatibility. Forced search and unavailable Messages or Gemini tools return HTTP 400.

Fetch accepts public HTTP(S) URLs from user input, client tool results or structured web results. The built-in HTTP scraper checks the connection address and disallows redirects and proxies for model requests. External scraping services control their own DNS and redirect handling. Domain restrictions are checked locally. Messages `url_sources` supports `all` and `none`. Use `max_uses` to cap calls and `max_content_tokens` to limit fetched text by estimated token count.

These operations use the configured services on every backend. Results can differ from provider-hosted browsing. Wingman supplies search results and text documents without native dynamic filtering, encrypted citation tokens or Google search suggestions. Responses supports the search action only and rejects cached-only search. See the [live comparisons](docs/tool-provider-comparison.md#browser-computer-and-retrieval-checks).

## Tool search

Wingman accepts [OpenAI Responses tool search](https://developers.openai.com/api/docs/guides/tools-tool-search) and [Claude Messages tool search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) over HTTP and SSE. Set `defer_loading: true` on the functions or custom tools to discover, including individual members of a Responses namespace. Keep the search tool itself available.

| Client request | What Wingman does |
| --- | --- |
| Responses `{"type":"tool_search"}` | Ranks deferred tools with BM25 and returns a `tool_search_call` and `tool_search_output` with the matched definitions. Hosted items have a null `call_id`. |
| Messages `tool_search_tool_bm25_20251119` | Uses the same ranking and returns `server_tool_use` and `tool_search_tool_result` with tool references. |
| Messages `tool_search_tool_regex_20251119` | Matches a Go regular expression against tool names, descriptions and parameter fields. Patterns are case-sensitive by default, support `(?i)` and are limited to 200 bytes. Invalid patterns produce `invalid_tool_input`. |
| Responses `{"type":"tool_search","execution":"client"}` | Returns the call to the application using its supplied schema. Reply with `tool_search_output` using the same `call_id` and `execution: "client"`. The result can introduce new functions. |
| Messages custom search function | Return `{"type":"tool_reference","tool_name":"lookup"}` inside the ordinary `tool_result.content` array. Declare each referenced function in `tools`. Wingman loads only the referenced deferred schemas. |

**How hosted search runs.** Wingman sends an ordinary function called `search_tools` to the generation model, choosing a different name if necessary. Wingman searches the current request's catalog, exposes up to five matches per search and continues generation. The model can request a smaller `limit`. Each search round costs an additional generation request. Wingman allows four searches per completion attempt, counts generation usage across rounds and respects the remaining output token budget. A search past the limit fails with `too_many_requests`, and the model continues without it. When fewer than 16 output tokens remain, the response ends with `max_tokens` instead of another round.

**Default decider.** For a non-exact BM25 query, Wingman uses the caller's accessible default decision model when available. The decision request includes the query and up to 32 candidate names with descriptions truncated to 256 characters. It can promote one candidate, including a synonym with no token overlap. This can send tool metadata to a different provider and incur a separate decision charge. Exact name matches and regex searches run locally. Both `files.edit` and `files_edit` match an individually deferred `edit` member of the `files` namespace. Without an accessible decider or on a transient decision failure, Wingman uses the lexical ranking. No search-specific configuration is required.

Replay the entire output in order, keep item IDs intact and resend the catalog on each turn. For hosted searches, answer only the application function call. See the [cross-provider results](docs/tool-provider-comparison.md) for replay examples and failure checks.

## Asynchronous tools

Your application runs each tool and returns the result with its original call ID. Keep the full history when continuing a request. A router can switch upstreams between turns without changing the client API. The independent `defer_loading` option controls when the model sees a tool's schema.

| Client API | How to request a later result |
| --- | --- |
| [OpenAI Responses](https://developers.openai.com/api/docs/guides/async-tool-calling) | Set `async: true` on a function or custom tool. Wingman returns the flag on calls and preserves it when replaying through a router. |
| [OpenAI GPT Realtime](https://developers.openai.com/blog/realtime-api) | The session can continue with a function call pending. Omit `async` or set it to `true`. There is no upstream switch to force a function to block. |
| [Gemini Live](https://docs.cloud.google.com/gemini/platform/models/live-api/asynchronous-function-calling) | Set `async` on a Realtime session function. Wingman maps `true` to `NON_BLOCKING` and `false` to `BLOCKING`. Omission uses the model default. |
| [Amazon Nova 2 Sonic](https://docs.aws.amazon.com/nova/latest/nova2-userguide/sonic-async-tools.html) | All functions run asynchronously. Omit `async` or set it to `true`. |
| [Claude Messages](#messages) | Declare the wait tool. Decide whether to keep each call open when you send the first result. |

The [tool adapter](pkg/provider/tools/adapter.go) prepares the history separately for each completion attempt. GPT-6 Astra models can receive native Responses async declarations. On routes requiring an immediate result, Wingman pairs progress and the latest outcome with each original call. This may change the order the model sees updates in and reduce prompt cache reuse. The original history stays intact for retries.

- A Responses client can send another turn while an async call is open. To let the model wait, declare a synchronous function named `wait_for_tasks` with a required `task_handles` array of strings, as in the [OpenAI guide](https://developers.openai.com/api/docs/guides/async-tool-calling). Your application maps each selected handle to the original call. Send the available task results on their original call IDs first, then send the wait status on the wait call ID. Wingman does not add this function automatically.
- A Messages client can declare [`wait_20261101`](#asynchronous-tool-results) and send `status: "running"`. All upstreams receive a regular `wait` function with an optional `timeout_seconds` argument. The application answers each wait and enforces the timeout.

Your application owns the job registry and results between requests. See the [cross-provider comparisons](docs/tool-provider-comparison.md#computer-custom-and-responses-wait-functions).

On the Realtime endpoint, `async` is an optional Wingman extension. Set it in `session.update` before starting the session. When you omit it, the model keeps its default behavior and function call events keep the standard format.

```json
{"type":"session.update","session":{"type":"realtime","tools":[{"type":"function","name":"lookup","async":true,"parameters":{"type":"object"}}]}}
```

Start work on `response.output_item.done` for the function call. Speech can continue before `response.done`. Send one final `function_call_output` with the original `call_id` using `conversation.item.create`. Wingman rejects results for cancelled Gemini calls.

[Gemini Live model support](https://ai.google.dev/gemini-api/docs/live-api/tools#async-function-calling) varies. Gemini 4 Live and 3.8 Live default to non-blocking. 3.8 Live Extended Thinking requires it. Gemini 2.5 Flash Live supports explicit opt-in and 3.1 Flash Live only supports blocking calls.

### Live compatibility checks

Run `task test:async` to make paid requests using synthetic data. Set `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, and `GEMINI_API_KEY` in the environment or `.env`. Nova Sonic skips when the AWS credential chain cannot supply SigV4 credentials.

The HTTP checks run the same Responses and Messages workflows against OpenAI, Claude and Gemini Interactions. They compare Wingman's output with the same upstream generation and verify calls, IDs, progress, waits and final results. The local `TestAsyncToolFailover` test simulates a provider outage during a pending call without contacting live APIs.

The Realtime checks open one session per provider, ask a second question while a tool is pending, then verify the spoken answer uses the result sent with the original call ID.

## Decisions

**Endpoint:** `POST /v1/decisions`

Evaluate shared text or inline images with ordered questions, following the
[OpenAI Decisions format](https://developers.openai.com/api/docs/guides/decisions).
The supported request fields are `model`, `input`, `questions`,
`prompt_cache_key`, and `prompt_cache_options`.
`model` is optional: Wingman selects the first decision model in provider/model
configuration order. Requests fail if none is configured.

| Question type | Required fields | Result |
|---------------|-----------------|--------|
| `predicate` / `binary` | `instructions` | `probability` that the condition is true |
| `choice` | `instructions`, `choices` containing string or boolean `value` and optional `description` | `choice`, `probabilities`, `confidence` |
| `score` | `instructions`, ordered `levels` containing `label` (or integer `value`) and optional `description` | `score`, `probabilities`, `confidence` |

Questions may include an `id` or `name`. Answers preserve question order, `id`,
and `name`; unnamed answers use `name: null`. A question may return `type: refusal` or `type: error`.
`input` accepts a string or messages (`user`, `assistant`, `developer`, `system`)
and tool call/output items with `input_text`, `output_text`, `refusal`, `input_json`,
and `input_image` parts. Question `instructions` also accept a string or an array
of `input_text`, `input_json`, and `input_image` parts. Images require base64 data
URLs or publicly accessible HTTP(S) URLs, with at most 128 images across shared
input and question instructions, and at most 400 questions per request.
`input_json` accepts an object or array of objects; nested keys remain ordinary data.

Prompt caching supports `prompt_cache_key`, `prompt_cache_options` (`mode`: `implicit`
or `explicit`, `ttl`: `30m` or `12h`), and `prompt_cache_breakpoint: {"mode":"explicit"}`
on shared text and image parts. Question instructions cannot contain cache
breakpoints. Usage includes cache reads and writes within the input token total.

Under the `openai` provider, `gpt-6-luna` is a decision model as well as a
completion model. An alias with `type: decider` exposes it for decisions only:

```yaml
providers:
  - type: openai
    token: ${OPENAI_API_KEY}
    models:
      - gpt-6-luna
```

```bash
curl http://localhost:8080/v1/decisions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "gpt-6-luna",
    "input": "The package arrived with a broken screen.",
    "questions": [{
      "type": "predicate",
      "name": "damaged",
      "instructions": "Does the customer report a damaged item?"
    }]
  }'
```

Responses contain `model`, an ordered `answers` array, and `usage`.
The model also works through `/v1/systemone`, mapping `noul` to `predicate` and
serializing structured state and criteria as text. Other completion and embedding
models cannot serve decisions. Access policies check the selected decision model,
including when `model` is omitted.

Under a `gemini` or `google` provider, `gemini-decision-1` serves both decision
endpoints through Google's native [Decisions API](https://aistudio.google.com/docs/decisions-api).
Google's backend rejects conversation history, tool/thought blocks, box questions,
and media in question instructions or criteria.

Run live native and cross-model checks with `go test -v ./test/openai/decisions`.
The native test compares an in-process Wingman server with direct OpenAI.
The cross-model test uses a running Wingman server and defaults to `gpt-6-luna`;
set `TEST_DECISIONS_MODELS` to a comma-separated list of decision models to test
others. `TEST_DECISIONS_NATIVE_MODEL` overrides the native reference model.
To start an isolated server instead, append
`-args -decisions-config /path/to/config.yaml` to the test command.

## Embeddings

**Endpoint:** `POST /v1/embeddings`

| Parameter          | Type         | Description                     |
|--------------------|------------- |---------------------------------|
| `model`            | String       | Model ID                        |
| `input`            | String/Array | Text(s) to embed                |
| `encoding_format`  | String       | Encoding format (float, base64) |
| `dimensions`       | Integer      | Output dimensions               |

## Audio Speech (TTS)

**Endpoint:** `POST /v1/audio/speech`

| Parameter          | Type   | Description          |
|--------------------|--------|----------------------|
| `model`            | String | Model ID             |
| `input`            | String | Text to synthesize   |
| `voice`            | String | Voice ID             |
| `speed`            | Float  | Playback speed       |
| `response_format`  | String | Audio format         |
| `instructions`     | String | Voice instructions   |

Gemini TTS returns WAV by default. Set `response_format` to `pcm` for streaming
raw samples. Other explicit formats return HTTP 400.

Select `lyria-3.5` to generate music from a text prompt. Describe the genre,
instrumentation, tempo, and any vocals in `input`. Lyria ignores `voice`,
`speed`, and `instructions`. The endpoint returns the complete track after
generation. Set `response_format` to `wav` for WAV output or omit it for MP3.

```bash
curl --fail-with-body http://localhost:8080/v1/audio/speech \
  -H "Content-Type: application/json" \
  -d '{"model":"lyria-3.5","input":"A 45-second instrumental jazz trio with brushed drums and a walking bass"}' \
  -o song.mp3
```

## Audio Transcriptions

**Endpoint:** `POST /v1/audio/transcriptions`

| Parameter   | Type   | Description                                      |
|-------------|--------|--------------------------------------------------|
| `model`     | String | Model ID                                         |
| `file`      | File   | Audio file                                       |
| `language`  | String | Audio language                                   |
| `prompt`    | String | Optional text to guide transcription style/vocab |

## Image Generation

**Endpoint:** `POST /v1/images/generations`

| Parameter          | Type   | Description                                            |
|--------------------|--------|-------------------------------------------------------|
| `model`            | String | Model ID                                              |
| `prompt`           | String | Image description                                     |
| `size`             | String | Pixel size (e.g. `1024x1536`) or `auto`               |
| `aspect_ratio`     | String | Aspect ratio (e.g. `1:1`, `16:9`, `1:4`); overrides `size` |
| `quality`          | String | `low`, `medium`, `high`, `xhigh`, `max` (`standard`/`hd` accepted) |
| `resolution`       | String | `512`, `1K`, `2K`, `4K`                                |
| `background`       | String | `transparent` or `opaque`                             |
| `output_format`    | String | `png`, `jpeg`, `webp`, or `svg` on supported models   |
| `response_format`  | String | url or b64_json                                       |

Geometry and quality are provider-neutral: `size`/`aspect_ratio`/`quality`/`resolution` are mapped to each model's supported values (aspect ratios snap to the nearest available, unsupported options are dropped), so the same request works across providers. The extreme ratios `1:4`, `4:1`, `1:8` and `8:1` are native on Nano Banana 2.1 and Gemini 3.1 Flash Image; other models snap to their nearest ratio (GPT Image 2.5 clamps to 1:3 / 3:1).

GPT Image 2.6 Flare and Sunburst and Gemini Nano Banana 3 support SVG generation. OpenAI projects with SVG model selection can set `svg.model` and optionally `svg.reasoning.effort`. Nano Banana 3 also supports `8K` resolution and the extreme aspect ratios listed above.

## Image Edit

**Endpoint:** `POST /v1/images/edits`

| Parameter          | Type   | Description                                            |
|--------------------|--------|-------------------------------------------------------|
| `model`            | String | Model ID                                              |
| `prompt`           | String | Edit instructions                                    |
| `image`            | File   | Image(s) to edit; `image[]` for several              |
| `mask`             | File   | Optional alpha mask: transparent pixels mark where the first image may change |
| `markup`           | File   | Optional transparent PNG with annotations (circles, arrows, notes) drawn over the first image |
| `size`             | String | Pixel size (e.g. `1024x1536`) or `auto`               |
| `aspect_ratio`     | String | Aspect ratio (e.g. `1:1`, `16:9`); overrides `size`   |
| `quality`          | String | `low`, `medium`, `high`, `xhigh`, `max` (`standard`/`hd` accepted) |
| `resolution`       | String | `512`, `1K`, `2K`, `4K`                                |
| `background`       | String | `transparent` or `opaque`                             |
| `output_format`    | String | `png`, `jpeg`, `webp`, or `svg` on supported models   |
| `response_format`  | String | url or b64_json                                       |

`mask` and `markup` must be PNG files matching the first image's dimensions. Only fully transparent mask pixels (alpha = 0) mark editable regions. OpenAI sends masks natively. Google, OpenRouter and xAI emulate masks with a black-and-white reference and prompt instructions. Adherence is best effort. [xAI edits](https://docs.grok.com/developers/model-capabilities/images/multi-image-editing) accept up to five images in total, including generated guide references. Markup is composited onto the first image; when combined with a mask, it is sent as a separate annotated reference so the original stays intact. Native OpenAI markup remains disabled after the endpoint rejected the field on 2026-11-04.

For OpenAI SVG edits, upload a PNG, JPEG, or WebP reference as multipart form data. Projects with SVG model selection can send `svg[model]` and optionally `svg[reasoning][effort]`.

---

# Anthropic Compatible API

The Messages API is available under `/v1`. Set the Anthropic SDK base URL to `http://localhost:4242`. The SDK appends `/v1/messages` and sends the API key in `x-api-key`.

Anthropic-compatible endpoints. See [Anthropic API Reference](https://docs.anthropic.com/en/api/messages) for full documentation.

## Messages

**Endpoint:** `POST /v1/messages`

| Parameter             | Type         | Description                                    |
|-----------------------|--------------|------------------------------------------------|
| `model`               | String       | Model ID                                       |
| `messages`            | Array        | Conversation messages                          |
| `system`              | String/Array | System prompt                                  |
| `max_tokens`          | Integer      | Maximum tokens to generate                     |
| `stream`              | Boolean      | Enable streaming                               |
| `stop_sequences`      | Array        | Stop sequences                                 |
| `tools`               | Array        | Available tools/functions                      |
| `tool_choice`         | Object       | Tool selection (auto, any, tool, none)         |
| `output_format`       | Object       | Structured output with JSON schema             |
| `output_config`       | Object       | Structured output and reasoning effort         |
| `thinking`            | Object       | Thinking configuration (type, budget_tokens)   |
| `speed`               | String       | `standard` maps to `TierDefault`; `fast` maps to `TierPriority`, with best-effort backend support |
| `context_management`  | Object       | Context management with compaction edits       |
| `compaction`          | Object       | `{"type":"summarize"}` requests on-demand Claude compaction |
| `cache_control`       | Object       | Breakpoints on system and message blocks; the prefix is cached by default on Claude backends, GPT-5.6 and later receive them as `prompt_cache_breakpoint`, and `ttl: "1h"` asks for extended retention |

### Asynchronous tool results

To use [Claude-style async tools](https://platform.claude.com/docs/en/agents-and-tools/tool-use/make-tool-calls-async) with any [compatible upstream](#asynchronous-tools), include `{"type":"wait_20261101","name":"wait","max_wait_seconds":60}` alongside your client-defined tools. The optional limit is 1–86400 seconds. Your application enforces it and answers each wait call separately.

Send `{"type":"tool_result","tool_use_id":"job","status":"running","content":"Started"}` in a user message to keep a call open. Keep its declaration, call, and results in subsequent requests. Send the first result immediately after the call. For each ID, send at most one result between assistant turns and stop after the final result. Wingman treats `completed` as ordinary success and `failed` as `is_error: true` with nonempty error text. Omit `is_error` when sending `status`.

If a [custom search](#tool-search) returns `tool_reference` blocks, send them in a single completed result. Claude rejects references in running results and in any result that follows a running result for the same call.

## Count Tokens

**Endpoint:** `POST /v1/messages/count_tokens`

| Parameter   | Type         | Description           |
|-------------|------------- |-----------------------|
| `model`     | String       | Model ID              |
| `messages`  | Array        | Conversation messages |
| `system`    | String/Array | System prompt         |
| `tools`     | Array        | Tool definitions      |

---

# Gemini Compatible API

Gemini-compatible endpoints. See [Gemini API Reference](https://ai.google.dev/api/generate-content) for full documentation.

Set the Google Gen AI SDK base URL to `http://localhost:4242`. The SDK appends its API version and sends the key in `x-goog-api-key`. All listed Gemini methods are available under `/v1beta` and `/v1`.

## Generate Content

**Endpoint:** `POST /v1beta/models/{model}:generateContent`

| Parameter            | Type   | Description                                  |
|----------------------|--------|----------------------------------------------|
| `contents`           | Array  | Conversation contents with parts             |
| `systemInstruction`  | Object | System instruction content                   |
| `tools`              | Array  | Available tools/functions                    |
| `toolConfig`         | Object | Tool configuration (mode: AUTO, ANY, NONE)   |
| `generationConfig`   | Object | Generation parameters                        |
| `safetySettings`     | Array  | Safety filter settings                       |
| `serviceTier`        | String | Best-effort processing tier: `standard`, `flex`, or `priority`; `service_tier` spelling is also accepted |

The tier is a top-level request field for both `generateContent` and `streamGenerateContent`. Native `standard` maps to the shared `TierDefault`; unknown values keep the backend's default. When available, the effective tier is returned as `usageMetadata.serviceTier` and as `X-Gemini-Service-Tier` if known before response headers are sent. See the [Gemini Flex guide](https://ai.google.dev/gemini-api/docs/generate-content/flex-inference).

**Generation Config:**

| Parameter            | Type    | Description                                 |
|----------------------|---------|---------------------------------------------|
| `stopSequences`      | Array   | Stop sequences                              |
| `maxOutputTokens`    | Integer | Maximum tokens to generate                  |
| `candidateCount`     | Integer | Only 1 candidate is supported               |
| `responseModalities` | Array   | Text, image, audio or video on supported Gemini models |
| `responseMimeType`   | String  | Response MIME type                          |
| `responseSchema`     | Object  | JSON schema for structured output           |
| `responseJsonSchema` | Object  | JSON schema (alternative format)            |
| `thinkingConfig`     | Object  | Thinking configuration (level, budget, includeThoughts) |

## Stream Generate Content

**Endpoint:** `POST /v1beta/models/{model}:streamGenerateContent`

Same parameters as Generate Content. Returns Server-Sent Events when `?alt=sse` query parameter is provided, otherwise returns a JSON array.

## Count Tokens

**Endpoint:** `POST /v1beta/models/{model}:countTokens`

| Parameter            | Type   | Description                       |
|----------------------|--------|-----------------------------------|
| `contents`           | Array  | Conversation contents with parts  |
| `systemInstruction`  | Object | System instruction content        |
| `tools`              | Array  | Tool definitions                  |

---

# Utility APIs

## Guard

`POST /v1/guard` previews how a configured guard would classify a single text.
The JSON body takes `text` and an optional `model` containing the **guard ID**.
The endpoint runs the guard without submitting a search, scrape, or research
request. A decision guard masks locally recognized card numbers, US SSNs and
explicitly labelled authentication PINs before sending the remaining text to
its decision model.

With the example `dlp` guard, repeated references to one individual fall within
the default people limit. [Decision guard configuration](README.md#decision-guard-for-data-loss-prevention)

```sh
curl http://localhost:8080/v1/guard --json \
  '{"model":"dlp","text":"Contact Mira Sol at mira.sol@example.org. Mira Sol will follow up."}'
```

When every rule scores below threshold, the response is `{"flagged":false}`.

Adding a second distinct person can trigger the `people` rule.

```sh
curl http://localhost:8080/v1/guard --json \
  '{"model":"dlp","text":"Team contacts: Mira Sol and Ivo Reed."}'
```

The response includes the matching rule and its probability. The score here is illustrative.

```json
{"flagged":true,"categories":[{"name":"people","score":0.99}]}
```

A successful decision-guard response includes only matched rule names and
scores. A locally confirmed identifier format scores `1`. Other scores give
the model's probability that the rule matched. A refusal, missing answer, or
upstream failure returns an error and stops a guarded operation. Omitting
`model` checks all configured guards. With zero configured guards the aggregate
returns `{"flagged":false}`.
An unknown named guard returns an error.

## Extract

Extract text from files or URLs.

**Endpoint:** `POST /v1/extract`

| Parameter   | Type   | Description                             |
|-------------|--------|-----------------------------------------|
| `model`     | String | Model/provider to use                   |
| `file`      | File   | Document to extract text from           |
| `url`       | String | URL to scrape and extract               |
| `schema`    | JSON   | JSON schema for structured extraction   |

**Headers:**

| Header    | Value                | Description                               |
|-----------|----------------------|-------------------------------------------|
| `Accept`  | `application/json`   | Structured output with OCR details        |

For file uploads, send `Accept: application/json` and omit `schema` to get the document's `text` plus available `pages` and `blocks`. Match each block to its page by the one-based `page` number. A `polygon` contains `[x, y]` points measured from the top left in the page's `unit`. To draw a highlight, multiply each x by the displayed width divided by the page width, and each y by the displayed height divided by the page height.

Azure Document Intelligence gives word and selection regions. Docling provides item and table cell regions in points. Mistral OCR provides content regions in pixels. A block can lack a polygon when the provider returns only text, or lack text for a picture or selection mark.

```bash
# From file (text output)
curl -X POST -F "file=@document.pdf" http://localhost:8080/v1/extract

# From URL (text output)
curl -X POST -F "url=https://example.com" http://localhost:8080/v1/extract

# JSON output with OCR details (pages, blocks, polygons)
curl -X POST -H "Accept: application/json" -F "file=@document.pdf" http://localhost:8080/v1/extract

# With JSON schema for structured extraction
curl -X POST -F "file=@document.pdf" -F 'schema={"type":"object","properties":{"name":{"type":"string"}}}' http://localhost:8080/v1/extract
```

## Render

Generate images from text descriptions.

**Endpoint:** `POST /v1/render`

| Parameter       | Type     | Description                                          |
|-----------------|----------|-----------------------------------------------------|
| `model`         | String   | Model/provider to use                               |
| `input`         | String   | Text description to render                          |
| `file`          | File(s)  | Optional reference images                           |
| `mask`          | File     | Optional alpha mask for the first image (see [Image Edit](#image-edit)) |
| `markup`        | File     | Optional annotated overlay for the first image (see [Image Edit](#image-edit)) |
| `size`          | String   | Pixel size (e.g. `1024x1536`) or `auto`             |
| `aspect_ratio`  | String   | Aspect ratio (e.g. `1:1`, `16:9`); overrides `size` |
| `quality`       | String   | `low`, `medium`, `high`, `xhigh`, `max`             |
| `resolution`    | String   | `512`, `1K`, `2K`, `4K`                              |
| `background`    | String   | `transparent` or `opaque`                           |

Returns the raw image bytes. The output format is negotiated via the `Accept` header (`image/png`, `image/jpeg`, `image/webp`, `image/svg+xml`). For OpenAI SVG model selection, use the `svg_model` and `svg_reasoning_effort` form fields. Geometry and quality options are mapped to each model's supported values (see [Image Generation](#image-generation)).

```bash
curl -X POST -F "input=a sunset over mountains" -F "aspect_ratio=16:9" \
  -H "Accept: image/webp" http://localhost:8080/v1/render
```

## Search

Search for information.

**Endpoint:** `POST /v1/search` (alias: `/v1/retrieve`)

| Parameter   | Type    | Description            |
|-------------|---------|------------------------|
| `model`     | String  | Model/provider to use  |
| `query`     | String  | Search query; `input` is also accepted |
| `limit`     | Integer | Maximum results        |
| `text` | Object or Boolean | `{}` or true requests page text; omitted, null or false returns excerpts only |
| `category`  | String  | Provider vertical (e.g. `news`, `publication`); see provider categories |
| `location`  | String  | ISO 3166-1 alpha-2 country code to bias results |
| `domain`    | String  | Repeatable; restrict to a domain, or exclude one with a `!` prefix |
| `since`     | String  | Earliest publication date (RFC 3339 or `YYYY-MM-DD`) |
| `until`     | String  | Latest publication date; `YYYY-MM-DD` includes the whole UTC day, RFC 3339 is an exclusive timestamp bound |

```bash
curl -X POST -H 'Content-Type: application/json' \
  -d '{"query":"your query","category":"news","text":{}}' \
  http://localhost:8080/v1/search
```

JSON, URL-encoded forms and multipart forms are supported. In forms, pass
`text={}` or `text=true`; repeat `domain` for domain filters. JSON uses a
`domain` array. `text` is reserved for retrieval options and is no longer a
query alias. Unsupported text options return HTTP 400.

Search options vary by provider. Unsupported filters return an error rather than
being silently ignored.

| Provider | Categories | Location | Date filters | Result limit |
|----------|------------|----------|--------------|--------------|
| Exa | `company`, `people`, `news`, `publication`, `personal site`, `financial report`; other strings are hints. Legacy `research paper` maps to `publication`. | ISO country code | Supported except with `company` or `people`; only `people` rejects domain exclusions | 1–100 |
| Tavily | `general` (default), `news`, `finance`; legacy `financial report` maps to `finance` | Supported country code, translated to Tavily's country name; `general` only | Strict filtering by estimated publication/update dates; undated results are omitted when bounds are supplied | 0–20 |
| DuckDuckGo | General web search only | Supported country code, translated to a documented region/locale | Not supported by the HTML adapter | Positive integer |
| Custom | Forwarded to the gRPC provider | Forwarded to the gRPC provider | When advertised by the gRPC provider | Positive int32 |

Exa supports up to 1200 included and 1200 excluded domains. Tavily supports up
to 300 included and 150 excluded domains. DuckDuckGo accepts hostnames, searches
each included domain separately, combines the results, and enforces exclusions.
Publication dates may be unavailable; Tavily dates are estimates of publication
or the last update. Exa and Tavily preserve explicit timestamp bounds, with
Tavily applying timestamp filtering after its calendar-date search.

Each result carries a source, title, and a query-relevant `excerpt`
when the provider has evidence available. `text={}` or `text=true` also returns
`text` for successfully retrieved pages. Exa and Tavily retrieve that text in
the search call; other providers use the configured scraper. Failed page
retrieval preserves the result and its excerpt, with `text` omitted.

Provider references: [Exa Search](https://exa.ai/docs/reference/search),
[Tavily Search](https://docs.tavily.com/documentation/api-reference/endpoint/search),
[DuckDuckGo parameters](https://duckduckgo.com/duckduckgo-help-pages/settings/params),
[DuckDuckGo search syntax](https://duckduckgo.com/duckduckgo-help-pages/results/syntax),
and [custom searcher protocol](pkg/searcher/custom/searcher.proto).

## Web retrieval compatibility

Tavily and Exa clients can point their API base URLs at Wingman. These are
compatibility subsets over the same provider-neutral search and scraping
interfaces used by the native endpoints. The client API does not select an
upstream vendor: configure `searchers` and `scrapers` independently.

| Client API | Base URL | Endpoints |
| --- | --- | --- |
| Tavily | `http://localhost:8080/v1/tavily` | `POST /search`, `POST /extract` |
| Exa | `http://localhost:8080/v1/exa` | `POST /search`, `POST /contents` |

All endpoints require a JSON object and `Content-Type: application/json`.
They use Wingman's configured authorizers and model access policies. Clients
send a **Wingman credential**, not an upstream vendor key. Bearer authentication
works for both; Exa's `x-api-key` and Tavily's legacy JSON `api_key` are also
accepted. An explicit Authorization header takes precedence.

Omitting `model` selects the first configured searcher or scraper. A Wingman
extension, `model` in the JSON body or query string, selects a named backend.
For page contents that the searcher cannot retrieve itself, configure a searcher
and scraper under the same name. The SDK examples below use the configured
defaults, so switching backend requires no client changes.

```python
from tavily import TavilyClient
from exa_py import Exa

tavily = TavilyClient(api_key="WINGMAN_KEY",
                     api_base_url="http://localhost:8080/v1/tavily")
results = tavily.search("Go documentation", max_results=3,
                       include_domains=["go.dev"])
pages = tavily.extract(["https://go.dev/doc/"])

exa = Exa(api_key="WINGMAN_KEY", base_url="http://localhost:8080/v1/exa")
results = exa.search("Go documentation", num_results=3,
                    include_domains=["go.dev"])
pages = exa.get_contents(["https://go.dev/doc/"], text={"max_characters": 1000})
```

```typescript
import { tavily } from '@tavily/core'
import Exa from 'exa-js'

const tvly = tavily({ apiKey: 'WINGMAN_KEY', apiBaseURL: 'http://localhost:8080/v1/tavily' })
await tvly.search('Go documentation', { maxResults: 3 })
await tvly.extract(['https://go.dev/doc/'])

const exa = new Exa('WINGMAN_KEY', 'http://localhost:8080/v1/exa')
await exa.search('Go documentation', { numResults: 3 })
await exa.getContents(['https://go.dev/doc/'], { text: { maxCharacters: 1000 } })
```

### Supported retrieval options

| Capability | Tavily JSON | Exa JSON |
| --- | --- | --- |
| Search query | `query` | `query` |
| Result count | `max_results` (0–20; default 10) | `numResults` (1–20; default 10) |
| Domain filters | `include_domains`, `exclude_domains` | `includeDomains`, `excludeDomains` |
| Category | `topic`: `general`, `news`, `finance` | `category` from the selected provider's capabilities |
| Country bias | `country`: Tavily country name or ISO code; general topic only | `userLocation`: ISO country code string |
| Publication bounds | `start_date`, `end_date`: YYYY-MM-DD; end includes that UTC day | `startPublishedDate`, `endPublishedDate`: RFC3339 or YYYY-MM-DD; end is exclusive |
| Recency | `time_range`: day/week/month/year or d/w/m/y; `days` for news | Use publication bounds |
| URL extraction | `urls`: string or array, 1–20 URLs | `urls` or legacy `ids`: string or array, 1–20 URL identifiers |
| Extraction timeout | `timeout`: 1–60 seconds per URL; default 10 | 30 seconds per URL |
| Search excerpts | Always in `content` | `contents.highlights`: true or `{ "maxCharacters": N }` |
| Page text in search | `include_raw_content`: true, `"markdown"`, or `"text"` | `contents.text`: true or `{ "maxCharacters": N }` |
| Extracted text limit | Unavailable | `text`: true or `{ "maxCharacters": N }` |

Domain filters allow up to 300 included and 150 excluded hostnames. Date and
category filters require support from the selected backend; `finance` and
`financial report` are translated between Tavily and Exa. Recency windows use
1, 7, 30, or 365 days and intersect with explicit publication bounds.

Search and extraction use the backend's configured retrieval strategy.
The compatibility request schemas contain only implemented fields. All other
fields are ignored, including unknown nested content options, so new vendor
parameters do not break existing clients. For example, `livecrawlTimeout`,
`search_depth`, `extract_depth`, and future SDK fields do not cause HTTP 400.
Ignored fields are not forwarded to the backend.

The current [Exa Search](https://exa.ai/docs/reference/search),
[Exa Contents](https://exa.ai/docs/reference/get-contents),
[Tavily Search](https://docs.tavily.com/documentation/api-reference/endpoint/search),
and [Tavily Extract](https://docs.tavily.com/documentation/api-reference/endpoint/extract)
references distinguish several kinds of options:

| Field role | Examples | Compatibility behavior |
| --- | --- | --- |
| Implemented inputs and retrieval controls | Query/URLs, result count, domains, category, location, publication bounds, text/highlights selectors, `maxCharacters`; Tavily extraction `timeout` | Applied and validated. |
| Retrieval tuning | Exa `livecrawlTimeout`, retrieval-only `type` modes, `useAutoprompt`, verbosity/highlight sizing; Tavily depth/chunk settings and language preference | Ignored; backend configuration applies. |
| Additional behavior or output | Exa deep search, answers/summaries, images, streaming, structured output, freshness/snapshots, subpages, strict language or moderation controls | Ignored; the response contains only Wingman's supported retrieval fields. |
| Optional metadata or future fields | User attribution, usage, favicons, newly introduced parameters | Ignored. |

Checked against Exa 3.0 on 2026-10-20. The SDK probes use version 2.30.0 of both official Exa clients.
The portable endpoint retains its 20-result and 300/150-hostname limits;
the Exa provider itself supports 100 results and 1200 included/excluded domains.
Exa's domain paths, location objects, `objective`, synthesized
output and streaming are outside this subset. `type: "lite"` and
`contents.highlights.dynamic` are accepted as tuning hints; configured backend
behavior applies, including Dynamic Highlights when using the Exa provider.

This is best-effort compatibility: accepting an unsupported field does not
implement its behavior. Extracted content is the backend's normalized text,
which may contain Markdown. Tavily `include_raw_content: true`, `"markdown"`,
and `"text"` all request that same text; format hints do not trigger conversion.
Malformed JSON and invalid supported fields still return HTTP 400. Unknown
endpoints return HTTP 404. The native `/v1/search` schema remains strict.

Tavily returns `query`, `answer: null`, `images: []`, `results`, `response_time`,
and `request_id`; each result includes `url`, `title`, `content`, and
`raw_content` (null unless page text is requested and available).
`score` is included only when the backend supplies it.
Exa returns `requestId`, `results`, and optional retrieval `statuses` and
`searchTime`. Exa results omit scores. Result IDs are URLs and can be passed
to `/contents`. Full-text searches reuse complete text returned by the searcher;
only sources for which full-text retrieval was not attempted use the configured
scraper. Unavailable search text is reported as a partial failure, without an
automatic fresh crawl. Use `/contents` to explicitly retry a page fetch.
No synthetic relevance scores or vendor credit charges are returned.

Extraction runs at most four fetches concurrently and preserves input order
within its results and failures. A page failure does not fail the whole batch:
Tavily returns `failed_results`; Exa returns one `statuses` entry per URL.
Provider errors use HTTP 502, validation errors use HTTP 400, and access-denied
providers use HTTP 404. Errors follow the selected API's JSON envelope.

### Shared result contract

The current [Exa OpenAPI specification](https://exa.ai/docs/exa-spec.yaml) and
the embedded OpenAPI schemas for [Tavily Search](https://docs.tavily.com/documentation/api-reference/endpoint/search)
and [Tavily Extract](https://docs.tavily.com/documentation/api-reference/endpoint/extract)
separate evidence retrieval from generated answers. The common searcher
interface always returns excerpts and has one optional full-text switch:

```go
type SearchOptions struct {
    // Existing count, category, location, domain and date filters omitted.
    Text *TextOptions
}

// nil Text means excerpts only; &TextOptions{} also requests page text.
type TextOptions struct{}
```

| Requested evidence | Exa mapping | Tavily mapping | Separate fetch |
| --- | --- | --- | --- |
| Query excerpts (always) | `contents.highlights` | `results[].content` | Never |
| Optional page text | `contents.text` | `include_raw_content` | Only when the search backend has no integrated text retrieval |
| Known URL content | `/contents` | `/extract` | Call the configured scraper directly |

There is no excerpt selector or character budget in the shared interface.
Providers use their normal excerpt size. Exa SDK `maxCharacters` is retained
as an optional compatibility response limit (1–1,000,000 Unicode characters),
including for highlights; it does not alter the shared provider request.
`Capabilities.Content` distinguishes integrated page retrieval from a
searcher-plus-scraper fallback. An unavailable page
must retain its retrieval failure rather than silently substituting a snippet
for full text or initiating an unrequested fresh crawl.

Exa SDK 2.30.0 defaults `search()` to requesting text, even though its HTTP
content controls are optional. The official SDK probes explicitly request
both text and dynamic highlights through each backend.
Absent or empty search `contents` does not request text in Wingman. The
`/contents` extraction subset defaults to text retrieval when no text selector
is supplied.
The Exa provider defaults to `auto` and always requests Dynamic Highlights
(`contents.highlights.dynamic: true`). It sends the
`Exa-Beta: dynamic-highlights-2026-08-28` header still required by the published
[Highlights documentation](https://exa.ai/docs/search/highlights) and OpenAPI
schema, although the [Exa 3.0 announcement](https://exa.ai/blog/exa-3) describes
general availability. No separate Wingman configuration switch is needed.
Dynamic selection can leave a redundant result without an excerpt; Wingman
preserves that decision instead of filling it with locally selected text.
`vars.mode: lite` selects cached-only retrieval with lower cost and latency;
legacy `fast` and `instant` modes remain supported. Deep/synthesis modes belong
to research rather than this search provider.

Page text is added only when `SearchOptions.Text` is non-nil. Shared result fields
are `Excerpt` for query evidence and `Text` for page text. Compatibility endpoints expose excerpts only
in the fields requested by their SDK dialect. Custom gRPC services can advertise
`content` and handle the optional `text` options message; older services continue to return
excerpts, with optional text composed through the configured scraper.

Freshness belongs to content retrieval options, separately from output shape.
Exa supports cache preference, a maximum cached age, forced fresh retrieval,
and cached-only retrieval. Tavily's published Search/Extract schemas do not
expose equivalent cache-policy fields, so those controls require explicit
capabilities or a cache in Wingman before they can be advertised as portable.
Similarly, search speed/quality presets belong to provider configuration or a
separate common search profile; provider-specific depth names are not identical
algorithms. Generated answers, summaries, and structured synthesis belong to
research/completion interfaces, with structured citation support.

### Additional API assessment

The current [Exa API reference](https://exa.ai/docs/reference/answer) includes
`/answer`, which combines search, LLM synthesis, and structured source citations.
It is a useful next addition once Wingman's research interface carries citation
data alongside report text; mapping report text alone would lose that contract.
The [Tavily API](https://docs.tavily.com/documentation/api-reference/endpoint/research)
also includes asynchronous research, crawl, and map operations. These require
task lifecycle or site traversal capabilities that the current provider-neutral
interfaces do not expose, so they are outside this retrieval subset.

### Verification

The dedicated `server/tavily` and `server/exa` tests cover authentication,
access policies, filter translation, partial failures, Unicode limits, and
ignored vendor/future fields alongside validation of supported inputs. Live
tests load the nearest `.env` and require both `TAVILY_API_KEY` and `EXA_API_KEY`.
They compare portable response fields
against the native APIs and exercise both API dialects over both hosted backends,
plus extraction through the built-in HTTP fetcher.

```shell
# Live HTTP contracts against both vendors
WEB_LIVE_TEST=1 go test -v ./server/tavily ./server/exa -run TestLiveHTTP

# Official JavaScript and Python SDKs, over both hosted backends
npm ci --prefix test/webtest/sdk
uv venv /tmp/wingman-web-sdk-venv
uv pip install --python /tmp/wingman-web-sdk-venv/bin/python -r test/webtest/sdk/requirements.txt
WEB_LIVE_TEST=1 WEB_SDK_TEST=1 WEB_TEST_PYTHON=/tmp/wingman-web-sdk-venv/bin/python \
  go test -v ./server/tavily ./server/exa -run TestLiveSDK
```

## Research

Deep research on a topic.

**Endpoint:** `POST /v1/research`

| Parameter      | Type   | Description              |
|----------------|--------|--------------------------|
| `model`        | String | Model/provider to use    |
| `instructions` | String | Research topic/question  |

```bash
curl -X POST -F "input=explain quantum computing" http://localhost:8080/v1/research
```

## Rerank

Rerank texts by relevance to a query.

**Endpoint:** `POST /v1/rerank`

| Parameter   | Type    | Description                 |
|-------------|---------|-----------------------------|
| `model`     | String  | Model/provider to use       |
| `query`     | String  | Search query                |
| `texts`     | Array   | List of texts to rerank     |
| `limit`     | Integer | Maximum results to return   |

```bash
curl -X POST -H "Content-Type: application/json" \
  -d '{"query":"search term","texts":["text1","text2"],"limit":5}' \
  http://localhost:8080/v1/rerank
```

## System One

**Endpoint:** `POST /v1/systemone`

Evaluate application state with typed questions using a configured decision
model. Requests and responses follow the [TypeSafe System One format](https://docs.typesafe.ai/api/system-one).

| Parameter | Type | Description |
|-----------|------|-------------|
| `model` | String | Optional decision model ID or alias; defaults to the first decision model in configuration order |
| `state` | Object, string, array, or null | Required state to evaluate |
| `questions` | Object | Required, nonempty map of question IDs to questions |

Each question has a `type`, optional `instructions`, and `criteria` as required
for its type. Instructions and criterion descriptions may be text, structured
JSON, or null. Supply images in an optional `assets` map, keyed by placeholders
used in `state`, instructions, or criteria. Each asset has `type: "image"`,
`format: "png"`, `"jpg"`, or `"jpeg"`, and `data_base64`. The TypeSafe provider
sets `TypeSafe-Danger-Zone-Images: true` when sending images or box questions.
Multipart requests contain the JSON as the first part named `request` and images
as additional named parts; assets reference these with `part` instead of
`data_base64`. Every image part must be used by exactly one asset.

| Type | Criteria / Options | Answer |
|------|--------------------|--------|
| `noul` (yes/no) | Optional object with `true` and/or `false` descriptions | `noul`: probability of yes |
| `choice` | Object of 1–255 named options with descriptions | `choice`: selected option; `probabilities`, `confidence` |
| `score` | Array of 1–10 ordered level descriptions | `score`: weighted level index; `legend`, `probabilities`, `confidence` |
| `box` | Locate an object in the supplied image asset | `box`: `{top, bottom, left, right}` as fractions from 0 to 1; `confidence`: number or null |

Each answer also includes its `type`.

```bash
curl http://localhost:8080/v1/systemone \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "your-model",
    "state": {"ticket": "I was charged twice. Please refund the extra charge."},
    "questions": {
      "refund": {"type": "noul", "instructions": "Is the customer requesting a refund?"},
      "team": {"type": "choice", "instructions": "Which team should handle this?",
        "criteria": {"billing": "Payments and refunds", "technical": "Product faults"}},
      "urgency": {"type": "score", "instructions": "How urgent is the request?",
        "criteria": ["Routine", "Time-sensitive", "Immediate action required"]}
    }
  }'
```

The response includes `model`, `answers` keyed by question ID, and `usage`
(`input_tokens` and `output_tokens`); `id` is included when available. Choice
selects the highest probability, using alphabetical order for ties. Score is a
zero-based, probability-weighted index: three levels yield a value from 0 to 2,
including fractions. `legend` retains the input level descriptions.

`typesafe` providers preserve the upstream answers and usage. Configure the
complete upstream evaluation URL to use TypeSafe, OpenRouter, or a local System
One server; see [TypeSafe configuration](README.md#typesafe--system-one).
An omitted `model` uses the same selection and alias access policy as
`/v1/decisions`; requests fail when no decision model is configured.

## Segment

Split text into segments/chunks.

**Endpoint:** `POST /v1/segment`

| Parameter          | Type    | Description                   |
|--------------------|---------|-------------------------------|
| `text`             | String  | Text to segment               |
| `file`             | File    | File to extract and segment   |
| `url`              | String  | URL to scrape and segment     |
| `segment_length`   | Integer | Target segment length         |
| `segment_overlap`  | Integer | Overlap between segments      |
| `model`            | String  | Model/provider to use         |

```bash
curl -X POST -F "input=long text here" -F "segment_length=500" http://localhost:8080/v1/segment
```

## Summarize

Summarize text content.

**Endpoint:** `POST /v1/summarize`

| Parameter   | Type   | Description                     |
|-------------|--------|---------------------------------|
| `model`     | String | Model/provider to use           |
| `input`     | String | Text to summarize               |
| `file`      | File   | File to extract and summarize   |
| `url`       | String | URL to scrape and summarize     |

```bash
curl -X POST -F "input=long article text" http://localhost:8080/v1/summarize
```

## Translate

Translate text or files to another language.

**Endpoint:** `POST /v1/translate`

| Parameter   | Type   | Description            |
|-------------|--------|------------------------|
| `model`     | String | Model/provider to use  |
| `input`     | String | Text to translate      |
| `file`      | File   | File to translate      |
| `language`  | String | Target language        |

```bash
curl -X POST -F "input=Hello world" -F "language=de" http://localhost:8080/v1/translate
```

## Transcribe

Transcribe audio files to text.

**Endpoint:** `POST /v1/transcribe`

| Parameter      | Type   | Description                                      |
|----------------|--------|--------------------------------------------------|
| `model`        | String | Model/provider to use                            |
| `file`         | File   | Audio file to transcribe                         |
| `language`     | String | Audio language (optional)                        |
| `instructions` | String | Optional text to guide transcription style/vocab |

```bash
curl -X POST -F "file=@audio.mp3" http://localhost:8080/v1/transcribe
```

## MCP Proxy

Proxy requests to configured MCP (Model Context Protocol) servers.

**Endpoint:** `POST /v1/mcp/{id}`, `POST /v1/mcp/{id}/*`

Forwards requests to the MCP server identified by `{id}`.

Built-in MCP servers also use this endpoint. The local configuration combines `web_search`, `web_fetch`, and `web_research` at `/v1/mcp/internet`. Search returns ranked sources and excerpts, fetch reads a source URL, and research accepts `{"instructions":"..."}` and returns a cited report as text.

To request progress, include `_meta.progressToken` (a string or integer) in the `tools/call` parameters. The response stream includes `notifications/progress` with the same token, an increasing `progress` counter, and a human-readable `message`. `total` is omitted because the research workflow is open-ended. No progress notifications are sent without a valid token, or after the tool returns or is cancelled. See the research MCP example in [README.md](README.md).
