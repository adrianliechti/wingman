package claudecode

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/test/harness"
)

type exchange = harness.Exchange

// Claude appends /v1 itself; the shared harness uses /v1 base URLs.
func newRecorder(t *testing.T, endpoint harness.Endpoint) *harness.Recorder {
	t.Helper()
	baseURL := strings.TrimSuffix(strings.TrimRight(endpoint.BaseURL, "/"), "/v1")
	auth := http.Header{"X-Api-Key": {endpoint.APIKey}}
	if endpoint.Name == "wingman" {
		auth.Set("Authorization", "Bearer "+endpoint.APIKey)
	}
	return harness.NewRecorder(t, baseURL, auth, 0)
}

type cliEvent struct {
	Type              string           `json:"type"`
	Subtype           string           `json:"subtype"`
	IsError           bool             `json:"is_error"`
	Result            string           `json:"result"`
	PermissionDenials []jsontext.Value `json:"permission_denials"`
}

func claudeEnv(configDir, baseURL, model string) []string {
	var env []string
	// Keep the runtime environment, but do not inherit provider credentials,
	// Claude settings, telemetry exporters or model overrides from the caller.
	for _, key := range []string{"PATH", "HOME", "USER", "TMPDIR", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return append(env,
		"CLAUDE_CONFIG_DIR="+configDir,
		"ANTHROPIC_BASE_URL="+baseURL,
		"ANTHROPIC_API_KEY=wingman-claude-code-test",
		"ANTHROPIC_MODEL="+model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL="+model,
		"ANTHROPIC_DEFAULT_OPUS_MODEL="+model,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL="+model,
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"CLAUDE_CODE_MAX_RETRIES=0",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS=2048",
		"API_TIMEOUT_MS=90000",
	)
}

func runClaude(t *testing.T, binary string, endpoint harness.Endpoint, model, prompt, tools, input string) (string, []exchange, string) {
	t.Helper()
	return runClaudeWithOptions(t, binary, endpoint, model, prompt, tools, input, claudeRunOptions{})
}

type claudeRunOptions struct {
	setup        func(*testing.T, string)
	maxTurns     int
	timeout      time.Duration
	allowedTools string
	// defaultTools runs Claude Code with its built-in tool set instead of
	// the explicit --tools list, so requests carry everything the CLI
	// declares by default.
	defaultTools bool
	// Bare mode removes WebSearch and WebFetch, even when explicitly listed.
	webTools bool
	// effort overrides the low default; high effort makes thinking blocks
	// appear on every turn.
	effort string
}

func runClaudeWithOptions(t *testing.T, binary string, endpoint harness.Endpoint, model, prompt, tools, input string, options claudeRunOptions) (string, []exchange, string) {
	t.Helper()
	if options.maxTurns == 0 {
		options.maxTurns = 6
	}
	if options.timeout == 0 {
		options.timeout = 2 * time.Minute
	}
	if options.allowedTools == "" {
		options.allowedTools = tools
	}
	dir := t.TempDir()
	if root := os.Getenv("CLAUDE_CODE_ARTIFACTS"); root != "" {
		if err := os.MkdirAll(root, 0700); err != nil {
			t.Fatal(err)
		}
		var err error
		dir, err = os.MkdirTemp(root, strings.ReplaceAll(t.Name(), "/", "-")+"-")
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture")
	configDir := filepath.Join(dir, "config")
	for _, path := range []string{fixture, configDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if input != "" {
		writeArtifact(t, filepath.Join(fixture, "input.txt"), []byte(input))
		writeArtifact(t, filepath.Join(fixture, "output.txt"), []byte("REPLACE_ME\n"))
		prompt += fmt.Sprintf("\nUse the absolute paths %q and %q. For Read, pass only file_path; these are plain text files.", filepath.Join(fixture, "input.txt"), filepath.Join(fixture, "output.txt"))
	}
	if options.setup != nil {
		options.setup(t, fixture)
		prompt += fmt.Sprintf("\nYour working directory is %q. Use absolute file paths within this directory for Read and Edit.", fixture)
	}
	r := newRecorder(t, endpoint)
	ctx, cancel := context.WithTimeout(t.Context(), options.timeout)
	defer cancel()
	effort := options.effort
	if effort == "" {
		effort = "low"
	}
	args := []string{
		"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages",
		"--no-session-persistence", "--setting-sources", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`,
		"--disable-slash-commands", "--permission-mode", "dontAsk",
	}
	if options.webTools {
		args = append(args, "--restricted", "--no-chrome")
	} else {
		args = append(args, "--bare")
	}
	if !options.defaultTools {
		args = append(args, "--tools", tools)
	}
	if options.allowedTools != "" {
		args = append(args, "--allowedTools", options.allowedTools)
	}
	args = append(args,
		"--model", model, "--effort", effort, "--max-turns", strconv.Itoa(options.maxTurns), "--max-budget-usd", "1",
		"--", prompt,
	)
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = fixture, claudeEnv(configDir, r.URL, model), 5*time.Second
	if options.webTools {
		cmd.Env = append(cmd.Env, "HOME="+configDir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	r.Close() // Drain handlers before reading the captured exchanges.
	writeArtifact(t, filepath.Join(dir, "stdout.jsonl"), stdout.Bytes())
	writeArtifact(t, filepath.Join(dir, "stderr.log"), stderr.Bytes())
	data, err := json.Marshal(r.Exchanges(), jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, filepath.Join(dir, "http.json"), data)
	t.Logf("%s/%s: %d HTTP exchanges; artifacts: %s", endpoint.Name, model, len(r.Exchanges()), dir)
	if runErr != nil {
		t.Errorf("Claude Code failed: %v (context: %v)\n%s", runErr, ctx.Err(), stderr.String())
	}
	decoder := jsontext.NewDecoder(&stdout)
	var result *cliEvent
	for {
		var event cliEvent
		if err := json.UnmarshalDecode(decoder, &event); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("invalid Claude Code JSON output: %v", err)
		}
		if event.Type == "result" {
			if result != nil {
				t.Error("multiple final results from Claude Code")
			}
			result = &event
		}
	}
	if result == nil {
		t.Fatalf("Claude Code emitted no final result; stderr: %s", stderr.String())
	}
	if result.IsError || result.Subtype != "success" || len(result.PermissionDenials) != 0 {
		t.Fatalf("Claude Code did not complete successfully: %+v", *result)
	}
	return strings.TrimSpace(result.Result), r.Exchanges(), fixture
}

func writeArtifact(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(fmt.Errorf("write artifact: %w", err))
	}
}
