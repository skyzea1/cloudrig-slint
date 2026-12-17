package main

import (
	"context"
	"io"
	"os"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/aws"
	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/gcp"
	"github.com/skyzea1/cloudrig-slint/internal/output"
	"github.com/skyzea1/cloudrig-slint/internal/stream"
)

// cliDeps encapsulates external streaming, network, and cloud status/console
// dependencies for cmd/cloudrig handlers so unit tests can inject fakes cleanly
// without mutating package-level globals.
type cliDeps struct {
	ResolveTailscaleIP     func(ctx context.Context, hostname string) string
	ProbeTCP               func(ctx context.Context, host, port string, timeout time.Duration) bool
	DetectPrimaryDisplay   func() (stream.DisplayMode, error)
	LaunchMoonlight        func(ctx context.Context, opts stream.LaunchOptions) error
	LaunchMoonlightGUI     func() error
	PairSunshine           func(ctx context.Context, host, user, pass, pin string) error
	CheckSunshinePairing   func(ctx context.Context, host, user, pass string) (stream.PairingStatus, error)
	FetchBootstrapLog      func(ctx context.Context, host, osMode string) (*stream.BootstrapStatus, error)
	OpenSSH                func(ctx context.Context, host, osMode string) error
	CheckDeps              func(ctx context.Context) []stream.DepStatus
	GetGCPStatus           func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error)
	GetGCPSerialPortOutput func(ctx context.Context, env *config.Env, name, zone string) (string, error)
	NewGCPClient           func(env *config.Env) (*gcp.Client, error)
	GetAWSStatus           func(ctx context.Context, env *config.Env) (*aws.InstanceStatus, error)
	GetAWSStatusByID       func(ctx context.Context, region, instanceID string) (*aws.InstanceStatus, error)
	GetAWSConsoleOutput    func(ctx context.Context, region, instanceID string) (string, error)
	Now                    func() time.Time
}

func defaultCLIDeps() cliDeps {
	return cliDeps{}.withDefaults()
}

func (d cliDeps) withDefaults() cliDeps {
	if d.ResolveTailscaleIP == nil {
		d.ResolveTailscaleIP = stream.ResolveTailscaleIP
	}
	if d.ProbeTCP == nil {
		d.ProbeTCP = probeTCPContext
	}
	if d.DetectPrimaryDisplay == nil {
		d.DetectPrimaryDisplay = stream.DetectPrimaryDisplay
	}
	if d.LaunchMoonlight == nil {
		d.LaunchMoonlight = stream.LaunchMoonlightWithContext
	}
	if d.LaunchMoonlightGUI == nil {
		d.LaunchMoonlightGUI = stream.LaunchMoonlightGUI
	}
	if d.PairSunshine == nil {
		d.PairSunshine = stream.PairSunshine
	}
	if d.CheckSunshinePairing == nil {
		d.CheckSunshinePairing = stream.CheckSunshinePairing
	}
	if d.FetchBootstrapLog == nil {
		d.FetchBootstrapLog = stream.FetchBootstrapLog
	}
	if d.OpenSSH == nil {
		d.OpenSSH = stream.OpenSSH
	}
	if d.CheckDeps == nil {
		d.CheckDeps = stream.CheckDeps
	}
	if d.NewGCPClient == nil {
		d.NewGCPClient = newGCPClient
	}
	if d.GetGCPStatus == nil {
		newClient := d.NewGCPClient
		d.GetGCPStatus = func(ctx context.Context, env *config.Env, name, zone string) (*gcp.InstanceStatus, error) {
			c, err := newClient(env)
			if err != nil {
				return nil, err
			}
			if zone != "" {
				c.Zone = normalizeZoneFlag(zone)
			}
			return c.GetStatus(ctx, name)
		}
	}
	if d.GetGCPSerialPortOutput == nil {
		newClient := d.NewGCPClient
		d.GetGCPSerialPortOutput = func(ctx context.Context, env *config.Env, name, zone string) (string, error) {
			c, err := newClient(env)
			if err != nil {
				return "", err
			}
			if zone != "" {
				c.Zone = normalizeZoneFlag(zone)
			}
			return c.GetSerialPortOutput(ctx, name)
		}
	}
	if d.GetAWSStatus == nil {
		d.GetAWSStatus = aws.GetStatusWithoutPricing
	}
	if d.GetAWSStatusByID == nil {
		d.GetAWSStatusByID = aws.GetStatusByIDWithoutPricing
	}
	if d.GetAWSConsoleOutput == nil {
		d.GetAWSConsoleOutput = aws.GetConsoleOutput
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	return d
}

func stdoutWriter(out *output.Out) io.Writer {
	if out != nil && out.Stdout != nil {
		return out.Stdout
	}
	return os.Stdout
}
