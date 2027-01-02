package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yedamao/wally/internal/agent"
	"github.com/yedamao/wally/internal/agent/subagent"
	"github.com/yedamao/wally/internal/bus"
	"github.com/yedamao/wally/internal/config"
	"github.com/yedamao/wally/internal/cron"
	"github.com/yedamao/wally/internal/heartbeat"
	"github.com/yedamao/wally/internal/imagegen"
	"github.com/yedamao/wally/internal/langfuse"
	"github.com/yedamao/wally/internal/mcp"
	"github.com/yedamao/wally/internal/memory"
	"github.com/yedamao/wally/internal/providers"
	"github.com/yedamao/wally/internal/redact"
	"github.com/yedamao/wally/internal/security"
	"github.com/yedamao/wally/internal/session"
	"github.com/yedamao/wally/internal/skills"
	"github.com/yedamao/wally/internal/tools"
	"github.com/yedamao/wally/internal/tools/browser"
	"github.com/yedamao/wally/internal/tools/builtin"
	"github.com/yedamao/wally/internal/tools/generateimage"
	"github.com/yedamao/wally/internal/tools/message"
)

// commonFlags are the flags of every command that runs the agent.
type commonFlags struct {
	config, workspace string
	verbose           bool
}

func addCommonFlags(fs *flag.FlagSet) *commonFlags {
	f := &commonFlags{}
	fs.StringVar(&f.config, "config", "", "config file (default $WALLY_CONFIG or ~/.wally/config.json; legacy $NANOBOT_GO_CONFIG supported)")
	fs.StringVar(&f.workspace, "workspace", "", "workspace directory (overrides the config)")
	fs.BoolVar(&f.verbose, "verbose", false, "log debug output to stderr")
	return f
}

// loadOptions tune load for a command.
type loadOptions struct {
	// level is the log level without --verbose (which means debug).
	level slog.Level
	// configure applies command flags to the config before it is
	// validated.
	configure func(*config.Config)
}

// langfuseCloseTimeout bounds flushing pending Langfuse spans on exit.
const langfuseCloseTimeout = 5 * time.Second

// setup is what every agent-running command needs.
type setup struct {
	cfg        *config.Config
	configPath string
	ws         *security.Workspace
	provider   providers.Provider
	tracer     *langfuse.Tracer
	redactor   *redact.Redactor
	logger     *slog.Logger
}

// close flushes and closes the Langfuse tracer, if enabled.
func (s *setup) close() error {
	if s == nil || s.tracer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), langfuseCloseTimeout)
	defer cancel()
	if err := s.tracer.Close(ctx); err != nil {
		return fmt.Errorf("close langfuse tracer: %w", err)
	}
	return nil
}

// closeInto closes s and joins any error into *err, for defers.
func (s *setup) closeInto(err *error) {
	*err = errors.Join(*err, s.close())
}

