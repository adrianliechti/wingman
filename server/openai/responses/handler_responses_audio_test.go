package responses

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/provider/google"
	"github.com/adrianliechti/wingman/pkg/provider/openai"
)

const inlineAudioRequest = `{
	"model":"test",
	"reasoning":{"effort":"none"},
	"input":[{"role":"user","content":[
		{"type":"input_audio","audio_url":"data:audio/mpeg;base64,AAE=","prompt_cache_breakpoint":{"mode":"explicit","ttl":"30m"}},
		{"type":"input_text","text":"Compare these clips."},
		{"type":"input_audio","audio_url":"data:audio/pcm;base64,AgM=","format":{"type":"audio/pcm","sample_rate":16000}}
	]}]
}`

func TestResponsesRejectInvalidAudio(t *testing.T) {
	const pcm = "data:audio/pcm;base64,AgM="
	for _, part := range []InputContent{
		{AudioURL: "https://example.com/audio.wav"},
		{AudioURL: pcm},
		{AudioURL: pcm, AudioFormat: &InputAudioFormat{Type: "audio/wav", SampleRate: 16000}},
		{AudioURL: pcm, AudioFormat: &InputAudioFormat{Type: "audio/pcm", SampleRate: 7999}},
		{AudioURL: pcm, AudioFormat: &InputAudioFormat{Type: "audio/pcm", SampleRate: 48001}},
	} {
		if _, err := audioFromInputContent(part); err == nil {
			t.Errorf("accepted audio URL %q with format %+v", part.AudioURL, part.AudioFormat)
		}
	}
}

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
			parts[0].PromptCacheBreakpoint == nil || parts[0].PromptCacheBreakpoint.TTL != "30m" ||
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
	response, _ := reviewRequestBody(t, responder, false, inlineAudioRequest)
	if !strings.Contains(string(response), `"text":"Two clips."`) {
		t.Fatalf("response missing upstream text: %s", response)
	}
}

func TestGeminiResponsesInlineAudio(t *testing.T) {
	client := &http.Client{Transport: boundaryTransport(func(r *http.Request) (*http.Response, error) {
		var payload struct {
			Input []struct {
				Content []struct {
					Type string `json:"type"`
					MIME string `json:"mime_type"`
					Data string `json:"data"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.UnmarshalRead(r.Body, &payload); err != nil {
			return nil, err
		}
		if len(payload.Input) != 1 || len(payload.Input[0].Content) != 3 {
			t.Fatalf("unexpected Gemini input: %+v", payload.Input)
		}
		parts := payload.Input[0].Content
		if parts[0].Type != "audio" || parts[0].MIME != "audio/mpeg" || parts[0].Data != "AAE=" ||
			parts[1].Text != "Compare these clips." || parts[2].Type != "audio" || parts[2].MIME != "audio/wav" {
			t.Fatalf("unexpected Gemini content: %+v", parts)
		}
		wav, err := base64.StdEncoding.DecodeString(parts[2].Data)
		if err != nil || len(wav) != 46 || string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" ||
			binary.LittleEndian.Uint32(wav[24:28]) != 16000 || !bytes.Equal(wav[44:], []byte{2, 3}) {
			t.Fatalf("expected lossless 16 kHz WAV, got %x (%v)", wav, err)
		}
		events := geminiSSE(
			`{"event_type":"interaction.created","interaction":{"id":"i1","model":"gemini-test","status":"in_progress"}}`,
			`{"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Two clips."}]}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"i1","status":"completed"}}`,
		)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(events)), Request: r}, nil
	})}
	c, err := google.NewCompleter("gemini-test", google.WithToken("fixture"), google.WithClient(client))
	if err != nil {
		t.Fatal(err)
	}
	reviewRequestBody(t, c, false, inlineAudioRequest)
}
