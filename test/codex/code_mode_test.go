package codex

import (
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"
	oai "github.com/adrianliechti/wingman/pkg/provider/openai"
	"github.com/adrianliechti/wingman/server/openai/responses"
	"github.com/adrianliechti/wingman/test/harness"
	"github.com/adrianliechti/wingman/test/harness/clitools"
	"github.com/adrianliechti/wingman/test/openai"
)

type codeModeTransport func(*http.Request) (*http.Response, error)

func (f codeModeTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A repeat of an unanswered tool call can otherwise run until the CLI's
// context fills. Bound both sides of the gateway, including retries.
func TestCodexLiveCodeMode(t *testing.T) {
	if os.Getenv("CODEX_LIVE") != "1" {
		t.Skip("set CODEX_LIVE=1 to run the paid code mode test")
	}
	h := openai.New(t)
	const limit = 3
	var requests atomic.Int32
	client := &http.Client{Transport: codeModeTransport(func(req *http.Request) (*http.Response, error) {
		if requests.Add(1) > limit {
			if req.Body != nil {
				req.Body.Close()
			}
			return nil, errors.New("code mode request limit exceeded")
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	completer, err := oai.NewResponder(h.OpenAI.BaseURL, clitools.Responses, oai.WithToken(h.OpenAI.APIKey), oai.WithClient(client), oai.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	marker := rand.Text()
	got, _ := runCodeMode(t, codexBinary(t, true), completer, marker, limit)
	if !strings.Contains(got.Answer, marker) {
		t.Errorf("missing README evidence after %d backend requests: %+v", requests.Load(), got)
	}
}

// Use the real CLI catalog. The portable catalog bypasses functions.exec.
func runCodeMode(t *testing.T, binary string, c *oai.Responder, marker string, limit int) (outcome, map[string]bool) {
	t.Helper()
	const model = clitools.Responses
	endpoint := clitools.Gateway(t, model, signatures.ScopedTo(model, c))
	opts := codexRunOptions{nativeCatalog: true, effort: "xhigh", maxRequests: limit, setup: func(t *testing.T, dir string) {
		writeArtifact(t, filepath.Join(dir, "README.md"), []byte("This solution groups sensor readings by hour. Project ID: "+marker))
	}}
	prompt := "What is this solution doing? Read README.md with a single shell command and include the exact project ID in your answer."
	got, exchanges, _, _ := runCodexWithOptions(t, binary, endpoint, model, prompt, "", opts)
	tools := checkExchanges(t, exchanges, model)
	if !got.Read || !tools["exec"] {
		t.Errorf("expected a README read through exec, got %+v with %v", got, tools)
	}
	return got, tools
}

func TestCodexOfflineCodeMode(t *testing.T) {
	testOfflineCodeMode(t, false)
}

// A slow call must yield a cell ID and deliver the nested output under wait's ID.
func TestCodexOfflineCodeModeWait(t *testing.T) {
	testOfflineCodeMode(t, true)
}

func testOfflineCodeMode(t *testing.T, wait bool) {
	t.Helper()
	binary := codexBinary(t, false)
	marker := rand.Text()
	script := `text(await tools.exec_command({cmd:"cat README.md"}))`
	limit := 2
	if wait {
		script = `// @exec: {"yield_time_ms":1}
await new Promise(resolve => setTimeout(resolve, 400))
` + script
		limit++
	}
	cellPattern := regexp.MustCompile(`Script running with cell ID (\S+)`)
	var requests atomic.Int32
	client := &http.Client{Transport: codeModeTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var body responses.ResponsesRequest
		if err := json.UnmarshalRead(req.Body, &body); err != nil {
			return nil, err
		}
		if !hasStrictExec(body) {
			return nil, errors.New("functions.exec must be a strict function in additional_tools")
		}
		calls := map[string]map[string]string{}
		outputs := map[string]string{}
		for _, item := range body.Input.Items {
			if call := item.InputFunctionCall; call != nil {
				var args map[string]string
				if call.Namespace != "functions" || call.CallID != "call_"+call.Name || json.Unmarshal([]byte(call.Arguments), &args) != nil || len(args) != 1 {
					return nil, errors.New("invalid code mode call replay")
				}
				calls[call.Name] = args
			}
			if result := item.InputFunctionCallOutput; result != nil {
				for _, part := range result.Output {
					outputs[result.CallID] += part.Text
				}
			}
		}
		turn := int(requests.Add(1))
		if turn > 1 && calls["exec"]["input"] != script {
			return nil, errors.New("missing exec input on replay")
		}
		var cell string
		if wait && turn > 1 {
			found := cellPattern.FindStringSubmatch(outputs["call_exec"])
			if found == nil {
				return nil, errors.New("exec did not yield a cell ID")
			}
			cell = found[1]
		}
		u := harness.NewResponsesStream(clitools.Responses)
		switch {
		case turn == 1:
			// OpenAI may omit the default functions namespace.
			args, _ := json.Marshal(map[string]string{"input": script})
			u.Call("fc_exec", "call_exec", "exec", string(args))
		case wait && turn == 2:
			args, _ := json.Marshal(map[string]string{"cell_id": cell})
			u.Call("fc_wait", "call_wait", "wait", string(args))
		case turn == limit:
			result := outputs["call_exec"]
			if wait {
				if calls["wait"]["cell_id"] != cell {
					return nil, errors.New("wait did not replay the yielded cell ID")
				}
				result = outputs["call_wait"]
			}
			if !strings.Contains(result, marker) {
				return nil, errors.New("missing README contents")
			}
			u.Message("msg_final", "final_answer", clitools.Answer)
		default:
			return nil, errors.New("unexpected extra request")
		}
		stream := u.Finish("completed", nil)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(stream)), Request: req}, nil
	})}
	c, err := oai.NewResponder("", clitools.Responses, oai.WithToken("test"), oai.WithClient(client), oai.WithMaxRetries(0))
	if err != nil {
		t.Fatal(err)
	}
	got, tools := runCodeMode(t, binary, c, marker, limit)
	if got.Answer != clitools.Answer || tools["wait"] != wait || int(requests.Load()) != limit {
		t.Errorf("unexpected code mode outcome after %d requests: %+v with %v", requests.Load(), got, tools)
	}
}

func hasStrictExec(body responses.ResponsesRequest) bool {
	for _, item := range body.Input.Items {
		if item.InputAdditionalTools == nil {
			continue
		}
		for _, ns := range item.InputAdditionalTools.Tools {
			if ns.Name != "functions" || ns.Type != "namespace" {
				continue
			}
			for _, tool := range ns.Tools {
				if tool.Name == "exec" {
					return tool.Type == "function" && tool.Strict != nil && *tool.Strict && tool.Parameters["additionalProperties"] == false
				}
			}
		}
	}
	return false
}
