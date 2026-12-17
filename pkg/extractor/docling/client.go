package docling

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/adrianliechti/wingman/pkg/extractor"
	"github.com/adrianliechti/wingman/pkg/provider"
)

var _ extractor.Provider = &Client{}

type Client struct {
	client *http.Client

	url   string
	token string

	pollInterval time.Duration
}

func New(endpoint string, options ...Option) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("docling: invalid http(s) URL")
	}

	c := &Client{
		client: http.DefaultClient,

		url:          strings.TrimRight(endpoint, "/"),
		pollInterval: 4 * time.Second,
	}

	for _, option := range options {
		option(c)
	}

	return c, nil
}

func (c *Client) Extract(ctx context.Context, file extractor.File, options *extractor.ExtractOptions) (*extractor.Document, error) {
	contentType, _, _ := mime.ParseMediaType(strings.TrimSpace(file.ContentType))
	name := file.Name
	if !c.ExtractCapabilities().MaySupport(extractor.File{Name: name}) {
		extension := extensionForMediaType[contentType]
		if extension == "" {
			return nil, extractor.ErrUnsupported
		}
		name = cmp.Or(name, "document") + extension
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", multipart.FileContentDisposition("files", name))
	header.Set("Content-Type", cmp.Or(contentType, "application/octet-stream"))
	parts := []provider.MultipartPart{
		{Header: header, Content: bytes.NewReader(file.Content)},
		formField("to_formats", "md"),
		formField("target_type", "inbody"),
	}
	if options == nil || !options.TextOnly {
		parts = append(parts, formField("to_formats", "json"))
	}
	req, err := provider.NewMultipartRequest(ctx, c.url+"/v1/convert/file/async", parts...)
	if err != nil {
		return nil, err
	}

	var task TaskResult
	if err := c.do(req, &task); err != nil {
		return nil, err
	}
	if task.TaskID == "" {
		return nil, errors.New("docling: missing task ID")
	}

	if err := c.awaitTask(ctx, task); err != nil {
		return nil, err
	}

	return c.readDocument(ctx, task.TaskID)
}

func formField(name, value string) provider.MultipartPart {
	return provider.MultipartPart{
		Header:  textproto.MIMEHeader{"Content-Disposition": {fmt.Sprintf("form-data; name=%q", name)}},
		Content: strings.NewReader(value),
	}
}

func (c *Client) awaitTask(ctx context.Context, task TaskResult) error {
	path := "/v1/status/poll/" + url.PathEscape(task.TaskID)
	// Older servers may return only the task ID on submission.
	if task.TaskStatus == "" {
		task.TaskStatus = TaskStatusPending
	}
	for delay := time.Duration(0); ; delay = c.pollInterval {
		switch task.TaskStatus {
		case TaskStatusSuccess, TaskStatusPartialSuccess:
			return nil
		case TaskStatusPending, TaskStatusStarted:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		default:
			return task.failureError(fmt.Sprintf("task status %q", task.TaskStatus))
		}

		var next TaskResult
		if err := c.get(ctx, path, &next); err != nil {
			return err
		}
		task = next
	}
}

func (c *Client) readDocument(ctx context.Context, taskID string) (*extractor.Document, error) {
	var task TaskResult
	if err := c.get(ctx, "/v1/result/"+url.PathEscape(taskID), &task); err != nil {
		return nil, err
	}

	status := TaskStatus(cmp.Or(task.Status, string(task.TaskStatus)))
	if status != TaskStatusSuccess && status != TaskStatusPartialSuccess {
		return nil, task.failureError(fmt.Sprintf("conversion not successful (status %q)", status))
	}
	if task.Document == nil {
		return nil, errors.New("docling: missing document")
	}

	document := task.Document
	result := &extractor.Document{Text: cmp.Or(document.Markdown, document.Text, document.Html)}
	data := document.Json
	// Older servers may return serialized JSON as a string.
	if data.Kind() == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, err
		}
		data = []byte(raw)
	}
	if len(data) > 0 && data.Kind() != 'n' {
		if result.Text == "" {
			result.Text = string(data)
		}
		// Optional layout data must not invalidate an otherwise usable conversion.
		var layout documentLayout
		if json.Unmarshal(data, &layout) == nil {
			layout.addTo(result)
		}
	}

	if result.Text == "" {
		return nil, errors.New("no document content")
	}

	return result, nil
}

func (c *Client) get(ctx context.Context, path string, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+path, nil)
	if err != nil {
		return err
	}
	return c.do(req, result)
}

func (c *Client) do(req *http.Request, result any) error {
	if c.token != "" {
		req.Header.Set("X-Api-Key", c.token)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return convertError(resp)
	}
	return json.UnmarshalRead(resp.Body, result)
}

func (c *Client) ExtractCapabilities() extractor.Capabilities {
	return extractor.Capabilities{
		MediaTypes: slices.Clone(SupportedMimeTypes),
		Extensions: slices.Clone(SupportedExtensions),
	}
}

func convertError(resp *http.Response) error {
	data, _ := io.ReadAll(resp.Body)

	if len(data) == 0 {
		return errors.New(http.StatusText(resp.StatusCode))
	}

	return errors.New(string(data))
}
