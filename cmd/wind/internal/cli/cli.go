// Package cli 承载 wind 的子命令逻辑(执行计划 §6.9)。与 main 分离:
// IO(stdin/stdout/stderr)全部注入,命令函数返回退出码而非直接 os.Exit,
// 集成测试得以在进程内驱动完整 share/get 流程(DfT)。
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/windshare/windshare/cmd/wind/internal/accountcommand"
	"github.com/windshare/windshare/cmd/wind/internal/command"
	"github.com/windshare/windshare/cmd/wind/internal/configcommand"
	"github.com/windshare/windshare/cmd/wind/internal/networkcommand"
	"github.com/windshare/windshare/cmd/wind/internal/resumecommand"
	"github.com/windshare/windshare/core/diagnostics"
	"github.com/windshare/windshare/engine"
	"github.com/windshare/windshare/engine/account"
	"github.com/windshare/windshare/engine/builtinnetwork"
	"github.com/windshare/windshare/engine/networkconfig"
	"github.com/windshare/windshare/engine/relayconfig"
	"github.com/windshare/windshare/engine/relaysetup"
	"github.com/windshare/windshare/internal/buildinfo"
	"github.com/windshare/windshare/internal/platformsetup"
	"github.com/windshare/windshare/internal/powerinhibit"
)

// 退出码语义(§6.9 工程要求):脚本据此区分"该重试"(网络)与"该改命令"
// (用户错误)与"该重新分享"(漂移)。唯一定义在 internal/command。
const (
	ExitOK      = int(command.ExitOK)
	ExitFailure = int(command.ExitFailure)
	ExitUsage   = int(command.ExitUsage)
	ExitNetwork = int(command.ExitNetwork)
	ExitDrift   = int(command.ExitDrift)
)

const (
	versionSynopsis = command.Name + " version | --version | -V"
	helpSynopsis    = command.Name + " help [command [subcommand]]"
)

const usageText = `Usage:
  ` + command.Name + ` share <path...> [--relay <url>]... [--configured-relays-only] [--block-size <bytes>] [--split-key] [--front-url <url>] [--browser-trace] [-v|--verbose] [--trace <file>|--trace-dir <directory>]
  ` + command.Name + ` s <path...> [options] (alias for share)
      Commit selected roots, wait for relay registration, print a suite-02 link, and scan descendants on demand.
      --split-key prints a bare link and key string for delivery over separate channels.
      Sharing defaults load from the user config directory's windshare/config.json (or ` + relayconfig.ConfigFileEnvironment + `).
      --front-url overrides the saved frontend; otherwise links use ws.ourworld.top.
      --configured-relays-only disables built-in candidates for this share.
      --relay overrides the saved candidate set, retaining credentials for matching addresses.

  ` + command.Name + ` get <link> [--only <path>]... [--redownload] [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>] [-v|--verbose] [--trace <file>|--trace-dir <directory>]
  ` + command.Name + ` get -o <directory> <link> [--only <path>]... [--redownload] [--key <key-string>] [--connectivity auto|relay-only|p2p-only] [--wait-timeout <duration>] [-v|--verbose] [--trace <file>|--trace-dir <directory>]
      Save one ordinary named result inside the output container; -o defaults to the current directory.
      Compatible active downloads reuse their frozen result name and verified progress.
      --redownload starts a separate download in a new reserved destination while retaining existing progress.
      Temporary outages reconnect automatically; --wait-timeout <duration> limits initial or each later connection wait (10 or 10s).
      The default waits 10 seconds on first join and indefinitely after joining; Ctrl-C preserves resumable progress.
      relay-only skips direct peer setup and transfers content through the configured relay.
      p2p-only uses the relay for bootstrap and signaling but never for content; direct-path failure stops the download.
      If the link has no key, use --key or enter the key interactively.
      -v and --verbose show static diagnostic milestones; --trace creates one exact file and --trace-dir generates one run-specific file.
      Trace targets are mutually exclusive; '-' is unsupported because trace data never shares a human or capability stream.

  ` + relayAddSynopsis + `
  ` + relayOnboardSynopsis + `
      Pair this device in the browser. New relays are enabled when a slot is available.
  ` + relayPreferenceSynopsis + `
  ` + relayCancelSynopsis + `
      Cancel a pending enrollment.

` + accountcommand.Synopsis + `
      Manage the account shared with the desktop app. Login applies to new shares.

  ` + configcommand.Synopsis + `
      Validate and replace sharing defaults. --front-url saves the website address; '-' reads JSON from stdin.

  ` + networkcommand.DoctorSynopsis + `
  ` + networkcommand.SetupSynopsis + `

  ` + resumecommand.RetrySynopsis + `
      Continue an existing download with its original link and selection.

  ` + resumecommand.ListSynopsis + `
      List destination-owned incomplete, resumable, cleanup-pending, and attention state.
      Locally ambiguous children are reported as item-blocked.

  ` + resumecommand.DiscardSynopsis + `
      Re-list and exactly confirm one operation on a terminal before removing its .windshare-tmp/<op>/ scratch directory.
      Published and unrelated files in the destination are always preserved.

  ` + versionSynopsis + `
  ` + helpSynopsis + `
`