// load reads the config (file, then environment, then flags), creates the
// workspace and builds the provider, optional Langfuse tracer, and logger.
func (a *app) load(f *commonFlags, opts loadOptions) (*setup, error) {
	path, err := config.ResolvePath(f.config, a.getenv)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	cfg.ApplyEnv(a.getenv)
	if f.workspace != "" {
		cfg.Agents.Defaults.Workspace = f.workspace
	}
	if opts.configure != nil {
		opts.configure(cfg)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	wsPath, err := cfg.WorkspacePath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(wsPath, 0o700); err != nil {
		return nil, fmt.Errorf("create workspace: %w", err)
	}
	// Like nanobot, an exec sandbox also confines the file tools: they run
	// in this process, outside the sandbox, and could otherwise read the
	// config directory the sandbox hides.
	ws, err := security.NewWorkspace(wsPath, cfg.Tools.RestrictToWorkspace || cfg.Tools.Exec.Sandbox != "")
	if err != nil {
		return nil, err
	}
	for _, ap := range cfg.Tools.AllowedPaths {
		if err := ws.AddAllowedPath(ap.Path, ap.EffectiveMode() == "ro"); err != nil {
			return nil, fmt.Errorf("tools.allowedPaths: %w", err)
		}
	}
	level := opts.level
	if f.verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(a.stderr, &slog.HandlerOptions{Level: level}))

	var tracer *langfuse.Tracer
	if cfg.Langfuse.Enabled {
		release := cfg.Langfuse.Release
		if release == "" {
			release = version
		}
		tracer, err = langfuse.New(langfuse.Config{
			Host:          cfg.Langfuse.Host,
			PublicKey:     cfg.Langfuse.PublicKey,
			SecretKey:     cfg.Langfuse.SecretKey,
			Environment:   cfg.Langfuse.Environment,
			Release:       release,
			FlushInterval: cfg.Langfuse.FlushInterval(),
			HTTPClient:    a.langfuseHTTPClient,
			Logger:        logger,
		})
		if err != nil {
			return nil, err
		}
	}

	var redactor *redact.Redactor
	if cfg.Redaction.Enabled {
		var configSecrets []string
		if cfg.Redaction.RedactConfigSecrets {
			configSecrets = cfg.CollectSecrets(a.getenv)
		}
		rules := make([]redact.Rule, len(cfg.Redaction.Rules))
		for i, r := range cfg.Redaction.Rules {
			rules[i] = redact.Rule{Name: r.Name, Pattern: r.Pattern, Action: r.EffectiveAction()}
		}
		redactor, err = redact.New(redact.Config{
			Secrets:       cfg.Redaction.Secrets,
			PII:           cfg.Redaction.PII,
			PIITypes:      cfg.Redaction.PIITypes,
			ConfigSecrets: configSecrets,
			Rules:         rules,
		})
		if err != nil {
			if tracer != nil {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				_ = tracer.Close(ctx)
				cancel()
			}
			return nil, err
		}
	}

	wrapProvider := func(p providers.Provider, model string) providers.Provider {
		if tracer != nil {
			p = langfuse.WrapProvider(tracer, p, model, cfg.Agents.Defaults.MaxTokens)
		}
		if redactor != nil {
			p = redact.WrapProvider(p, redactor)
		}
		return p
	}

	var provider providers.Provider
	if a.newProvider != nil {
		provider, err = a.newProvider(cfg)
		if err == nil {
			provider = wrapProvider(provider, cfg.Agents.Defaults.Model)
		}
	} else {
		var pOpts config.ProviderOptions
		if tracer != nil || redactor != nil {
			pOpts.Wrap = func(p providers.Provider, t config.Target) providers.Provider {
				return wrapProvider(p, t.Model)
			}
		}
		provider, _, err = cfg.BuildProvider(pOpts)
	}
	if err != nil {
		if tracer != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = tracer.Close(ctx)
			cancel()
		}
		return nil, err
	}
	return &setup{cfg: cfg, configPath: path, ws: ws, provider: provider, tracer: tracer, redactor: redactor, logger: logger}, nil
}

// runtimeOptions tune buildRuntime for a command.
type runtimeOptions struct {
	loadOptions
	// bus is the loop's bus; nil when turns only go through
	// ProcessDirect.
	bus *bus.MessageBus
	// hooks observe every run.
	hooks agent.Hooks
	// cronDeliver sends the replies of cron jobs run by this process; nil
	// when it runs none.
	cronDeliver cron.DeliverFunc
	// cronNote is appended to the cron tool's add results.
	cronNote string
	// subagentDeliver delivers finished background subagent announcements
	// (defaults to publishing on bus when bus != nil).
	subagentDeliver func(context.Context, subagent.Announcement) error
}

// agentRuntime is the agent as `agent`, `gateway` and `cron run` run
// it: the loaded setup, the tools, sessions, MCP servers, loop and cron
// service.
type agentRuntime struct {
	*setup
	// ssrf is the SSRF policy of web_fetch (tools.ssrfWhitelist), which
	// the channels apply to remote media URLs too.
	ssrf      *security.Policy
	approvals *tools.ApprovalGate
	loop      *agent.Loop
	sessions  *session.Manager
	// mcp is not connected yet: the command connects it before the first
	// turn, so it decides how long to wait and how to report.
	mcp *mcp.Manager
	// cron manages the workspace's jobs; its jobs run through runCronJob.
	cron *cron.Service
	// dream runs the Dream system job.
	dream *memory.Dream
	// heartbeat runs the heartbeat system job.
	heartbeat *heartbeat.Runner
	// channels, when set, returns the running chat channels, the ones the
	// heartbeat may report to; nil (outside the gateway) allows any.
	channels func() []string
	// runBound runs agent-turn jobs.
	runBound cron.RunFunc
	// skills lists the workspace skills and holds which are disabled; the
	// agent's prompt summarizes the enabled ones. Changes are not saved
	// until the gateway sets its persist function.
	skills *skills.Manager
	// recall searches past sessions, history.jsonl and workspace memory
	// files, and backs the WebUI's /ui/memory endpoints.
	recall *memory.Recaller
	// subagents runs isolated background tasks spawned by the spawn tool.
	subagents *subagent.Manager
}

