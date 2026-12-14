# Cross-provider tool calling results

Live checks on 14 December 2026 used synthetic data, real provider SDKs and an in-process Wingman HTTP server. The async tests used `gpt-6.3-astra`, `claude-sonnet-5-5` and `gemini-4-carbon`. The hosted discovery matrix used `gemini-4-hydrogen` for Google.

## What crossed the provider boundary

For each client API, the [switch test](../test/protocol/async_switch_live_test.go) took the output seen by the client and replayed it to all three destinations. Each destination got separate success and failure branches from the same history. The provider attached to a single HTTP request did not change mid-stream.

- **[Responses](https://developers.openai.com/api/docs/guides/async-tool-calling)** issued an async `lookup`. While the original call was open, the destination answered an independent question with `BLUE`. The client then returned a result on the original ID. A failed lookup was represented by a failure description in the function output.
- **[Messages](https://platform.claude.com/docs/en/agents-and-tools/tool-use/make-tool-calls-async)** started with a synthetic running lookup. Each source issued a real `wait` call. The client answered the wait and delivered a late `completed` or `failed` result on the original lookup ID. Claude received separate running and final results. The other two providers received a combined result and a regular wait function.
- **All 18 routes** delivered `SAPPHIRE` on success and `AMBER` on failure without repeating the tool call. Both branches are successful API exchanges. A tool failure is distinct from an API rejection.

### Per-route observations

The 51 generation comparisons comprise six launches, nine independent replies and 36 outcomes. The initial request was shared across its three destinations. Each cell lists **input / output / cached input / reasoning** token counts from one run. The gateway matched the native generation for each row. Zero in the last position can also mean the provider supplied no separate reasoning count. Token counts can change with cache state and sampling.

| Client | Source → destination | Launch or wait | Pending | Completed | Failed |
| --- | --- | --- | --- | --- | --- |
| Responses | OpenAI → OpenAI | 54/13/0/0 | 114/5/0/0 | 121/8/0/0 | 119/6/0/0 |
| Responses | OpenAI → Claude | 54/13/0/0 | 481/6/0/0 | 494/10/0/0 | 490/6/0/0 |
| Responses | OpenAI → Gemini | 54/13/0/0 | 168/2/0/0 | 182/4/0/0 | 181/3/0/0 |
| Responses | Claude → OpenAI | 381/26/0/0 | 114/5/0/0 | 121/8/0/0 | 119/6/0/0 |
| Responses | Claude → Claude | 381/26/0/0 | 481/6/0/0 | 494/10/0/0 | 490/6/0/0 |
| Responses | Claude → Gemini | 381/26/0/0 | 587/2/0/0 | 182/4/0/0 | 181/3/0/0 |
| Responses | Gemini → OpenAI | 87/11/0/0 | 114/5/0/0 | 121/8/0/0 | 119/6/0/0 |
| Responses | Gemini → Claude | 87/11/0/0 | 481/6/0/0 | 494/10/0/0 | 490/6/0/0 |
| Responses | Gemini → Gemini | 87/11/0/0 | 172/2/0/0 | 186/4/0/0 | 185/3/0/0 |
| Messages | OpenAI → OpenAI | 178/13/0/0 | — | 189/8/0/0 | 186/6/0/0 |
| Messages | OpenAI → Claude | 178/13/0/0 | — | 858/10/0/0 | 854/6/0/0 |
| Messages | OpenAI → Gemini | 178/13/0/0 | — | 252/4/0/0 | 256/3/0/0 |
| Messages | Claude → OpenAI | 680/25/0/0 | — | 189/8/0/0 | 186/6/0/0 |
| Messages | Claude → Claude | 680/25/0/0 | — | 858/10/856/0 | 854/6/852/0 |
| Messages | Claude → Gemini | 680/25/0/0 | — | 252/4/0/0 | 256/3/0/0 |
| Messages | Gemini → OpenAI | 236/11/0/0 | — | 189/25/0/15 | 186/6/0/0 |
| Messages | Gemini → Claude | 236/11/0/0 | — | 858/10/856/0 | 854/6/852/0 |
| Messages | Gemini → Gemini | 236/11/0/0 | — | 252/4/0/0 | 256/3/0/0 |

One pending Responses turn from Claude to Gemini used 587 input tokens in the final run and 168 in the first run. The gateway matched the raw Gemini usage in both. The tests do not establish why the upstream count changed.

The harness captured each upstream response before the SDK decoded it. It checked the terminal state, exact generated text, tool names and arguments, input and output usage, cache reads and available reasoning usage against Wingman. It also checked call IDs and result counts on replay. The Responses stream test compared the completed call item with the final snapshot. The Messages stream test reconstructed blocks from ordered events. The capture buffers upstream bytes, so these results do not measure time to first token.

## Hosted discovery and lost reasoning

The [hosted search test](../test/anthropic/features/tool_search_crossprovider_test.go) covered nine provider pairs for each of Messages and namespaced Responses over SSE. Each source had to search, load tools and call `lookup_project`. Each replay had to return `READY-7` without another function call. This checks behavior through the client APIs. The search algorithms can differ among [OpenAI](https://developers.openai.com/api/docs/guides/tools-tool-search), [Claude](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) and [Gemini](https://aistudio.google.com/docs/tool-retrieval).

The [dropped-reasoning regression](../test/protocol/search_replay_live_test.go) used Gemini Carbon to generate a signed search and a function call. It removed the reasoning item from each client transcript and retained both search items. Both transcripts replayed to all three providers and returned `AZURE`. On the Gemini route the request kept the two signed search steps and placed a separate thought placeholder before the function call. Reposting that native request directly with only the placeholder removed caused HTTP 400 for a missing thought signature in both cases. Keeping all reasoning in ordinary replay tests had hidden this failure.

## API rejections

Each malformed schema was sent through both client APIs with streaming on and off. All 12 gateway responses were HTTP 400 JSON before the client stream began.

| Native upstream | Observed rejection | What Wingman returned |
| --- | --- | --- |
| OpenAI | HTTP 200 with an initial SSE error, code `invalid_function_parameters`, parameter `tools[0].parameters` | Responses preserved the inner error object, including the parameter that was previously lost. Messages returned the native message inside a Claude error. |
| Claude | HTTP 400, `invalid_request_error` referring to `tools.0.custom.input_schema` | Messages preserved the error body and request ID header. Responses kept the message and returned `invalid_request_error`. |
| Gemini Interactions | HTTP 400, `invalid_request` for an unknown type on `properties.bad` | Both client APIs returned `invalid_request_error` and preserved the native message. |

The [client validation test](../test/protocol/async_validation_test.go) separately sent 11 malformed requests directly to their originating APIs. It replayed each against three Wingman routes with and without streaming, using instrumented local transports that detect any upstream dispatch. All 66 local checks rejected the input with HTTP 400 and `invalid_request_error` before dispatch.

- **Responses** covered a non-boolean async flag, an output missing both ID and name, and an invalid search execution mode. The missing identity used to pass through the gateway. A separate local test checks that a named output is forwarded without guessing a pending ID.
- **Messages** covered a missing wait declaration, invalid wait limit, a running wait call, conflicting status and error fields, duplicate progress, output after completion, and references in running and late results. These cases follow the [Claude async error guide](https://platform.claude.com/docs/en/agents-and-tools/tool-use/async-tool-errors).

Local validation compares the status and error category. The following diagnostic differences remained in the final run.

| Invalid client input | Direct provider | Wingman on all three routes |
| --- | --- | --- |
| Array in `async` | OpenAI returned `invalid_type` with `tools[0].async` | The decoder reported `/tools/0/async` in the message and omitted separate code and parameter fields. |
| Output without ID or name | OpenAI identified `input` with no specific code | Same message and parameter, with the generic `invalid_value` code. |
| Unsupported search execution mode | OpenAI returned `invalid_value` with `tools[0].execution` | Same code and parameter, shorter message. |
| Invalid wait, progress, late result or reference | Claude identified the offending declaration or message block | Wingman reported the rule and, where available, the call ID. The messages and request IDs differ. |

The upstream schema checks compare the full native error object for matching APIs and the expected translated fields for other APIs.

## Reproducing the checks

- `task test:tools:cross` runs the paid switch, rejection, dropped-reasoning and hosted discovery checks. It reads `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` and `GEMINI_API_KEY` from the environment or `.env`.
- `task test:async` covers the separate HTTP and realtime suites. The review exercised all six HTTP routes and two realtime sessions, OpenAI GPT Realtime 2.1 and Gemini 4 Live. Both sessions answered while a function was pending and later used its result. These are behavior checks within one session per provider. They do not cover [Gemini Live scheduling policies](https://docs.cloud.google.com/gemini/platform/models/live-api/asynchronous-function-calling) or a provider change inside a live session.
- `go test -skip 'Live|Integration' ./pkg/provider/... ./server/... ./test/protocol ./pkg/agent/react` runs the offline regression suites, including the malformed-history checks.