// App 是一次 CLI 调用的执行环境;字段即全部外部依赖。
type App struct {
	Stdout io.Writer
	Stderr io.Writer
	Stdin  io.Reader

	terminal             terminalOutputState
	clock                commandClock
	terminalCapabilities terminalCapabilityProvider
	terminalCellWidth    terminalCellWidthFunc
	openUserTrace        userTraceOpener
	buildInfo            func() buildinfo.Info

	receiverRecoveryOptions engine.ReceiveRecoverySettings
	receiverPeerFactory     func() (engine.ReceivePeerStarter, error)
	receiverDial            func(context.Context, engine.ReceiveDialRequest) (engine.ReceiveConnection, error)
	application             *engine.Engine
	engineConfig            engine.Config
	getOutputFactory        engine.OutputFactory
	networkSetup            *platformsetup.Service
	loadShareConfig         func() (relayconfig.Config, error)
	saveShareConfig         func(relayconfig.Config) error
	openBrowser             func(context.Context, string) error
	loadNetwork             func() (*networkconfig.Config, error)
}

// Main 是 os 进程入口的接线:真实标准流 + 终止信号取消(Ctrl-C、SIGTERM、
// SIGHUP 都是"停止分享"/"中断下载"语义,§6.9)。
func Main() int {
	app := &App{
		engineConfig:    engine.Config{SleepInhibitor: powerinhibit.New()},
		Stdout:          os.Stdout,
		Stderr:          os.Stderr,
		Stdin:           os.Stdin,
		networkSetup:    platformsetup.New(),
		loadShareConfig: relayconfig.Load,
		saveShareConfig: relayconfig.Save,
		openBrowser:     openRelayBrowser,
		loadNetwork:     loadBuiltinNetwork,
	}
	interrupts := make(chan os.Signal, interruptSignalBuffer)
	defer notifyTerminationSignals(interrupts, signal.Ignored)()
	app.engineConfig.RelaySetup.Store = relaysetup.FileStore{Settings: relayconfig.FileStore{}}
	code := runCLIWithInterruptEscalation(
		interrupts,
		os.Exit,
		func(ctx context.Context) int { return app.Run(ctx, os.Args[1:]) },
	)
	app.closeTerminalOutput()
	return code
}

func loadBuiltinNetwork() (*networkconfig.Config, error) {
	configPath, err := relayconfig.Path()
	// Keep non-config commands (get, resume) runnable when WINDSHARE_CONFIG_FILE
	// is empty; account persistence binds to UnavailableStore so account commands
	// fail with ErrEmptyConfigFileEnv (ExitUsage) instead of using MemoryStore.
	switch {
	case errors.Is(err, relayconfig.ErrEmptyConfigFileEnv):
		return builtinnetwork.ConfigWithUnavailableSettings(err)
	case err != nil:
		return nil, err
	default:
		return builtinnetwork.Config(configPath)
	}
}

// Run dispatches top-level commands. Every command parses arguments and answers
// help requests before acquiring transfer-engine or OS authority.
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.usage()
		return ExitUsage
	}
	if command.IsHelpFlag(args[0]) {
		a.usage()
		return ExitOK
	}
	if args[0] == "help" {
		return a.topLevelHelpGroup().Resolve(command.HelpArgs{Args: args[1:]}).Int()
	}
	if command.IsVersionFlag(args[0]) {
		return a.runVersion(args[1:])
	}
	target, ok := a.lookupCommand(args[0])
	if !ok {
		return a.unknownCommand(args[0])
	}
	return target.run(ctx, args[1:])
}

type topLevelCommand struct {
	run  func(ctx context.Context, args []string) int
	help command.HelpTarget
}

