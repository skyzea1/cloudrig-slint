package stream

import (
	"context"
	"io"
	"os"
	"os/exec"

	"github.com/skyzea1/cloudrig-slint/internal/toolpath"
)

// streamRuntime encapsulates external binary resolution and process execution
// hooks for internal/stream so callers and unit tests can inject fakes cleanly.
type streamRuntime struct {
	resolveTool    func(name string) string
	findMoonlight  func() string
	commandName    func(name string) string
	commandOutput  func(ctx context.Context, bin string, args ...string) ([]byte, error)
	combinedOutput func(ctx context.Context, bin string, args ...string) ([]byte, error)
	startAndWait   func(ctx context.Context, bin string, args ...string) (wait func() error, err error)
	startDetached  func(bin string, args ...string) error
	runInteractive func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error
	stdin          io.Reader
	stdout         io.Writer
	stderr         io.Writer
}

func defaultStreamRuntime() streamRuntime {
	return streamRuntime{}.withDefaults()
}

type processStderrError struct {
	err    error
	stderr string
}

func (e *processStderrError) Error() string { return e.err.Error() }
func (e *processStderrError) Unwrap() error { return e.err }

func (r streamRuntime) withDefaults() streamRuntime {
	if r.resolveTool == nil {
		r.resolveTool = resolveToolFunc
	}
	if r.findMoonlight == nil {
		r.findMoonlight = findMoonlightFunc
	}
	if r.commandName == nil {
		r.commandName = toolpath.Command
	}
	if r.commandOutput == nil {
		r.commandOutput = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, bin, args...).Output()
		}
	}
	if r.combinedOutput == nil {
		r.combinedOutput = func(ctx context.Context, bin string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, bin, args...).CombinedOutput()
		}
	}
	if r.startAndWait == nil {
		r.startAndWait = func(ctx context.Context, bin string, args ...string) (func() error, error) {
			cmd := exec.CommandContext(ctx, bin, args...)
			stderrBuf := &limitedBuffer{max: 4096}
			cmd.Stderr = stderrBuf
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			return func() error {
				err := cmd.Wait()
				if err != nil && stderrBuf.buf.Len() > 0 {
					return &processStderrError{err: err, stderr: stderrBuf.buf.String()}
				}
				return err
			}, nil
		}
	}
	if r.startDetached == nil {
		r.startDetached = func(bin string, args ...string) error {
			return exec.Command(bin, args...).Start()
		}
	}
	if r.runInteractive == nil {
		r.runInteractive = func(ctx context.Context, bin string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Stdin = stdin
			cmd.Stdout = stdout
			cmd.Stderr = stderr
			return cmd.Run()
		}
	}
	if r.stdin == nil {
		r.stdin = os.Stdin
	}
	if r.stdout == nil {
		r.stdout = os.Stdout
	}
	if r.stderr == nil {
		r.stderr = os.Stderr
	}
	return r
}
