package docling

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/wingman/pkg/extractor"
)

func TestExtractAsyncProtocol(t *testing.T) {
	var bodies []*trackedBody
	polls := 0
	client, err := New("https://docling.test/", WithToken("key"), WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		for _, body := range bodies {
			if !body.closed {
				t.Error("previous response body remained open")
			}
		}
		if req.Header.Get("X-Api-Key") != "key" {
			t.Errorf("missing API key on %s", req.URL.Path)
		}
		response := ""
		switch req.URL.Path {
		case "/v1/convert/file/async":
			if req.Method != http.MethodPost {
				t.Errorf("submission method = %s", req.Method)
			}
			if err := req.ParseMultipartForm(1024); err != nil {
				t.Fatal(err)
			}
			part, header, err := req.FormFile("files")
			if err != nil {
				t.Fatal(err)
			}
			defer part.Close()
			data, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			if header.Filename != "report.pdf" || string(data) != "input" {
				t.Error("invalid file upload")
			}
			if !slices.Equal(req.PostForm["to_formats"], []string{"md", "json"}) || req.PostForm.Get("target_type") != "inbody" {
				t.Errorf("conversion options = %v", req.PostForm)
			}
			response = `{"task_id":"job","task_status":"pending"}`
		case "/v1/status/poll/job":
			if req.Method != http.MethodGet {
				t.Errorf("poll method = %s", req.Method)
			}
			response = []string{`{"task_status":"pending"}`, `{"task_status":"started"}`, `{"task_status":"success"}`}[polls]
			polls++
		case "/v1/result/job":
			if req.Method != http.MethodGet {
				t.Errorf("result method = %s", req.Method)
			}
			// An incompatible layout should still leave the Markdown usable.
			response = `{"status":"success","document":{"md_content":"# extracted text","json_content":{"pages":"unavailable"}}}`
		default:
			t.Fatalf("unexpected path %s", req.URL.Path)
		}
		body := &trackedBody{Reader: strings.NewReader(response)}
		bodies = append(bodies, body)
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	client.pollInterval = time.Millisecond
	result, err := client.Extract(context.Background(), extractor.File{Name: "report.pdf", Content: []byte("input")}, nil)
	if err != nil || result.Text != "# extracted text" || polls != 3 {
		t.Fatalf("result = %+v, error = %v, polls = %d", result, err, polls)
	}
	for _, body := range bodies {
		if !body.closed {
			t.Error("response body not closed")
		}
	}
}

func TestExtractResponseErrors(t *testing.T) {
	for _, tt := range []struct {
		name, stage, response, want string
		status                      int
	}{
		{"submission HTTP error", "submit", `permission denied`, "permission denied", http.StatusForbidden},
		{"missing task ID", "submit", `{}`, "missing task ID", http.StatusOK},
		{"failed submission", "submit", `{"task_id":"job","task_status":"failure","failure":{"message":"queue unavailable"}}`, "queue unavailable", http.StatusOK},
		{"poll HTTP error", "poll", `job missing`, "job missing", http.StatusNotFound},
		{"failed task", "poll", `{"task_status":"failure"}`, "failure", http.StatusOK},
		{"structured failure", "poll", `{"task_status":"failure","failure":{"message":"conversion timed out"},"error_message":"generic error"}`, "conversion timed out", http.StatusOK},
		{"legacy failure", "poll", `{"task_status":"failure","error_message":"invalid source"}`, "invalid source", http.StatusOK},
		{"missing poll status", "poll", `{}`, "task status", http.StatusOK},
		{"skipped task", "poll", `{"task_status":"skipped"}`, "skipped", http.StatusOK},
		{"result HTTP error", "result", `result missing`, "result missing", http.StatusNotFound},
		{"failed outcome", "result", `{"kind":"TaskFailureResult","failure":{"message":"worker unavailable"}}`, "worker unavailable", http.StatusOK},
		{"document error", "result", `{"status":"failure","errors":[{"error_message":"invalid document"}]}`, "invalid document", http.StatusOK},
		{"missing document", "result", `{"status":"success"}`, "missing document", http.StatusOK},
		{"failed conversion", "result", `{"status":"failure","document":{"md_content":"partial"}}`, "not successful", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var bodies []*trackedBody
			client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				stage, response := "submit", `{"task_id":"job"}`
				if strings.Contains(req.URL.Path, "/poll/") {
					stage, response = "poll", `{"task_status":"success"}`
				}
				if strings.Contains(req.URL.Path, "/result/") {
					stage, response = "result", `{"status":"success","document":{"md_content":"text"}}`
				}
				status := http.StatusOK
				if stage == tt.stage {
					response, status = tt.response, tt.status
				}
				body := &trackedBody{Reader: strings.NewReader(response)}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: status, Body: body}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Extract(context.Background(), extractor.File{Name: "report.pdf"}, nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %s", err, tt.want)
			}
			for _, body := range bodies {
				if !body.closed {
					t.Error("error response body remained open")
				}
			}
		})
	}
}

func TestAwaitTaskCancellationClosesPollResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := &trackedBody{Reader: strings.NewReader(`{"task_status":"pending"}`)}
	client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := client.awaitTask(ctx, TaskResult{TaskID: "job"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if !body.closed || time.Since(start) > time.Second {
		t.Fatal("polling did not promptly release resources on cancellation")
	}
}

func TestReadDocumentJSONContent(t *testing.T) {
	for _, content := range []string{`{"name":"report"}`, `"{\"name\":\"report\"}"`} {
		client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"success","document":{"json_content":` + content + `}}`))}, nil
		})}))
		if err != nil {
			t.Fatal(err)
		}
		result, err := client.readDocument(context.Background(), "job")
		if err != nil || result.Text != `{"name":"report"}` {
			t.Fatalf("result = %+v, error = %v", result, err)
		}
	}
}

func TestReadDocumentLayout(t *testing.T) {
	const layout = `{
		"pages": {
			"10": {"page_no":10,"size":{"width":612,"height":792}},
			"2": {"size":{"width":595.5,"height":842}}
		},
		"texts": [
			{"text":"Café 東京","prov":[
				{"page_no":2,"charspan":[0,4],"bbox":{"l":0,"t":42,"r":50.5,"b":22,"coord_origin":"BOTTOMLEFT"}},
				{"page_no":10,"charspan":[5,7],"bbox":{"l":3,"t":792,"r":43,"b":780,"coord_origin":"BOTTOMLEFT"}}
			]},
			{"label":"checkbox_selected","prov":[{"page_no":2,"bbox":{"l":5,"t":0,"r":10,"b":5,"coord_origin":"TOPLEFT"}}]},
			{"label":"checkbox_unselected","prov":[{"page_no":2,"bbox":{"l":15,"t":0,"r":20,"b":5}}]},
			{"orig":"original","prov":[{"page_no":10,"charspan":[-1,88],"bbox":{"l":9,"t":20,"r":49,"b":25}}]},
			{"text":"missing page","prov":[{"page_no":3,"bbox":{"l":1,"t":90,"r":10,"b":70,"coord_origin":"BOTTOMLEFT"}}]},
			{"text":"missing left edge","prov":[{"page_no":2,"bbox":{"t":1,"r":5,"b":5}}]},
			{"text":"empty box","prov":[{"page_no":2,"bbox":{"l":1,"t":1,"r":1,"b":5}}]}
		],
		"tables": [
			{"prov":[{"page_no":2,"bbox":{"l":1,"t":10,"r":100,"b":35}}],
			 "data":{"table_cells":[{"text":"Total","bbox":{"l":2,"t":15,"r":45,"b":25}}]}},
			{"prov":[{"page_no":10,"bbox":{"l":1,"t":40,"r":200,"b":80}}]}
		],
		"pictures":[{"prov":[{"page_no":10,"bbox":{"l":1,"t":90,"r":100,"b":110}}]}]
	}`
	want := &extractor.Document{
		Text: "# Café 東京",
		Pages: []extractor.Page{
			{Page: 2, Unit: "point", Width: 595.5, Height: 842},
			{Page: 10, Unit: "point", Width: 612, Height: 792},
		},
		Blocks: []extractor.Block{
			{Page: 2, Text: "Café", Polygon: [][2]float64{{0, 800}, {50.5, 800}, {50.5, 820}, {0, 820}}},
			{Page: 2, State: extractor.BlockStateChecked, Polygon: [][2]float64{{5, 0}, {10, 0}, {10, 5}, {5, 5}}},
			{Page: 2, State: extractor.BlockStateUnchecked, Polygon: [][2]float64{{15, 0}, {20, 0}, {20, 5}, {15, 5}}},
			{Page: 2, Text: "Total", Polygon: [][2]float64{{2, 15}, {45, 15}, {45, 25}, {2, 25}}},
			{Page: 10, Text: "東京", Polygon: [][2]float64{{3, 0}, {43, 0}, {43, 12}, {3, 12}}},
			{Page: 10, Text: "original", Polygon: [][2]float64{{9, 20}, {49, 20}, {49, 25}, {9, 25}}},
			{Page: 10, Polygon: [][2]float64{{1, 40}, {200, 40}, {200, 80}, {1, 80}}},
			{Page: 10, Polygon: [][2]float64{{1, 90}, {100, 90}, {100, 110}, {1, 110}}},
		},
	}
	for _, content := range []string{layout, strconv.Quote(layout)} {
		client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			body := `{"status":"success","document":{"md_content":"# Café 東京","json_content":` + content + `}}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}))
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.readDocument(t.Context(), "job")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("layout = %+v, error = %v, want %+v", got, err, want)
		}
	}
}