// lookupCommand is the single command table shared by normal execution and
// "wind help <command>" so help routing can never drift from command dispatch.
// Each entry's HelpTarget renders help directly without entering execution paths.
func (a *App) lookupCommand(name string) (topLevelCommand, bool) {
	switch name {
	case "share", "s":
		return topLevelCommand{
			run: a.runShare,
			help: command.HelpTarget{Show: func() command.ExitCode {
				_, outcome := a.parseShareRequest([]string{"--help"})
				return command.ExitCode(outcome.exitCode())
			}},
		}, true
	case "get":
		return topLevelCommand{
			run: a.runGet,
			help: command.HelpTarget{Show: func() command.ExitCode {
				_, outcome := a.parseReceiveRequest(context.Background(), receiveGet, []string{"--help"})
				return command.ExitCode(outcome.exitCode())
			}},
		}, true
	case "relay":
		return topLevelCommand{
			run:  a.runRelay,
			help: command.HelpTarget{Subhelp: a.relayHelpGroup().Resolve},
		}, true
	case "account":
		return topLevelCommand{
			run: a.runAccount,
			help: command.HelpTarget{Subhelp: func(args command.HelpArgs) command.ExitCode {
				return accountcommand.Help(args, a.stderrLines())
			}},
		}, true
	case "config":
		return topLevelCommand{
			run: a.runConfig,
			help: command.HelpTarget{Subhelp: func(args command.HelpArgs) command.ExitCode {
				return configcommand.Help(args, a.stderrLines())
			}},
		}, true
	case "doctor", "setup":
		return topLevelCommand{
			run: func(ctx context.Context, args []string) int {
				return a.runNetwork(ctx, name, args)
			},
			help: command.HelpTarget{Subhelp: func(args command.HelpArgs) command.ExitCode {
				return networkcommand.Help(name, args, a.stderrLines())
			}},
		}, true
	case "resume":
		return topLevelCommand{
			run:  a.runResume,
			help: command.HelpTarget{Subhelp: a.resumeHelpGroup().Resolve},
		}, true
	case "version":
		return topLevelCommand{
			run: func(_ context.Context, args []string) int {
				return a.runVersion(args)
			},
			help: command.HelpTarget{Show: func() command.ExitCode {
				a.writeVersionUsage()
				return command.ExitOK
			}},
		}, true
	default:
		return topLevelCommand{}, false
	}
}

func (a *App) unknownCommand(name string) int {
	a.writeCompleteLine("%s: unknown command %q", command.Name, command.RedactCommandToken(name))
	a.usage()
	return ExitUsage
}

func (a *App) topLevelHelpGroup() command.HelpGroup {
	return command.HelpGroup{
		Label:     "help",
		WriteSelf: a.usage,
		Lookup: func(topic string) (command.HelpTarget, bool) {
			target, ok := a.lookupCommand(topic)
			return target.help, ok
		},
		Unknown: func(topic string) {
			a.unknownCommand(topic)
		},
		WriteError: func(message string) {
			a.writeCompleteLine("%s", message)
		},
	}
}

func (a *App) writeVersionUsage() {
	a.writeCompleteLine("Usage: %s", versionSynopsis)
}

func (a *App) runVersion(args []string) int {
	flags := command.NewFlagSet("version")
	if err := command.ParseNoPositionals(flags, args); err != nil {
		if errors.Is(err, command.ErrHelp) {
			a.writeVersionUsage()
			return ExitOK
		}
		a.writeCompleteLine("version: %v", err)
		return command.ParseExitCode(err).Int()
	}
	if err := command.WriteOutputLine(a.Stdout, a.resolveBuildInfo().FormatLine(command.Name)); err != nil {
		a.writeCompleteLine("version: %v", err)
		return ExitFailure
	}
	return ExitOK
}

func (a *App) resolveBuildInfo() buildinfo.Info {
	if a.buildInfo != nil {
		return a.buildInfo()
	}
	return buildinfo.Current()
}

func (a *App) runNetwork(ctx context.Context, cmd string, args []string) int {
	service := a.networkSetup
	if service == nil {
		service = platformsetup.New()
	}
	runner := networkcommand.Runner{
		Service:    service,
		Output:     a.stderrLines(),
		JSONOutput: a.Stdout,
		Interactive: func() bool {
			return networkcommand.IsInteractive(a.Stdin, a.Stderr)
		},
	}
	return runner.Run(ctx, cmd, args).Int()
}

func (a *App) runConfig(ctx context.Context, args []string) int {
	output := a.stderrLines()
	runner := configcommand.Runner{
		Input:        a.Stdin,
		Output:       output,
		TraceHandler: output.jsonHandler(),
		Save:         a.saveShareConfig,
	}
	return runner.Run(ctx, args).Int()
}

