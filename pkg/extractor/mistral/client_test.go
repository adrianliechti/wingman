package mistral

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/pkg/extractor"
)

func TestExtractDocumentAndImageRequests(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, mediaType string
	}{
		{"report.PDF", "", "application/pdf"},
		{"report.docx", "", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"slides.pptx", "", "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{"image.png", "", "image/png"},
		{"image.jpg", "", "image/jpeg"},
		{"image.jpeg", "", "image/jpeg"},
		{"image.avif", "", "image/avif"},
		{"", "IMAGE/PNG; charset=binary", "image/png"},
		{"report.bin", "application/pdf", "application/pdf"},
	} {
		t.Run(tt.name+tt.contentType, func(t *testing.T) {
			file := extractor.File{Name: tt.name, ContentType: tt.contentType, Content: []byte("input content")}
			calls := 0
			client, err := New(WithToken("key"), WithModel("configured-ocr-model"), WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodPost || req.URL.String() != "https://api.mistral.ai/v1/ocr" || req.Header.Get("Authorization") != "Bearer key" {
					t.Errorf("unexpected request: %s %s, headers %v", req.Method, req.URL, req.Header)
				}
				var body struct {
					Model    string            `json:"model"`
					Document map[string]string `json:"document"`
				}
				if err := json.UnmarshalRead(req.Body, &body); err != nil {
					t.Fatal(err)
				}
				kind, key := "document_url", "document_url"
				if strings.HasPrefix(tt.mediaType, "image/") {
					kind, key = "image_url", "image_url"
				}
				wantURL := "data:" + tt.mediaType + ";base64," + base64.StdEncoding.EncodeToString(file.Content)
				if body.Model != "configured-ocr-model" || body.Document["type"] != kind || body.Document[key] != wantURL {
					t.Errorf("OCR payload = %+v", body)
				}
				if kind == "document_url" && body.Document["document_name"] != file.Name {
					t.Errorf("document name = %q, want %q", body.Document["document_name"], file.Name)
				}
				if kind == "image_url" && len(body.Document) != 2 {
					t.Errorf("image payload has document fields: %v", body.Document)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"pages":[{"index":0,"markdown":"extracted text"}]}`))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			if !client.ExtractCapabilities().MaySupport(file) {
				t.Fatal("advertised capabilities exclude a supported request")
			}
			result, err := client.Extract(context.Background(), file, nil)
			if err != nil || result.Text != "extracted text" || calls != 1 {
				t.Fatalf("result = %+v, error = %v, calls = %d", result, err, calls)
			}
		})
	}
}

func TestExtractUnsupportedDoesNotCallAPI(t *testing.T) {
	client, err := New(WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unsupported file reached the API")
		return nil, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Extract(context.Background(), extractor.File{Name: "table.xlsx", Content: []byte("input")}, nil)
	if !errors.Is(err, extractor.ErrUnsupported) {
		t.Fatalf("error = %v", err)
	}
}

func TestExtractLayout(t *testing.T) {
	const response = `{"pages":[
		{"index":0,"dimensions":{"width":800,"height":1000,"dpi":100},"markdown":"# Total\n\nCHF 12",
		 "blocks":[
			{"type":"title","content":"Total","top_left_x":0,"top_left_y":0,"bottom_right_x":70,"bottom_right_y":20,
			 "confidence_scores":{"average_content_confidence_score":0.97,"block_type_confidence_score":0.99}},
			{"type":"text","content":"CHF 12","top_left_x":5,"top_left_y":30,"bottom_right_x":110,"bottom_right_y":60},
			{"type":"image","content":"","top_left_x":5,"top_left_y":80,"bottom_right_x":75,"bottom_right_y":120,
			 "confidence_scores":{"average_content_confidence_score":null}}
		 ],
		 "images":[{"id":"img-0.jpeg","top_left_x":5,"top_left_y":80,"bottom_right_x":75,"bottom_right_y":120}]},
		{"index":1,"markdown":"Second","blocks":[],
		 "images":[{"id":"img-1.jpeg","top_left_x":10,"top_left_y":30,"bottom_right_x":50,"bottom_right_y":90},
		           {"id":"img-2.jpeg","top_left_x":null,"top_left_y":10,"bottom_right_x":50,"bottom_right_y":90}]},
		{"index":4,"markdown":"Last","blocks":[
			{"content":"incomplete","top_left_y":30,"bottom_right_x":80,"bottom_right_y":60},
			{"content":"reversed","top_left_x":40,"top_left_y":30,"bottom_right_x":10,"bottom_right_y":60}]}
	]}`
	client, err := New(WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct {
			IncludeBlocks bool   `json:"include_blocks"`
			Granularity   string `json:"confidence_scores_granularity"`
		}
		if err := json.UnmarshalRead(req.Body, &body); err != nil {
			t.Fatal(err)
		}
		if !body.IncludeBlocks || body.Granularity != "block" {
			t.Fatalf("unexpected layout options %+v", body)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Extract(t.Context(), extractor.File{Name: "report.pdf"}, nil)
	want := &extractor.Document{
		Text: "# Total\n\nCHF 12\n\nSecond\n\nLast",
		Pages: []extractor.Page{
			{Page: 1, Unit: "pixel", Width: 800, Height: 1000}, {Page: 2}, {Page: 5},
		},
		Blocks: []extractor.Block{
			{Page: 1, Text: "Total", Score: 0.97, Polygon: [][2]float64{{0, 0}, {70, 0}, {70, 20}, {0, 20}}},
			{Page: 1, Text: "CHF 12", Polygon: [][2]float64{{5, 30}, {110, 30}, {110, 60}, {5, 60}}},
			{Page: 1, Polygon: [][2]float64{{5, 80}, {75, 80}, {75, 120}, {5, 120}}},
			{Page: 2, Text: "Second"},
			{Page: 2, Polygon: [][2]float64{{10, 30}, {50, 30}, {50, 90}, {10, 90}}},
			{Page: 5, Text: "Last"},
		},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("layout = %+v, error = %v, want %+v", got, err, want)
	}
}

func TestExtractLayoutValidation(t *testing.T) {
	for _, tt := range []struct {
		message           string
		status            int
		retry, keepBlocks bool
	}{
		{"unsupported confidence_scores_granularity", 422, true, true},
		{"unknown field include_blocks", 400, true, false},
		{"invalid document", 422, false, false},
		{"include_blocks failed", 500, false, false},
	} {
		t.Run(tt.message, func(t *testing.T) {
			calls := 0
			client, err := New(WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(tt.message))}, nil
				}
				var body map[string]any
				if err := json.UnmarshalRead(req.Body, &body); err != nil {
					t.Fatal(err)
				}
				_, blocks := body["include_blocks"]
				if calls != 2 || !tt.retry || blocks != tt.keepBlocks || body["confidence_scores_granularity"] != nil || body["document"] == nil {
					t.Fatalf("unexpected retry: %v", body)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"pages":[{"index":0,"markdown":"text"}]}`))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Extract(t.Context(), extractor.File{Name: "report.pdf"}, nil)
			if tt.retry {
				if err != nil || result.Text != "text" || calls != 2 {
					t.Fatalf("result = %+v, error = %v, calls = %d", result, err, calls)
				}
			} else if err == nil || err.Error() != tt.message || calls != 1 {
				t.Fatalf("error = %v, calls = %d", err, calls)
			}
		})
	}
}