func TestExtractUploadFilename(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, wantName, wantType string
	}{
		{"", "Application/PDF; charset=binary", "document.pdf", "application/pdf"},
		{"", "Text/Plain; charset=utf-8", "document.txt", "text/plain"},
		{"", "application/vnd.box.boxnote", "document.boxnote", "application/vnd.box.boxnote"},
		{"", "audio/mp4", "document.m4a", "audio/mp4"},
		{"", "video/mp4", "document.mp4", "video/mp4"},
		{"upload", "message/rfc822", "upload.eml", "message/rfc822"},
		{"blob.bin", "application/epub+zip", "blob.bin.epub", "application/epub+zip"},
		{"DUMP.WIKI.GZ", "", "DUMP.WIKI.GZ", "application/octet-stream"},
		{"events.ICS", "text/plain", "events.ICS", "text/plain"},
	} {
		t.Run(tt.wantName, func(t *testing.T) {
			client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var response string
				switch req.URL.Path {
				case "/v1/convert/file/async":
					part, header, err := req.FormFile("files")
					if err != nil {
						t.Fatal(err)
					}
					part.Close()
					if header.Filename != tt.wantName || header.Header.Get("Content-Type") != tt.wantType {
						t.Errorf("upload headers = %v", header.Header)
					}
					response = `{"task_id":"job","task_status":"partial_success"}`
				case "/v1/result/job":
					response = `{"status":"partial_success","document":{"md_content":"extracted"},"errors":[{"error_message":"page skipped"}]}`
				default:
					t.Fatalf("unexpected path %s", req.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}))
			if err != nil {
				t.Fatal(err)
			}
			file := extractor.File{Name: tt.name, ContentType: tt.contentType}
			if !client.ExtractCapabilities().MaySupport(file) {
				t.Fatal("file excluded by advertised capabilities")
			}
			result, err := client.Extract(t.Context(), file, nil)
			if err != nil || result.Text != "extracted" {
				t.Fatalf("result = %+v, error = %v", result, err)
			}
		})
	}
}

func TestExtractUnsupported(t *testing.T) {
	client := &Client{}
	for _, file := range []extractor.File{{Name: "archive.gz"}, {ContentType: "application/octet-stream"}} {
		if client.ExtractCapabilities().MaySupport(file) {
			t.Errorf("advertised support for %+v", file)
		}
		if _, err := client.Extract(t.Context(), file, nil); !errors.Is(err, extractor.ErrUnsupported) {
			t.Errorf("Extract(%+v) error = %v", file, err)
		}
	}
}

func TestDoclingServeLive(t *testing.T) {
	endpoint := os.Getenv("DOCLING_TEST_URL")
	if endpoint == "" {
		t.Skip("set DOCLING_TEST_URL to run against Docling Serve")
	}
	client, err := New(endpoint, WithToken(os.Getenv("DOCLING_SERVE_API_KEY")))
	if err != nil {
		t.Fatal(err)
	}
	const marker = "Wingman conversion check"
	for _, file := range []extractor.File{
		{ContentType: "text/plain", Content: []byte(marker)},
		{Name: "message.eml", Content: []byte("From: sender@example.org\r\nTo: reader@example.org\r\nSubject: Example\r\nContent-Type: text/plain\r\n\r\n" + marker + "\r\n")},
		{Name: "event.ics", Content: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Wingman//EN\r\nBEGIN:VEVENT\r\nUID:example\r\nDTSTAMP:20260101T120000Z\r\nDTSTART:20260102T120000Z\r\nSUMMARY:" + marker + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")},
	} {
		t.Run(file.Name+file.ContentType, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			doc, err := client.Extract(ctx, file, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(doc.Text, marker) {
				t.Fatalf("missing marker in extracted content %q", doc.Text)
			}
		})
	}
}

func TestReadDocumentPrefersHTMLToEmptyJSON(t *testing.T) {
	client, err := New("https://docling.test", WithClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"success","document":{"html_content":"<p>text</p>","json_content":{}}}`))}, nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	result, err := client.readDocument(context.Background(), "job")
	if err != nil || result.Text != "<p>text</p>" {
		t.Fatalf("result = %+v, error = %v", result, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type trackedBody struct {
	io.Reader
	closed bool
}

func (b *trackedBody) Close() error { b.closed = true; return nil }
