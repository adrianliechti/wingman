package protocol_test

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider/adapter/signatures"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/joho/godotenv"
)

// A single synthetic generation per client and upstream. Compare the bytes
// from that generation with the translated response, never two model samples.
func TestLiveProviderMatrix(t *testing.T) {
	if os.Getenv("WINGMAN_MATRIX_LIVE") != "1" {
		t.Skip("set WINGMAN_MATRIX_LIVE=1 to run the paid provider matrix")
	}
	if err := godotenv.Load("../../.env"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal("could not load .env")
	}
	available := 0
	for _, b := range matrixTargets {
		// Cover the additional Chat Completions upstream offline only.
		if b.name == "openai-chat" {
			continue
		}
		key := os.Getenv(b.key)
		enabled := key != ""
		if b.name == "bedrock" {
			enabled = os.Getenv("AWS_REGION") != "" && (enabled || (os.Getenv("AWS_ACCESS_KEY_ID") != "" && os.Getenv("AWS_SECRET_ACCESS_KEY") != ""))
		}
		if enabled {
			available++
		}
		t.Run(b.name, func(t *testing.T) {
			if !enabled {
				t.Skipf("no credentials configured for %s", b.name)
			}
			modelKey := "WINGMAN_LIVE_" + strings.ToUpper(strings.TrimSuffix(b.name, "-responses")) + "_MODEL"
			b.model = cmp.Or(os.Getenv(modelKey), b.model)
			for _, p := range protocols(true) {
				t.Run(p.name, func(t *testing.T) {
					checkLiveStream(t, b, key, p)
				})
			}
		})
	}
	if available == 0 {
		t.Fatal("live matrix requested without any configured upstreams")
	}
}

func checkLiveStream(t *testing.T, b matrixTarget, key string, p protocol) {
	t.Helper()
	t.Logf("client=%s upstream=%s model=%s", p.name, b.name, b.model)
	capture := new(nativeCapture)
	var sent atomic.Bool
	client := &http.Client{Timeout: 40 * time.Second, Transport: upstreamTransport(func(r *http.Request) (*http.Response, error) {
		if sent.Swap(true) {
			return nil, errors.New("live matrix allows one upstream request per case")
		}
		return capture.RoundTrip(r)
	})}
	backend, err := newBackend(b.name, b.model, key, client)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Policy: noop.New()}
	cfg.RegisterCompleter("contract-model", signatures.ScopedTo(b.name, backend))
	local := configuredGateway(t, cfg)
	local.Client().Timeout = 45 * time.Second
	p = liveRequest(t, p, "contract-model", "text")
	setMatrixTokenLimit(p)
	status, h, raw := post(t, local, p.path, p.body)
	native := capture.only(t)
	if status != 200 || native.status != 200 {
		t.Fatalf("upstream HTTP %d (%s), gateway HTTP %d, request ID %q", native.status, native.failureCode(), status, native.requestID)
	}
	requireType(t, h, "text/event-stream")
	compareGeneration(t, "text", nativeText(t, b, native), readReference(t, p.name, true, raw))
}

// Provider messages can echo credentials. Report only the error category.
func (r capturedResponse) failureCode() string {
	var body map[string]any
	if json.Unmarshal(r.body, &body) != nil {
		return "unknown"
	}
	if strings.Contains(strings.ToLower(textValue(body["error"])), "incorrect api key") {
		return "invalid API key"
	}
	return cmp.Or(textValue(at(body, "error", "code")), textValue(at(body, "error", "status")),
		textValue(at(body, "error", "type")), textValue(body["code"]), "unknown")
}

func nativeText(t *testing.T, b matrixTarget, native capturedResponse) referenceResult {
	t.Helper()
	if b.wire != "converse" {
		return readReference(t, b.wire, strings.Contains(native.contentType, "text/event-stream"), native.body)
	}
	// Decode AWS frames independently of Wingman's ConverseStream adapter.
	var result referenceResult
	d := eventstream.NewDecoder()
	reader := bytes.NewReader(native.body)
	for reader.Len() > 0 {
		m, err := d.Decode(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		event := m.Headers.Get(":event-type")
		if event == nil {
			t.Fatal("unexpected Bedrock exception or missing event type")
		}
		payload := object(t, m.Payload)
		switch event.String() {
		case "contentBlockDelta":
			result.text += textValue(at(payload, "delta", "text"))
		case "messageStop":
			result.finish = textValue(payload["stopReason"])
			result.done = result.finish == "end_turn"
		case "metadata":
			usage := payload["usage"]
			result.cached = number(at(usage, "cacheReadInputTokens"))
			result.input = number(at(usage, "inputTokens")) + result.cached + number(at(usage, "cacheWriteInputTokens"))
			result.output = number(at(usage, "outputTokens"))
		}
	}
	return result
}

func TestMatrixReferenceDecoders(t *testing.T) {
	for _, b := range matrixTargets {
		t.Run(b.name, func(t *testing.T) {
			mime, body := nativeStream(t, b.wire, "text")
			got := nativeText(t, b, capturedResponse{contentType: mime, body: []byte(body)})
			compareGeneration(t, "text", referenceResult{text: answer, finish: "end_turn", input: 5, output: 7, done: true}, got)
		})
	}
}