// runCronJob runs one cron job: the Dream or heartbeat system job, or an
// agent turn in the job's chat. System jobs return no reply.
func (rt *agentRuntime) runCronJob(ctx context.Context, job cron.Job) (string, error) {
	switch {
	case job.System() && job.ID == cron.DreamJobID:
		res, err := rt.dream.Run(ctx)
		rt.logger.Info("cron: dream run", "pending", res.Pending, "processed", res.Processed,
			"completed", res.Outcome.Completed, "commit", res.Commit)
		return "", err
	case job.System() && job.ID == cron.HeartbeatJobID:
		res, err := rt.heartbeat.Run(ctx)
		if err == nil && res.Skipped == "" {
			rt.logger.Info("cron: heartbeat run", "notified", res.Notified)
		}
		return "", err
	}
	return rt.runBound(ctx, job)
}

// syncHeartbeatJob registers the heartbeat system job, every
// gateway.heartbeat.intervalS seconds, while the heartbeat is enabled and
// removes it otherwise, like nanobot's gateway startup.
func (rt *agentRuntime) syncHeartbeatJob() (cron.Schedule, bool, error) {
	h := rt.cfg.Gateway.Heartbeat
	if !h.Enabled {
		return cron.Schedule{}, false, rt.cron.RemoveSystemJob(cron.HeartbeatJobID)
	}
	sched := cron.Schedule{Kind: cron.KindEvery, Every: h.Interval()}
	return sched, true, rt.cron.RegisterSystemJob(cron.Job{ID: cron.HeartbeatJobID, Name: "heartbeat", Schedule: sched})
}

// dreamSchedule returns the Dream system job's schedule, if Dream is
// scheduled.
func dreamSchedule(d config.DreamConfig) (cron.Schedule, bool) {
	switch {
	case strings.TrimSpace(d.Cron) != "":
		return cron.Schedule{Kind: cron.KindCron, Expr: strings.TrimSpace(d.Cron)}, true
	case d.IntervalH > 0:
		return cron.Schedule{Kind: cron.KindEvery, Every: time.Duration(d.IntervalH) * time.Hour}, true
	}
	return cron.Schedule{}, false
}

// syncDreamJob registers the Dream system job when Dream is scheduled
// and removes it otherwise, like nanobot's gateway startup.
func (rt *agentRuntime) syncDreamJob() (cron.Schedule, bool, error) {
	sched, ok := dreamSchedule(rt.cfg.Agents.Defaults.Dream)
	if !ok {
		return sched, false, rt.cron.RemoveSystemJob(cron.DreamJobID)
	}
	return sched, true, rt.cron.RegisterSystemJob(cron.Job{ID: cron.DreamJobID, Name: "dream", Schedule: sched})
}

