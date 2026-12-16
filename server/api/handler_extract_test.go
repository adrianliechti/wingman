package api

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/adrianliechti/wingman/config"
	"github.com/adrianliechti/wingman/pkg/extractor/docling"
	"github.com/adrianliechti/wingman/pkg/extractor/mistral"
	"github.com/adrianliechti/wingman/pkg/policy/noop"
)

type extractTransport func(*http.Request) (*http.Response, error)

func (f extractTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestExtractLayoutNegotiation(t *testing.T) {
	for _, accept := range []string{"text/plain", "application/json"} {
		t.Run(accept, func(t *testing.T) {
			layout := accept == "application/json"
			httpClient := &http.Client{Transport: extractTransport(func(req *http.Request) (*http.Response, error) {
				var response string
				switch req.URL.Path {
				case "/v1/convert/file/async":
					if err := req.ParseMultipartForm(1024); err != nil {
						t.Fatal(err)
					}
					if formats := req.PostForm["to_formats"]; !slices.Contains(formats, "md") || slices.Contains(formats, "json") != layout {
						t.Fatalf("Docling formats = %v", formats)
					}
					response = `{"task_id":"id","task_status":"success"}`
				case "/v1/result/id":
					response = `{"status":"success","document":{"md_content":"# Test","json_content":{
						"pages":{"1":{"page_no":1,"size":{"width":100,"height":200}}},
						"texts":[{"text":"Test","prov":[{"page_no":1,"bbox":{"l":0,"t":190,"r":20,"b":170,"coord_origin":"BOTTOMLEFT"}}]}]
					}}}`
				case "/v1/ocr":
					var body map[string]any
					if err := json.UnmarshalRead(req.Body, &body); err != nil {
						t.Fatal(err)
					}
					if body["include_blocks"] != layout || (!layout && body["confidence_scores_granularity"] != nil) {
						t.Fatalf("Mistral layout request = %v", body)
					}
					response = `{"pages":[{"index":0,"markdown":"# Test","dimensions":{"width":100,"height":200},
						"blocks":[{"content":"Test","top_left_x":0,"top_left_y":10,"bottom_right_x":20,"bottom_right_y":30}]}]}`
				default:
					t.Fatalf("unexpected request %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}
			d, err := docling.New("https://docling.test", docling.WithClient(httpClient))
			if err != nil {
				t.Fatal(err)
			}
			m, err := mistral.New(mistral.WithClient(httpClient))
			if err != nil {
				t.Fatal(err)
			}
			h := New(&config.Config{Policy: noop.New()})
			h.RegisterExtractor("docling", d)
			h.RegisterExtractor("mistral", m)
			for model, unit := range map[string]string{"docling": "point", "mistral": "pixel"} {
				r := httptest.NewRequest(http.MethodPost, "/v1/extract?model="+model, strings.NewReader("%PDF-input"))
				r.Header.Set("Content-Type", "application/pdf")
				r.Header.Set("Accept", accept)
				w := httptest.NewRecorder()
				h.handleExtract(w, r)
				if w.Code != http.StatusOK || w.Header().Get("Content-Type") != accept {
					t.Fatalf("%s response = %d %s", model, w.Code, w.Body.String())
				}
				if !layout {
					if w.Body.String() != "# Test" {
						t.Fatalf("%s text = %q", model, w.Body.String())
					}
					continue
				}
				want := Document{
					Text:   "# Test",
					Pages:  []Page{{Page: 1, Unit: unit, Width: 100, Height: 200}},
					Blocks: []Block{{Page: 1, Text: "Test", Polygon: [][2]float64{{0, 10}, {20, 10}, {20, 30}, {0, 30}}}},
				}
				var got Document
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s response = %s, error = %v", model, w.Body.String(), err)
				}
			}
		})
	}
}
