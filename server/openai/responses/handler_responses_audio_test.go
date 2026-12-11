package responses

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/openai"
)

func TestAstraResponsesInlineAudio(t *testing.T) {
	const model = "gpt-6.3-astra"
	const mp3 = "data:audio/mpeg;base64,AAE="
	const pcm = "data:audio/pcm;base64,AgM="
	client := &http.Client{Transport: boundaryTransport(func(r *http.Request) (*http.Response, error) {
		var payload ResponsesRequest
		if err := json.UnmarshalRead(r.Body, &payload); err != nil {
			return nil, err
		}
		if r.URL.Path != "/v1/responses" || payload.Model != model {
			t.Fatalf("upstream request path %q, model %q", r.URL.Path, payload.Model)
		}
		if payload.Reasoning == nil || payload.Reasoning.Effort == nil || *payload.Reasoning.Effort != ReasoningEffortLow {
			t.Fatalf("upstream reasoning configuration = %+v, want low effort", payload.Reasoning)
		}
		if len(payload.Input.Items) != 1 || payload.Input.Items[0].InputMessage == nil {
			t.Fatalf("upstream input = %+v, want one message", payload.Input)
		}
		parts := payload.Input.Items[0].InputMessage.Content
		if len(parts) != 3 || parts[0].Type != InputContentAudio || parts[0].AudioURL != mp3 || parts[0].AudioFormat != nil ||
			parts[1].Type != InputContentText || parts[1].Text != "Compare these clips." ||
			parts[2].Type != InputContentAudio || parts[2].AudioURL != pcm || parts[2].AudioFormat == nil ||
			*parts[2].AudioFormat != (InputAudioFormat{Type: "audio/pcm", SampleRate: 16000}) {
			t.Fatalf("upstream audio and text parts = %+v", parts)
		}
		stream := `data: {"type":"response.completed","response":{"id":"resp_audio","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","id":"msg_audio","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Two clips."}]}]}}` + "\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
			Request:    r,
		}, nil
	})}
	responder, err := openai.NewResponder("", model, openai.WithToken("fixture"), openai.WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	const body = `{
		"model":"test",
		"reasoning":{"effort":"none"},
		"input":[{"role":"user","content":[
			{"type":"input_audio","audio_url":"` + mp3 + `"},
			{"type":"input_text","text":"Compare these clips."},
			{"type":"input_audio","audio_url":"` + pcm + `","format":{"type":"audio/pcm","sample_rate":16000}}
		]}]
	}`
	response, _ := reviewRequestBody(t, responder, false, body)
	if !strings.Contains(string(response), `"text":"Two clips."`) {
		t.Fatalf("response missing upstream text: %s", response)
	}
}