// buildRuntime wires the tools, sessions, MCP servers and agent loop.
// Call close once the loop is done.
func (a *app) buildRuntime(f *commonFlags, opts runtimeOptions) (rt *agentRuntime, err error) {
	s, err := a.load(f, opts.loadOptions)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = s.close()
		}
	}()
	cfg, ws, provider, logger := s.cfg, s.ws, s.provider, s.logger
	ssrf, err := security.NewPolicy(cfg.Tools.SSRFWhitelist)
	if err != nil {
		return nil, err
	}
	var promptApproval tools.ApprovalPromptFunc
	if opts.bus != nil {
		promptApproval = func(ctx context.Context, req tools.ApprovalRequest) error {
			return opts.bus.PublishOutbound(ctx, bus.OutboundMessage{
				Channel:  req.Channel,
				ChatID:   req.ChatID,
				Content:  tools.FormatApprovalPrompt(req),
				Buttons:  tools.ApprovalButtons(req),
				Metadata: req.Metadata,
			})
		}
	}
	approvals := tools.NewApprovalGate(tools.ApprovalPolicy{
		Mode:    cfg.Tools.Approval.EffectiveMode(),
		Tools:   cfg.Tools.Approval.Tools,
		Timeout: time.Duration(cfg.Tools.Approval.EffectiveTimeoutS()) * time.Second,
	}, promptApproval)
	regOpts := []tools.Option{
		tools.WithApprover(approvals),
		tools.WithDeferredMCP(tools.DeferredPolicy{
			Mode:      tools.DeferredMode(cfg.Tools.MCPToolSearch.EffectiveMode()),
			Threshold: cfg.Tools.MCPToolSearch.EffectiveThreshold(),
		}),
	}
	if s.redactor != nil && cfg.Redaction.RedactToolOutputs {
		regOpts = append(regOpts, tools.WithOutputRedactor(s.redactor.RedactSecrets))
	}
	reg := tools.NewRegistry(regOpts...)
	// Search and fetch keys are resolved here and never saved.
	searchKey := cfg.WebSearchAPIKey(a.getenv)
	deepSeekKey := cfg.DeepSeekToolsAPIKey(a.getenv)
	err = builtin.RegisterAll(reg, builtin.Config{
		Workspace: ws,
		Exec: builtin.ExecConfig{
			Disabled:       !cfg.Tools.Exec.Enable,
			Timeout:        time.Duration(cfg.Tools.Exec.Timeout) * time.Second,
			DenyPatterns:   cfg.Tools.Exec.DenyPatterns,
			AllowPatterns:  cfg.Tools.Exec.AllowPatterns,
			AllowEnv:       cfg.Tools.Exec.AllowedEnvKeys,
			Sandbox:        cfg.Tools.Exec.Sandbox,
			SandboxROBinds: cfg.Tools.Exec.SandboxRoBinds,
			SandboxRWBinds: cfg.Tools.Exec.SandboxRwBinds,
		},
		Web: builtin.WebFetchConfig{
			Disabled:       !cfg.Tools.Web.Enable,
			MaxBytes:       cfg.Tools.Web.FetchMaxBytes,
			Policy:         ssrf,
			Provider:       cfg.Tools.Web.Fetch.Provider,
			DeepSeekAPIKey: deepSeekKey,
		},
		Search: builtin.WebSearchConfig{
			Provider:   cfg.Tools.Web.Search.Provider,
			APIKey:     searchKey,
			URL:        cfg.WebSearchBaseURL(a.getenv),
			MaxResults: cfg.Tools.Web.Search.MaxResults,
			Timeout:    time.Duration(cfg.Tools.Web.Search.Timeout) * time.Second,
		},
	})
	if err != nil {
		return nil, err
	}
	if cfg.Tools.Browser.Enable {
		if err := reg.Register(browser.New(browser.Config{Browser: cfg.Tools.Browser, Policy: ssrf, Workspace: ws.Root})); err != nil {
			return nil, err
		}
	}
	rt = &agentRuntime{setup: s, ssrf: ssrf, approvals: approvals}
	rt.cron, err = cron.NewService(cron.ServiceConfig{Store: cron.NewStore(ws.Root), Run: rt.runCronJob, Logger: logger})
	if err != nil {
		return nil, err
	}
	if err := reg.Register(cron.NewTool(rt.cron, cron.ToolConfig{AddNote: opts.cronNote})); err != nil {
		return nil, err
	}
	if err := reg.Register(message.NewTool(opts.bus, ws)); err != nil {
		return nil, err
	}
	if ig := cfg.Tools.ImageGeneration; ig.Enabled {
		pc := cfg.Providers.Get(ig.Provider)
		if pc == nil {
			return nil, fmt.Errorf("tools.imageGeneration.provider %q has no providers entry", ig.Provider)
		}
		gen, err := imagegen.New(ig.Provider, imagegen.Config{
			APIKey:       pc.APIKey,
			APIBase:      pc.APIBase,
			ExtraHeaders: ig.ExtraHeaders,
			ExtraBody:    ig.ExtraBody,
			Policy:       ssrf,
		})
		if err != nil {
			return nil, err
		}
		if pc.APIKey == "" {
			logger.Warn("generate_image: provider has no API key; calls will fail", "provider", ig.Provider)
		}
		if err := reg.Register(generateimage.New(gen, ws, ig)); err != nil {
			return nil, err
		}
	}
	if rt.dream, err = newDream(s, nil); err != nil {
		return nil, err
	}

	d := cfg.Agents.Defaults
	memStore := memory.NewStore(ws.Root)
	var consolidator *memory.Consolidator
	if d.Consolidation.Enable {
		consolidator, err = memory.NewConsolidator(memory.Config{
			Provider:            provider,
			Store:               memStore,
			Temperature:         &d.Temperature,
			ContextWindowTokens: d.ContextWindowTokens,
			ReplyMaxTokens:      d.MaxTokens,
			MaxMessages:         d.MaxHistoryMessages,
			SummaryMaxTokens:    d.Consolidation.SummaryMaxTokens,
			Logger:              logger,
		})
		if err != nil {
			return nil, err
		}
	}
	// Opened last so no earlier failure leaves the database open.
	store, err := session.Open(config.SessionsDir(s.configPath), ws.Root)
	if err != nil {
		return nil, err
	}
	sessions := session.NewManager(store)
	rt.recall = memory.NewRecaller(ws.Root, memStore, sessions)
	if err := reg.Register(memory.NewRecallTool(rt.recall)); err != nil {
		sessions.Close()
		return nil, err
	}
	rt.skills = skills.NewManager(ws.Root, d.DisabledSkills)
	var resolveProvider func(providerName, model string) (providers.Provider, string, error)
	if a.newProvider == nil {
		var pOpts config.ProviderOptions
		if s.tracer != nil || s.redactor != nil {
			pOpts.Wrap = func(p providers.Provider, t config.Target) providers.Provider {
				if s.tracer != nil {
					p = langfuse.WrapProvider(s.tracer, p, t.Model, cfg.Agents.Defaults.MaxTokens)
				}
				if s.redactor != nil {
					p = redact.WrapProvider(p, s.redactor)
				}
				return p
			}
		}
		var cacheMu sync.Mutex
		type cached struct {
			p     providers.Provider
			model string
		}
		cache := map[string]cached{}
		resolveProvider = func(providerName, model string) (providers.Provider, string, error) {
			key := providerName + "\x00" + model
			cacheMu.Lock()
			if hit, ok := cache[key]; ok {
				cacheMu.Unlock()
				return hit.p, hit.model, nil
			}
			cacheMu.Unlock()
			p, target, err := cfg.BuildProviderFor(providerName, model, pOpts)
			if err != nil {
				return nil, "", err
			}
			cacheMu.Lock()
			cache[key] = cached{p: p, model: target.Model}
			cacheMu.Unlock()
			return p, target.Model, nil
		}
	}
	ctxBuilder := agent.NewContextBuilder(ws.Root).
		WithAllowedPaths(ws.AllowedPaths).
		WithSkills(rt.skills.Summary).
		WithDeferredTools(reg.DeferredSummary)
	privacyNote := ""
	if s.redactor != nil && s.redactor.HasVault() {
		privacyNote = redact.PrivacyPromptNote
		ctxBuilder.WithPrivacyNote(privacyNote)
	}
	loop, err := agent.NewLoop(agent.LoopConfig{
		Bus:                 opts.bus,
		Provider:            provider,
		ResolveProvider:     resolveProvider,
		Tools:               reg,
		Sessions:            sessions,
		Context:             ctxBuilder,
		MaxIterations:       d.MaxToolIterations,
		MaxTokens:           d.MaxTokens,
		Temperature:         &d.Temperature,
		MaxHistoryMessages:  d.MaxHistoryMessages,
		ContextWindowTokens: d.ContextWindowTokens,
		Consolidator:        consolidator,
		Hooks:               opts.hooks,
		Approvals:           approvals,
		Tracer:              s.tracer,
		Logger:              logger,
	})
	if err != nil {
		sessions.Close()
		return nil, err
	}
	// MCP tools join reg once the caller connects the servers; the loop
	// reads the registry on every request.
	rt.loop = loop
	rt.sessions = sessions
	subIter := subagent.DefaultMaxIterations
	if d.MaxToolIterations > 0 && d.MaxToolIterations < subIter {
		subIter = d.MaxToolIterations
	}
	subDeliver := opts.subagentDeliver
	if subDeliver == nil && opts.bus != nil {
		subDeliver = func(ctx context.Context, ann subagent.Announcement) error {
			if ann.Channel == "" || ann.ChatID == "" {
				return nil
			}
			return opts.bus.PublishOutbound(ctx, bus.OutboundMessage{
				Channel:  ann.Channel,
				ChatID:   ann.ChatID,
				Content:  ann.Text,
				Metadata: ann.Metadata,
			})
		}
	}
	rt.subagents, err = subagent.NewManager(subagent.Config{
		Provider:      provider,
		Tools:         reg,
		Workspace:     ws.Root,
		AllowedPaths:  ws.AllowedPaths,
		PrivacyNote:   privacyNote,
		MaxIterations: subIter,
		MaxTokens:     d.MaxTokens,
		Temperature:   &d.Temperature,
		Tracer:        s.tracer,
		Logger:        logger,
		Announce: func(ctx context.Context, ann subagent.Announcement) error {
			var recErr error
			if ann.Task.SessionKey != "" {
				recErr = loop.Record(ctx, ann.Task.SessionKey, providers.Message{
					Role:    providers.RoleAssistant,
					Content: ann.Text,
				})
			}
			var delErr error
			if subDeliver != nil {
				delErr = subDeliver(ctx, ann)
			}
			return errors.Join(recErr, delErr)
		},
	})
	if err != nil {
		sessions.Close()
		return nil, err
	}
	if err := reg.Register(subagent.NewTool(rt.subagents)); err != nil {
		rt.subagents.Close()
		sessions.Close()
		return nil, err
	}
	// The MCP servers share web_fetch's policy, so a whitelist change
	// applied to it reaches them too.
	rt.mcp = a.newMCP(cfg, reg, logger, f.verbose, mcp.WithOAuthStore(mcpOAuthStore(s.configPath, logger)), mcp.WithSSRFPolicy(ssrf))
	deliver := opts.cronDeliver
	if deliver == nil {
		deliver = func(context.Context, bus.OutboundMessage) error {
			return errors.New("no chat channels run in this process")
		}
	}
	rt.runBound = cron.BoundRunner(func(ctx context.Context, msg bus.InboundMessage) (string, bool, error) {
		r, err := loop.Process(ctx, msg)
		return r.Content, r.Delivered, err
	}, deliver)
	rt.heartbeat = heartbeat.New(heartbeat.Config{
		Workspace: ws.Root,
		Provider:  provider,
		Sessions:  sessions.List,
		Channels: func() []string {
			if rt.channels == nil {
				return nil
			}
			return rt.channels()
		},
		Turn: loop.ProcessMessage,
		// Outside the gateway (cron run) results are printed, not sent, so
		// they stay out of the chat's history.
		Record: func(ctx context.Context, key string, msgs ...providers.Message) error {
			if rt.channels == nil {
				return nil
			}
			return loop.Record(ctx, key, msgs...)
		},
		Deliver: deliver,
		Tracer:  s.tracer,
		Logger:  logger,
	})
	return rt, nil
}

// close releases the runtime in reverse order of use: it stops background
// subagents, waits for the loop's turns and consolidation, stops the MCP
// servers, then closes the session store and flushes Langfuse traces.
func (rt *agentRuntime) close() error {
	if rt.subagents != nil {
		rt.subagents.Close()
	}
	rt.loop.Wait()
	rt.mcp.Close()
	var err error
	if closeErr := rt.sessions.Close(); closeErr != nil {
		err = fmt.Errorf("close sessions: %w", closeErr)
	}
	return errors.Join(err, rt.setup.close())
}

// closeInto closes rt and joins any error into *err, for defers.
func (rt *agentRuntime) closeInto(err *error) {
	*err = errors.Join(*err, rt.close())
}