func (a *App) runAccount(ctx context.Context, args []string) int {
	request, exit, ready := accountcommand.Parse(args, a.stderrLines())
	if !ready {
		return exit.Int()
	}
	service, closeService, err := a.ensureAccountService()
	if err != nil {
		if errors.Is(err, relayconfig.ErrEmptyConfigFileEnv) {
			a.writeCompleteLine("account: %s", relayconfig.ErrEmptyConfigFileEnv)
			return ExitUsage
		}
		a.writeCompleteLine("account: %v", err)
		return ExitFailure
	}
	defer closeService()
	runner := accountcommand.Runner{Input: a.Stdin, Output: a.stderrLines(), JSONOutput: a.Stdout}
	if service != nil {
		runner.Service = service
	}
	return runner.Execute(ctx, request).Int()
}

// ensureAccountService resolves the official account service without starting
// the transfer engine, directory refreshers, frontend probes, or OS network
// watchers that account subcommands do not use.
func (a *App) ensureAccountService() (*account.Service, func(), error) {
	if a.application != nil {
		service := a.application.Accounts()
		if err := accountEmptyConfigEnvError(service); err != nil {
			return nil, nil, err
		}
		return service, func() {}, nil
	}
	network, err := a.ensureNetwork()
	if err != nil {
		return nil, nil, err
	}
	if network == nil || network.Authority == nil {
		return nil, func() {}, nil
	}
	if err := emptyConfigStoreError(network.Authority.Store); err != nil {
		return nil, nil, err
	}
	authority := *network.Authority
	if authority.Now == nil {
		switch {
		case a.engineConfig.Clock != nil:
			authority.Now = a.engineConfig.Clock.Now
		case a.clock != nil:
			authority.Now = a.clock.Now
		}
	}
	if !authority.Diagnostics.Enabled() && a.engineConfig.Diagnostics.Enabled() {
		authority.Diagnostics = a.engineConfig.Diagnostics
	}
	service, err := account.New(authority)
	if err != nil {
		return nil, nil, err
	}
	if err := accountEmptyConfigEnvError(service); err != nil {
		service.Close()
		return nil, nil, err
	}
	return service, service.Close, nil
}

func emptyConfigStoreError(store account.Store) error {
	switch unavailable := store.(type) {
	case account.UnavailableStore:
		if errors.Is(unavailable.Err, relayconfig.ErrEmptyConfigFileEnv) {
			return relayconfig.ErrEmptyConfigFileEnv
		}
	case *account.UnavailableStore:
		if unavailable != nil && errors.Is(unavailable.Err, relayconfig.ErrEmptyConfigFileEnv) {
			return relayconfig.ErrEmptyConfigFileEnv
		}
	}
	return nil
}

func accountEmptyConfigEnvError(service *account.Service) error {
	if service == nil {
		return nil
	}
	if snapshot, _ := service.Snapshot(); errors.Is(snapshot.StorageErr, relayconfig.ErrEmptyConfigFileEnv) {
		return relayconfig.ErrEmptyConfigFileEnv
	}
	return nil
}

// ensureApplication constructs a command-scoped engine after flags and trace
// streams are parsed so startup directory and frontend checks enter the trace.
// The returned closer is idempotent and must run before commandRuntime.Close
// seals the diagnostic stream.
func (a *App) ensureApplication(diagnosticSink diagnostics.Sink) (func() error, error) {
	if a.application != nil {
		return func() error { return nil }, nil
	}
	application, err := a.newApplication(diagnosticSink)
	if err != nil {
		a.writeCompleteLine("%s: initialize application: %v", command.Name, err)
		return nil, err
	}
	a.application = application
	var (
		closeOnce sync.Once
		closeErr  error
	)
	return func() error {
		closeOnce.Do(func() {
			closeErr = application.Close(context.Background())
			a.application = nil
		})
		return closeErr
	}, nil
}

// closeCommandApplication settles a command-scoped engine for subcommands
// without a commandRuntime (relay, resume list/discard).
func (a *App) closeCommandApplication(closeApp func() error, code *int) {
	if err := closeApp(); err != nil {
		a.writeCompleteLine("%s: close application: %v", command.Name, err)
		if code != nil && *code == ExitOK {
			*code = ExitFailure
		}
	}
}