func TestExtractAzureEndpoint(t *testing.T) {
	for _, tt := range []struct {
		url, endpoint, header, value string
	}{
		{"https://resource.services.ai.azure.com/providers/mistral/azure", "https://resource.services.ai.azure.com/providers/mistral/azure/ocr", "api-key", "key"},
		{"https://mistral.proxy.test/v1/", "https://mistral.proxy.test/v1/ocr", "Authorization", "Bearer key"},
	} {
		t.Run(tt.url, func(t *testing.T) {
			client, err := New(WithURL(tt.url), WithToken("key"), WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != tt.endpoint || req.Header.Get(tt.header) != tt.value {
					t.Errorf("request = %s, headers %v", req.URL, req.Header)
				}
				if tt.header == "api-key" && req.Header.Get("Authorization") != "" {
					t.Error("Azure request also carries a bearer token")
				}
				var body map[string]any
				if err := json.UnmarshalRead(req.Body, &body); err != nil {
					t.Fatal(err)
				}
				if body["include_blocks"] != true || (tt.header == "api-key" && body["confidence_scores_granularity"] != nil) {
					t.Errorf("unexpected layout options %v", body)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"pages":[{"index":0,"markdown":"text"}]}`))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Extract(context.Background(), extractor.File{Name: "report.pdf", Content: []byte("%PDF")}, nil)
			if err != nil || result.Text != "text" {
				t.Fatalf("result = %+v, error = %v", result, err)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
