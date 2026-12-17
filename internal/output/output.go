// Package output provides Ayis-compatible human output and NDJSON event
// streaming on stderr so the native Rust GUI can track progress in real time.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/redact"
)

// Out handles stdout data and stderr progress/NDJSON events.
type Out struct {
	Stdout io.Writer
	Stderr io.Writer
	JSON   bool
}

type event struct {
	Type     string `json:"t"`
	ID       string `json:"id,omitempty"`
	State    string `json:"state,omitempty"`
	Text     string `json:"text,omitempty"`
	Code     string `json:"code,omitempty"`
	Category string `json:"category,omitempty"`
	Hint     string `json:"hint,omitempty"`
	Recovery string `json:"recovery,omitempty"`
	RC       *int   `json:"rc,omitempty"`
	TS       string `json:"ts"`
}

func (o *Out) emitClassified(evType, rawText string) {
	cleanText := redact.Secrets(rawText)
	meta := ClassifyError(cleanText)
	if meta.Hint != "" {
		meta.Hint = redact.Secrets(meta.Hint)
	}
	o.emit(event{
		Type:     evType,
		Text:     cleanText,
		Code:     meta.Code,
		Category: meta.Category,
		Hint:     meta.Hint,
		Recovery: meta.Recovery,
	})
}

func (o *Out) emit(ev event) {
	if o.Stderr == nil {
		return
	}
	if ev.Text != "" {
		ev.Text = redact.Secrets(ev.Text)
	}
	if ev.Hint != "" {
		ev.Hint = redact.Secrets(ev.Hint)
	}
	if o.JSON {
		ev.TS = time.Now().UTC().Format(time.RFC3339)
		b, err := json.Marshal(ev)
		if err == nil {
			fmt.Fprintf(o.Stderr, "%s\n", b)
		}
		return
	}
	if ev.Text != "" {
		fmt.Fprintf(o.Stderr, "[%s] %s\n", ev.Type, ev.Text)
	}
}

// Step reports a named stage transition.
func (o *Out) Step(id, text string) {
	o.emit(event{Type: "step", ID: id, State: "running", Text: text})
}

// Stage reports a named stage event with an explicit state (e.g. "running", "ok", "warn").
func (o *Out) Stage(id, state, text string) {
	o.emit(event{Type: "step", ID: id, State: state, Text: text})
}

// OK reports a completed stage or message.
func (o *Out) OK(id, text string) {
	o.emit(event{Type: "step", ID: id, State: "ok", Text: text})
}

// Info logs an informational line.
func (o *Out) Info(text string) {
	o.emit(event{Type: "info", Text: text})
}

// Warn logs a warning.
func (o *Out) Warn(text string) {
	o.emitClassified("warn", text)
}

// Fail logs an error.
func (o *Out) Fail(err error) {
	if err == nil {
		return
	}
	o.emitClassified("error", err.Error())
}

// Die logs a fatal message.
func (o *Out) Die(msg string) {
	o.emitClassified("error", msg)
}

// End emits the final command exit event.
func (o *Out) End(rc int) {
	if o.JSON {
		o.emit(event{Type: "end", RC: &rc})
	}
}

// PrintJSON writes formatted JSON to stdout.
func (o *Out) PrintJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(o.Stdout, "%s\n", b)
	return err
}