// observedApplicationClose wraps an engine closer for share/get so shutdown
// runs at most once, writes concrete close details to stderr before
// commandRuntime renders the final panel, and still fires via defer on early
// error returns.
type observedApplicationClose struct {
	app      *App
	closeApp func() error
	once     sync.Once
	closeErr error
}

func (a *App) newObservedApplicationClose(closeApp func() error) *observedApplicationClose {
	return &observedApplicationClose{app: a, closeApp: closeApp}
}

func (c *observedApplicationClose) Close() error {
	return c.CloseFiltered(nil)
}

func (c *observedApplicationClose) CloseFiltered(suppress func(error) bool) error {
	c.once.Do(func() {
		c.closeErr = c.closeApp()
		if c.closeErr != nil && (suppress == nil || !suppress(c.closeErr)) {
			c.app.writeCompleteLine("%s: close application: %v", command.Name, c.closeErr)
		}
	})
	return c.closeErr
}

// observeApplicationClose wraps an engine closer for share/get so shutdown runs
// at most once, writes concrete close details to stderr before commandRuntime
// renders the final panel, and still fires via defer on early error returns.
func (a *App) observeApplicationClose(closeApp func() error) func() error {
	return a.newObservedApplicationClose(closeApp).Close
}

type engineCommandClock struct{ commandClock }

func (c engineCommandClock) NewTicker(d time.Duration) engine.ReceiveTicker {
	return c.commandClock.NewTicker(d)
}
func (c engineCommandClock) Wait(ctx context.Context, delay time.Duration, wake <-chan struct{}) error {
	timer := c.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
	case <-timer.C():
	}
	return nil
}

// ensureNetwork resolves the compiled-in network trust lazily so help, version,
// usage errors, and host-local commands succeed without user-config environment
// variables or embedded manifest verification overhead.
func (a *App) ensureNetwork() (*networkconfig.Config, error) {
	if a.engineConfig.Network != nil {
		return a.engineConfig.Network, nil
	}
	if a.loadNetwork == nil {
		return nil, nil
	}
	network, err := a.loadNetwork()
	if err != nil {
		return nil, err
	}
	if network != nil {
		network.CommunityPaused = func() {
			a.writeCompleteLine("Community nodes are paused because contribution is disabled on all your native relays.")
		}
		a.engineConfig.Network = network
	}
	return network, nil
}

func (a *App) newApplication(diagnosticSink diagnostics.Sink) (*engine.Engine, error) {
	network, err := a.ensureNetwork()
	if err != nil {
		return nil, err
	}
	config := a.engineConfig
	config.Network = network
	if diagnosticSink.Enabled() {
		config.Diagnostics = diagnosticSink
	}
	if config.Clock == nil && a.clock != nil {
		config.Clock = engineCommandClock{a.clock}
	}
	config.Receive = a.receiveDependencies()
	return engine.New(config)
}

func (a *App) usage() {
	a.stderrLines().WriteLines(usageText)
}

// writeCompleteLine commits exactly one line outside a command event runtime.
// Static multi-line blocks such as usage text belong on stderrLines().WriteLines.
func (a *App) writeCompleteLine(format string, args ...any) {
	a.stderrLines().writeLine(fmt.Sprintf(format, args...))
}

// stderrLines keeps record boundaries explicit while TerminalCanvas coordinates
// every insertion with the active command progress row.
func (a *App) stderrLines() canvasLineOutput {
	return canvasLineOutput{canvas: a.terminalOutput().canvas}
}

type requestParseOutcome uint8

const (
	requestParseReady requestParseOutcome = iota
	requestParseHelp
	requestParseUsageFailure
	requestParseCancelled
	requestParseInternalFailure
)

func (outcome requestParseOutcome) exitCode() int {
	switch outcome {
	case requestParseReady, requestParseHelp:
		return ExitOK
	case requestParseUsageFailure:
		return ExitUsage
	case requestParseCancelled, requestParseInternalFailure:
		return ExitFailure
	default:
		return ExitFailure
	}
}

func (a *App) projectFlagParse(
	name string,
	fs *flag.FlagSet,
	synopsis string,
	err error,
) requestParseOutcome {
	if err == nil {
		return requestParseReady
	}
	if errors.Is(err, command.ErrHelp) {
		command.WriteFlagHelp(a.stderrLines(), fs, synopsis)
		return requestParseHelp
	}
	a.writeCompleteLine("%s: %v", name, err)
	if errors.Is(err, command.ErrInternal) {
		return requestParseInternalFailure
	}
	return requestParseUsageFailure
}
