# Codex CLI end-to-end tests

Runs the installed `codex` CLI in [noninteractive JSON mode](https://learn.chatgpt.com/docs/non-interactive-mode)
against OpenAI, then Wingman, using the existing local OpenAI test settings.
Each run has an isolated configuration and temporary fixture directory.

The scenarios check an exact text response, a shell-read → apply-patch copy
with unpredictable input, and a project repair shared with the Claude Code
suite. The project scenario requires Codex to observe failing Python tests,
read five files, patch both source modules with `apply_patch`, and rerun all
seven tests successfully. The harness checks command exit codes and file-change
events, protects the tests and input data, and independently reruns the tests.
It also checks recorded command arguments so fabricated output or shell edits
cannot satisfy the workflow.

Recorded Responses API streams must complete with usage, valid tool inputs,
and matching tool results on subsequent requests. Comparisons use these
outcomes, allowing differences in prose, request counts, IDs, token usage,
and stream chunking.

## Run

Start Wingman with the models you want to test. For `task server` (port 4242):

```sh
CODEX_LIVE=1 \
WINGMAN_BASE_URL=http://localhost:4242/v1 \
CODEX_ARTIFACTS=/tmp/wingman-codex \
go test -v -count=1 -timeout 30m ./test/codex
```

Alternatively, `task test:codex` enables the live suite. Runs make paid API calls.
Text and copy runs are limited to two minutes and eight upstream requests;
project repair gets three minutes and twelve requests. Automatic request and
stream retries are disabled. Python 3 is required for project repair. Run
against the Wingman build you intend to validate.

To select only project repair and specific configured models:

```sh
CODEX_LIVE=1 \
WINGMAN_BASE_URL=http://localhost:4242/v1 \
TEST_OPENAI_MODELS=gpt-6.1-sol,claude-sonnet-5-5,claude-opus-5-5 \
go test -v -count=1 -timeout 30m ./test/codex -run '^TestCodex$/project_repair'
```

The default matrix adds `claude-opus-5-5` to the existing OpenAI test matrix.
Unconfigured defaults are skipped. Explicitly requested models missing from
Wingman's model listing fail before the paid reference run.

The suite loads the repository `.env` without replacing exported values:

| Variable | Default / purpose |
| --- | --- |
| `OPENAI_API_KEY` | Required reference credential |
| `OPENAI_BASE_URL` | `https://api.openai.com/v1` |
| `TEST_OPENAI_REFERENCE_MODEL` | `gpt-6-luna` |
| `WINGMAN_BASE_URL` | `http://localhost:4242/v1` |
| `WINGMAN_API_KEY` | `test-key` |
| `TEST_OPENAI_MODELS` | Override the default matrix, comma separated |
| `CODEX_LIVE` | Set to `1` to enable paid tests; checked before loading `.env` |
| `CODEX_BIN` | `codex`; executable path or name |
| `CODEX_ARTIFACTS` | Optional directory for retained artifacts |

## Configuration and traces

The runner generates a [custom provider configuration](https://learn.chatgpt.com/docs/config-file/config-sample)
with `wire_api = "responses"` and HTTP streaming. Each child process gets its
own `CODEX_HOME` and a dummy key. The recording proxy alone holds the upstream
credential; authentication and cookie headers are excluded from artifacts.
Bodies stream to the CLI immediately while being recorded.

Outside the code mode checks, a generated `model_catalog_json` gives every target the same minimal fixture
instructions, shell tool, and freeform `apply_patch` capability. This is needed
because Codex's fallback metadata for unfamiliar model names omits the patch
tool. The actual model name is preserved in API requests. The suite validates
this explicit fixture configuration.

Runs use ephemeral sessions, no approval prompts, and a workspace sandbox for
edits (read-only for text). Shell network access, login shell startup, apps,
hooks, subagents, remote plugins, and telemetry are disabled. Only search
scenarios enable web search.
Pin the CLI version in CI; the suite logs the installed version.

Each run retains `config/config.toml`, `config/models.json` (when generated), `stdout.jsonl`,
`stderr.log`, `http.json`, and fixture files when `CODEX_ARTIFACTS` is set.
Project runs also retain the independent test output in `verification.log`.
Traces contain prompts, tool input/output, and provider response bodies.
Otherwise Go removes temporary artifacts when the test ends.

Without `CODEX_LIVE=1`, the suite checks protocol validation locally and runs
the installed CLI against scripted text, read/edit, and project-repair APIs
when available. These offline tests make no paid provider calls. The project
test runs through the local Wingman Responses handler. Codex observes a failing
command, applies a patch across two files and verifies the repair. Negative
validator tests reject missing or unsuccessful repair steps.

`TestCodexOfflineWebSearch` runs Codex with `web_search = "live"` against
Wingman with a scripted model and local searcher. It requires a CLI search
event, the correct completed or failed Responses item and the final answer.

The suite covers bounded, single-session workflows. Resume, compaction, and
long-running interactive sessions are not exercised.

## Code mode

Run `task test:cli` for the offline checks with both installed CLIs. The code
mode checks use the installed Codex catalog at `xhigh`. They run Wingman
in-process and require a shell read and a result with the original call ID.

- `go test -count=1 ./test/codex -run '^TestCodexOfflineCodeMode$'` uses a
  scripted backend. It checks the strict function in `additional_tools`, omits
  the default namespace on the returned `exec` call and verifies the script
  and file contents on the second request.
- `TestCodexOfflineCodeModeWait` makes a script yield, passes the returned
  cell ID to `functions.wait` and checks that the result contains the README
  text under the wait call's ID.
- `TestCodexOfflineAdapter` reads, patches and rereads files using
  `functions.exec` on the installed Astra 6.3, Astra 6.2, Sol 6.2 and Luna
  profiles. It also routes Astra 6.3 through the Anthropic SDK. Scripted
  transports check the tool name, arguments and result evidence on replay.
- `CODEX_LIVE=1 go test -count=1 ./test/codex -run '^TestCodexLiveCodeMode$'`
  uses the configured OpenAI service. It permits up to three paid requests
  and requires the project ID in the final answer.

`TestCodexOfflineParallelReadsAndImage` uses the portable shell catalog.
Two reads must occur in one response, with distinct file contents matched
to their call IDs. The next call must return image data from `view_image`.

## Hard scenarios

`TestCodexHard` covers what the base scenarios avoid, with the same
reference-then-Wingman comparison:

- `parallel_shell`: two shell reads the model may issue in one turn.
- `view_image`: the CLI attaches a PNG for the model through `view_image`.
- `web_search`: Codex configured with `web_search = "live"`, which adds the
  hosted `web_search` tool to every request.
- `auto_compact`: the project repair with `model_auto_compact_token_limit`
  low enough that Codex compacts the conversation mid-task. Compaction is
  client-side: Codex asks for a handoff summary and continues in a fresh
  thread, all through ordinary Responses requests.

Every run logs the wire features it used (request parameters, tool types,
input item types, answered item types and statuses).

## Upstream recording

`TestCodexUpstream` runs Wingman in-process between Codex and OpenAI with
both hops recorded. It reports which client features the gateway dropped or
rewrote on the way upstream, requires the upstream request prefix
(instructions, tools, reasoning, replayed input) to stay byte-stable from
turn to turn, and requires OpenAI to report cached input tokens on every
turn after the first. Set `CODEX_ARTIFACTS` to retain the upstream
exchanges as `<test>-upstream.json`.
