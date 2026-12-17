// Package output provides Ayis-compatible human output and NDJSON event
// streaming on stderr so the native Rust GUI can track progress in real time.
package output

import (
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/diag"
	"github.com/skyzea1/cloudrig-slint/internal/redact"
)

// Out handles stdout data and stderr progress/NDJSON events.
type Out struct {
	Stdout io.Writer
	Stderr io.Writer
	JSON   bool
}

type event struct {
	Type   string `json:"t"`
	ID     string `json:"id,omitempty"`
	State  string `json:"state,omitempty"`
	Text   string `json:"text,omitempty"`
	Code   string `json:"code,omitempty"`
	Hint   string `json:"hint,omitempty"`
	Detail string `json:"detail,omitempty"`
	RC     *int   `json:"rc,omitempty"`
	TS     string `json:"ts"`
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
	if ev.Detail != "" {
		ev.Detail = redact.Secrets(ev.Detail)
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
	if ev.Hint != "" {
		fmt.Fprintf(o.Stderr, "[hint] %s\n", ev.Hint)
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
	o.emit(event{Type: "warn", Text: text})
}

// Fail logs an error. When err wraps a *diag.DiagnosticError, it emits the
// concise Summary as text along with structured code, hint, and bounded detail.
func (o *Out) Fail(err error) {
	if err == nil {
		return
	}
	if d, ok := diag.As(err); ok {
		o.emit(event{
			Type:   "error",
			Text:   diag.RedactSecrets(d.Error()),
			Code:   d.Code,
			Hint:   diag.RedactSecrets(d.Hint),
			Detail: diag.SanitizeDetail(d.Detail, diag.MaxDetailBytes),
		})
		return
	}
	o.emit(event{Type: "error", Text: diag.RedactSecrets(err.Error())})
}

// Die logs a fatal message.
func (o *Out) Die(msg string) {
	o.emit(event{Type: "error", Text: msg})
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
