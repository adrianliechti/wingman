# Cross-provider tool calling results

Live checks on 14 December 2026 used synthetic data, real provider SDKs and an in-process Wingman HTTP server. The async tests used `gpt-6.3-astra`, `claude-sonnet-5-5` and `gemini-4-carbon`. The local discovery matrix used `gemini-4-hydrogen` for Google.

## What crossed the provider boundary

For each client API, the [switch test](../test/protocol/async_switch_live_test.go) took the output seen by the client and replayed it to all three destinations. Each destination got separate success and failure branches from the same history. The provider attached to a single HTTP request did not change mid-stream.

- **[Responses](https://developers.openai.com/api/docs/guides/async-tool-calling)** issued an async `lookup`. While the original call was open, the destination answered an independent question with `BLUE`. The client then returned a result on the original ID. A failed lookup was represented by a failure description in the function output.
- **[Messages](https://platform.claude.com/docs/en/agents-and-tools/tool-use/make-tool-calls-async)** started with a synthetic running lookup. Each source issued a real `wait` call. The client answered the wait and delivered a late `completed` or `failed` result on the original lookup ID. All three providers received one combined lookup result and a regular wait function.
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
| Messages | OpenAI → Claude | 178/13/0/0 | — | 623/10/0/0 | 625/6/0/0 |
| Messages | OpenAI → Gemini | 178/13/0/0 | — | 252/4/0/0 | 256/3/0/0 |
| Messages | Claude → OpenAI | 605/25/0/0 | — | 189/8/0/0 | 186/6/0/0 |
| Messages | Claude → Claude | 605/25/0/0 | — | 623/10/621/0 | 625/6/623/0 |
| Messages | Claude → Gemini | 605/25/0/0 | — | 252/4/0/0 | 256/3/0/0 |
| Messages | Gemini → OpenAI | 236/11/0/0 | — | 189/8/0/0 | 186/6/0/0 |
| Messages | Gemini → Claude | 236/11/0/0 | — | 623/10/621/0 | 625/6/623/0 |
| Messages | Gemini → Gemini | 236/11/0/0 | — | 252/4/0/0 | 256/3/0/0 |

One pending Responses turn from Claude to Gemini used 587 input tokens in the final run and 168 in the first run. The gateway matched the raw Gemini usage in both. The tests do not establish why the upstream count changed.

The harness captured each upstream response before the SDK decoded it. It checked the terminal state, exact generated text, tool names and arguments, input and output usage, cache reads and available reasoning usage against Wingman. It also checked call IDs and result counts on replay. The Responses stream test compared the completed call item with the final snapshot. The Messages stream test reconstructed blocks from ordered events. The capture buffers upstream bytes, so these results do not measure time to first token.

## Browser, computer and retrieval checks

On 14 December 2026 the [client tool checks](../test/protocol/client_tools_live_test.go) and [toolset checks](../test/protocol/toolsets_live_test.go) compared Wingman against captured responses from `gpt-6.3-astra`, `claude-sonnet-5-5` and `gemini-4-carbon`. Each format used three initial screenshot calls. Each call was replayed through every destination with a synthetic success and failure. That gives nine source/destination pairs and 21 generations per format.

| Client declarations | Initial calls | Success replays | Failure replays |
| --- | ---: | ---: | ---: |
| Responses `computer` and `computer_use_preview` | 6 | 18 | 18 |
| Messages `computer_20250124` and `computer_20251124` | 6 | 18 | 18 |
| Messages `computer_toolset_20260801` and `browser_toolset_20260801` | 6 | 18 | 18 |
| Gemini `computerUse` browser, desktop and mobile | 9 | 27 | 27 |
| **Total** | **27** | **81** | **81** |

All 189 generation comparisons passed after fixing a namespace conflict. OpenAI initially returned HTTP 400 for `computer.screenshot` in the reserved `computer` namespace. Wingman now uses `wingman_computer` and `wingman_browser` upstream and restores the original names on both streamed and complete calls. The toolset replay tests deliberately omit reasoning when changing models. The tests compare IDs, arguments, screenshots, receipts and usage. They exercise ordinary functions with synthetic PNG data. No real desktop or browser session ran. Catalog tests check individual declarations and validation boundaries locally.

### Web retrieval through ordinary functions

The [web checks](../test/protocol/web_live_test.go) used a deterministic local service so the model could only learn the receipt from the tool result. Each of the 30 cases made two live generation calls. The first requested an ordinary function. The second received either the evidence or a sanitized error. All 30 gateway responses matched the final upstream text and the sum of both rounds' input and output counts. Each cell shows **success · service failure**, measured in input/output tokens in that run.

| Client | OpenAI | Claude | Gemini |
| --- | --- | --- | --- |
| Responses search | 277/28 · 256/26 | 1072/62 · 1046/58 | 371/24 · 356/23 |
| Messages search | 277/49 · 256/26 | 1072/62 · 1046/58 | 371/24 · 356/23 |
| Messages fetch | 323/39 · 282/29 | 1139/67 · 1087/63 | 454/48 · 394/28 |
| Gemini search | 277/28 · 256/26 | 1072/62 · 1046/58 | 371/24 · 356/23 |
| Gemini URL context | 323/50 · 282/29 | 1139/67 · 1087/63 | 435/29 · 394/28 |

The Claude adapter rejected forced Responses search with HTTP 400 for Sonnet 5.5. The tests assert that rejection before exercising automatic selection. [Offline HTTP and SSE checks](../server/anthropic/web_e2e_test.go) cover 36 combinations of client, backend, streaming and search outcome. They also check that search sources can authorize a follow-up fetch and that a private service error never appears in the second model request. The suite measures protocol translation and generation usage. Search ranking, native browsing, external scraper behavior and separate researcher charges are outside this comparison.

### Installed CLI checks

The 14 December run used Claude Code `2.1.346` and Codex CLI `0.177.4` with isolated configurations and the Wingman handlers from this branch. The models were `gpt-6.3-astra`, `claude-sonnet-5-5` and `gemini-4-carbon`. Search used a local fixture. The model had to return a receipt found in the result or report a failed lookup.

| CLI workflow through Wingman | OpenAI | Claude | Gemini |
| --- | --- | --- | --- |
| Claude Code read/edit and image read | Passed | Passed | Passed |
| Claude Code WebSearch, success and failure | Passed | Passed | Passed |
| Claude Code WebFetch on `example.com` | Passed | Passed | Passed |
| Codex hosted search, success | Passed | Passed | Passed |
| Codex hosted search, failure | Unverified | Passed | Passed |
| Codex read/patch, parallel shell scenario and view_image | Unverified | Passed | Passed |

Claude Code omitted the web tools in `--bare` mode. With `--restricted` and explicitly selected web tools, `WebSearch` issued a nested `web_search_20250305` request. `WebFetch` ran on the client and sent the page for processing, so it did not exercise Wingman's hosted fetch. The direct Anthropic edit and image checks passed. The direct OpenAI reference rejected Codex usage with `codex_byok_restricted_by_api_credit_promo`. No direct Codex parity claim is possible for this run.

Neither isolated CLI advertised native computer or browser declarations. Chrome integration, plugins and live UI control were outside these checks. The screenshot comparisons above used API clients.

Run `go test -count=1 ./test/claudecode ./test/codex -run 'OfflineWebSearch'` to repeat the success and failure exchanges with both installed CLIs, local Wingman handlers, a scripted model and a local searcher.

On 17 December, the [Codex code mode check](../test/codex/code_mode_test.go) used the installed CLI's model catalog and an in-process Wingman gateway with `gpt-6.3-astra` at `xhigh`. In two Responses requests and one `functions.exec` call, Codex read a temporary README and included its random project ID in the answer. This live check covered a single read. The separate [project repair test](../test/codex/project_test.go) used a scripted backend for the two-file patch.

## Computer, custom and Responses wait functions

The [computer and custom checks](../test/protocol/client_tools_live_test.go) and [Responses wait checks](../test/protocol/async_switch_live_test.go) covered 84 additional generations. Each source issued one call per tool. We replayed each call with a success and a failure to all three destinations, including the source itself. The reference is the raw response from the same ordinary function request, before Wingman converted it for the client. These checks do not measure model quality against an independent native tool generation.

The initial call column shows input/output tokens. Each destination column shows **success · failure**, both in input/output tokens.

| Client tool | Source | Initial call | OpenAI | Claude | Gemini |
| --- | --- | --- | --- | --- | --- |
| Responses `wait_for_tasks` | OpenAI | 135/24 | 183/8 · 181/6 | 724/10 · 720/6 | 263/4 · 262/3 |
| Responses `wait_for_tasks` | Claude | 618/112 | 183/8 · 181/6 | 724/10 · 720/6 | 263/4 · 262/3 |
| Responses `wait_for_tasks` | Gemini | 233/25 | 183/8 · 181/6 | 724/10 · 720/6 | 263/4 · 262/3 |
| Responses computer | OpenAI | 266/23 | 303/8 · 306/6 | 958/10 · 974/6 | 1558/4 · 1564/23 |
| Responses computer | Claude | 879/59 | 303/8 · 306/6 | 958/10 · 974/6 | 1558/4 · 1564/27 |
| Responses computer | Gemini | 429/20 | 303/8 · 306/6 | 958/10 · 974/6 | 1558/4 · 1564/24 |
| Messages computer | OpenAI | 461/19 | 494/8 · 498/6 | 1181/10 · 1180/6 | 1757/25 · 675/3 |
| Messages computer | Claude | 1112/49 | 494/8 · 498/6 | 1181/10 · 1180/6 | 1757/21 · 675/3 |
| Messages computer | Gemini | 631/17 | 494/8 · 498/6 | 1181/10 · 1180/6 | 1757/20 · 675/3 |
| Responses custom | OpenAI | 111/20 | 145/8 · 149/35 | 528/10 · 534/176 | 196/4 · 202/3 |
| Responses custom | Claude | 465/51 | 145/8 · 149/18 | 528/10 · 534/169 | 196/4 · 202/3 |
| Responses custom | Gemini | 156/19 | 145/8 · 149/18 | 528/10 · 534/143 | 196/4 · 202/3 |

- **Wait.** All three sources selected the single handle `orchid_1` from the application’s synchronous `wait_for_tasks` function. The lookup outcome used the original lookup ID and the wait receipt used the wait ID. Each destination returned the correct receipt word.
- **Computer.** Each source requested one screenshot. The client used a test PNG and never accessed a desktop. The Responses client received an action array and the Messages client received one action. The [offline cases](../server/anthropic/client_tools_e2e_test.go) also cover ordered batches, drag coordinates, existing checks and malformed actions.
- **Failed image.** Claude returned HTTP 400 when Wingman forwarded a Responses screenshot with `is_error: true`. On the corrected path Claude received the image and explicit failure text in the same tool result with the flag omitted. The client still received `AMBER`. A Messages client submitting only an image as an error receives HTTP 400 locally. Its valid failure branch used error text.
- **Custom.** Each upstream generated `{"input":"ORCHID"}`. Each client received the raw text `ORCHID`. The replay carried one wrapper and the original call ID. The regex appeared in the function description, so this example does not establish grammar enforcement.

The expanded test found a duplicate call ID in the Responses computer arguments. Claude and Gemini received three copies on all 12 replays to those destinations. Wingman now sends the ID once on the call and once on the result. All 21 Responses computer checks passed on rerun. The table uses the corrected results.

All 72 streamed outcomes matched the captured provider response and usage across the nine pairs per tool. No destination retried a tool.

## File editing

The [live editor tests](../test/protocol/client_tools_live_test.go) made 24 requests using synthetic edits. The client supplied a receipt instead of touching any files. All three providers saw ordinary functions, including when a Responses client used OpenAI and a Messages client used Claude.

The six initial calls preserved the upstream ID, arguments and input/output token counts. Each Responses call created `test.txt` with the diff `+ORCHID`. Each Messages call requested an insert after line 7. The table shows input/output tokens for one run. The first two columns use the destination as the generation model. The replay columns reuse the original call from OpenAI for Responses and Claude for Messages, with reasoning removed.

| Destination | Create | Insert | Create success | Create failure | Insert success | Insert failure |
| --- | --- | --- | --- | --- | --- | --- |
| OpenAI `gpt-6.3-astra` | 236/30 | 320/40 | 283/8 | 285/6 | 380/8 | 382/6 |
| Claude `claude-sonnet-5-5` | 684/102 | 875/138 | 804/10 | 806/6 | 1031/10 | 1033/6 |
| Gemini `gemini-4-carbon` | 317/38 | 475/52 | 380/4 | 385/3 | 558/4 | 563/3 |

All 12 streamed replays matched the captured provider text, finish reason and usage. Success returned `SAPPHIRE` and failure returned `AMBER`. Claude and Gemini received error flags. OpenAI received an explicit failure message in the function output. No model retried the edit.

Three additional calls produced a single freeform patch that created one file and renamed another. The next provider received the patch and a generic receipt. OpenAI → Claude, Claude → Gemini and Gemini → OpenAI each returned the correct destination, `willow.txt`. The [offline tests](../server/anthropic/editor_e2e_test.go) also inspect outgoing requests for Bedrock, Chat Completions and a third-party Responses endpoint.

## Shell commands

The [live shell test](../test/protocol/client_tools_live_test.go) used ordinary functions for all three client formats. Each provider proposed the same action for each format. The test never executed a command. It compared the returned call ID, arguments and usage with the actual upstream response, allowing the required `type: "exec"` and an empty `env` on local shell calls. These comparisons measure Wingman's translation of the upstream function response. They do not compare model behavior against a second generation with native tools enabled.

For the 18 streamed replays, the test kept only the user message, client-visible call and synthetic receipt. The Responses calls came from OpenAI and the Messages call came from Claude. Each was replayed to all three destinations with both a successful and an unsuccessful result. The table gives input/output token counts from one run per format.

| Client action | Provider | Initial call | Success | Failure |
| --- | --- | --- | --- | --- |
| `shell` command list | OpenAI | 123/21 | 182/8 | 179/6 |
| | Claude | 543/56 | 658/10 | 655/6 |
| | Gemini | 198/19 | 261/4 | 260/3 |
| `local_shell` argument array | OpenAI | 163/23 | 211/8 | 213/6 |
| | Claude | 638/58 | 759/10 | 761/6 |
| | Gemini | 277/25 | 336/4 | 341/3 |
| `bash` command string | OpenAI | 124/21 | 162/8 | 164/6 |
| | Claude | 490/52 | 560/10 | 562/6 |
| | Gemini | 174/19 | 216/4 | 221/3 |

Each destination returned `SAPPHIRE` for success and `AMBER` for a timeout, incomplete local shell result or Bash error. The gateway matched the captured text, finish reason and usage. No provider repeated the action. The [offline tests](../server/anthropic/shell_e2e_test.go) also check nonzero exit codes, multiple commands, environment variables, session restarts, malformed calls and unsupported hosted execution.

## Local discovery and lost reasoning

The [discovery test](../test/anthropic/features/tool_search_crossprovider_test.go) covered all nine source and destination pairs in three cases. Messages and namespaced Responses used SSE. Responses with a top-level function used non-streaming JSON. All 27 cases searched, loaded `lookup_project` and returned `READY-7` after the application supplied its result. The three providers used ordinary functions. Wingman handled regex matching for Messages and BM25 ranking for Responses.

The [dropped-reasoning test](../test/protocol/search_replay_live_test.go) removed two reasoning items from each Gemini Carbon transcript, keeping the search pair and the application call. All six replays returned `AZURE`. Gemini received a separate thought placeholder for the application call following the search result. Directly resending each Gemini request with that placeholder removed reproduced HTTP 400 for a missing thought signature in both cases.

The [failure test](../test/protocol/search_replay_live_test.go) replayed an incomplete Responses search and a Messages regex error. Each provider saw the failure in an ordinary function result and received no deferred schema. All six replies contained `AMBER` with no further tool calls. The gateway matched the captured provider's finish reason and usage in every replay. The table shows **input / output tokens** for the replay request only. Cache reads and reported reasoning tokens were zero.

| Client | Destination | Dropped reasoning | Failed search |
| --- | --- | --- | --- |
| Responses | OpenAI | 116 / 6 | 118 / 6 |
| Responses | Claude | 487 / 6 | 511 / 6 |
| Responses | Gemini | 165 / 2 | 179 / 3 |
| Messages | OpenAI | 119 / 6 | 152 / 6 |
| Messages | Claude | 493 / 6 | 569 / 6 |
| Messages | Gemini | 168 / 2 | 215 / 3 |

The [default decider test](../test/protocol/search_decision_live_test.go) sent `precipitation` to a catalog with two tools, `quotes` and `weather`. The query had no lexical matches. OpenAI `gpt-6-luna` chose the weather tool from the candidate summaries. Gemini Carbon received its schema on the second generation and called it. Wingman reported 339 input and 30 output tokens, matching the sum of both Gemini generations. The decision request was separate.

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

- `PROTOCOL_REFERENCE_LIVE=1 go test -count=1 -timeout 15m ./test/protocol -run '^TestLive(ComputerAndCustom|Toolsets|Web)$'` runs the paid computer, browser, custom-tool and retrieval comparisons.
- `PROTOCOL_REFERENCE_LIVE=1 go test -count=1 -timeout 6m ./test/protocol -run '^TestLive(Editor|Shell|ResponsesWaitForTasks)'` runs the paid editor, shell and Responses wait checks using the three provider keys.
- `task test:tools:cross` runs the paid switch, rejection, dropped-reasoning, failed-search, default decider and local discovery checks. It reads `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` and `GEMINI_API_KEY` from the environment or `.env`.
- `task test:async` covers the separate HTTP and realtime suites. The review exercised all six HTTP routes and two realtime sessions, OpenAI GPT Realtime 2.1 and Gemini 4 Live. Both sessions answered while a function was pending and later used its result. These are behavior checks within one session per provider. They do not cover [Gemini Live scheduling policies](https://docs.cloud.google.com/gemini/platform/models/live-api/asynchronous-function-calling) or a provider change inside a live session.
- `go test -skip 'Live|Integration' ./pkg/provider/... ./server/... ./test/protocol ./pkg/agent/react` runs the offline regression suites, including the malformed-history checks.
