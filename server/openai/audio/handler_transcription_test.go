package audio

import (
	"bytes"
	"context"
	"io"
	"iter"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
	"github.com/adrianliechti/wingman/pkg/provider"
)

type failingTranscriber struct{ err error }

func (f failingTranscriber) Transcribe(context.Context, provider.File, *provider.TranscribeOptions) iter.Seq2[*provider.Transcription, error] {
	return func(yield func(*provider.Transcription, error) bool) {
		yield(nil, f.err)
	}
}

func TestAudioTranscriptionProviderErrorStatus(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want int
	}{
		{"upstream EOF", io.EOF, http.StatusBadGateway},
		{"invalid input", provider.InvalidRequest(io.ErrUnexpectedEOF), http.StatusBadRequest},
		{"rate limit", &provider.ProviderError{Kind: provider.ErrorKindForStatus(http.StatusTooManyRequests)}, http.StatusTooManyRequests},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{Policy: noop.New()}
			cfg.RegisterTranscriber("stt", failingTranscriber{err: tt.err})

			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			if err := form.WriteField("model", "stt"); err != nil {
				t.Fatal(err)
			}
			if _, err := form.CreateFormFile("file", "speech.wav"); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodPost, "/audio/transcriptions", &body)
			req.Header.Set("Content-Type", form.FormDataContentType())
			w := httptest.NewRecorder()
			New(cfg).handleAudioTranscription(w, req)
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d: %s", w.Code, tt.want, w.Body)
			}
		})
	}
}
