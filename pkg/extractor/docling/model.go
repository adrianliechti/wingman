package docling

import (
	"cmp"
	"encoding/json/jsontext"
	"errors"
)

type TaskStatus string

const (
	TaskStatusPending        TaskStatus = "pending"
	TaskStatusStarted        TaskStatus = "started"
	TaskStatusSuccess        TaskStatus = "success"
	TaskStatusPartialSuccess TaskStatus = "partial_success"
)

type TaskResult struct {
	TaskID     string     `json:"task_id"`
	TaskStatus TaskStatus `json:"task_status"`
	Status     string     `json:"status"`

	Document *Document `json:"document"`

	Failure struct {
		Message string `json:"message"`
	} `json:"failure"`
	ErrorMessage string `json:"error_message"`
	Errors       []struct {
		Message string `json:"error_message"`
	} `json:"errors"`
}

func (task TaskResult) failureError(fallback string) error {
	detail := cmp.Or(task.Failure.Message, task.ErrorMessage)
	if detail == "" && len(task.Errors) > 0 {
		detail = task.Errors[0].Message
	}
	return errors.New("docling: " + cmp.Or(detail, fallback))
}

type Document struct {
	Filename string `json:"filename"`

	Text     string `json:"text_content"`
	Html     string `json:"html_content"`
	Markdown string `json:"md_content"`

	Json jsontext.Value `json:"json_content"`
}
