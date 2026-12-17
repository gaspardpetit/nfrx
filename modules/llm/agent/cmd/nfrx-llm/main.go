package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gaspardpetit/nfrx/core/logx"
	aconfig "github.com/gaspardpetit/nfrx/modules/llm/agent/internal/config"
	"github.com/gaspardpetit/nfrx/modules/llm/agent/internal/ollama"
	openaiclient "github.com/gaspardpetit/nfrx/modules/llm/agent/internal/openai"
	wp "github.com/gaspardpetit/nfrx/sdk/base/agent/workerproxy"
	"strconv"
)

var (
	version   = "dev"
	buildSHA  = "unknown"
	buildDate = "unknown"
)

func binaryName() string {
	b := filepath.Base(os.Args[0])
	if strings.HasPrefix(b, "nfrx-") {
		return strings.TrimPrefix(b, "nfrx-")
	}
	return b
}

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	var cfg aconfig.WorkerConfig
	cfg.BindFlags()
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "nfrx-%s version=%s sha=%s date=%s\n\n", binaryName(), version, buildSHA, buildDate)
		flag.PrintDefaults()
	}
	cliOverrides := captureCLIOverrides(os.Args[1:])
	flag.Parse()
	if *showVersion {
		fmt.Printf("nfrx-%s version=%s sha=%s date=%s\n", binaryName(), version, buildSHA, buildDate)
		return
	}

	if cfg.ConfigFile != "" {
		if err := cfg.LoadFile(cfg.ConfigFile); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				logx.Log.Fatal().Err(err).Str("path", cfg.ConfigFile).Msg("load config")
			}
		} else {
			flag.CommandLine.Visit(func(f *flag.Flag) {
				if value, ok := cliOverrides[f.Name]; ok {
					if err := f.Value.Set(value); err != nil {
						logx.Log.Fatal().Err(err).Str("flag", f.Name).Msg("restore cli flag")
					}
				}
			})
		}
	}
	logx.Configure(cfg.LogLevel)

	wp.SetBuildInfo(version, buildSHA, buildDate)

	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range sigCh {
			if wp.IsDraining() || cfg.DrainTimeout == 0 {
				logx.Log.Warn().Msg("termination requested")
				wp.SetState("terminating")
				cancel()
				return
			}
			wp.StartDrain()
			if cfg.DrainTimeout > 0 {
				logx.Log.Info().Dur("timeout", cfg.DrainTimeout).Msg("draining; send SIGTERM again to terminate immediately")
				go func(d time.Duration) {
					time.Sleep(d)
					if wp.IsDraining() {
						logx.Log.Warn().Msg("drain timeout exceeded; terminating")
						wp.SetState("terminating")
						cancel()
					}
				}(cfg.DrainTimeout)
			} else {
				logx.Log.Info().Msg("draining; send SIGTERM again to terminate immediately")
			}
		}
	}()

	log := logx.Log.Info().Str("client_name", cfg.ClientName)
	if cfg.ClientKey != "" {
		log = log.Bool("auth", true)
	}
	log.Msg("worker starting")
	// Bridge LLM config to the generic worker-proxy runner with a custom probe
	// that discovers models based on the configured API style.
	normalizedBase := normalizeBase(cfg.CompletionBaseURL)
	var probe wp.ProbeFunc
	switch strings.ToLower(cfg.APIStyle) {
	case "", "openai":
		modelsURL := normalizedBase + "/models"
		client := openaiclient.New(normalizedBase, cfg.CompletionAPIKey)
		probe = func(pctx context.Context) (wp.ProbeResult, error) {
			models, err := client.Models(pctx)
			if err != nil {
				return wp.ProbeResult{Ready: false}, fmt.Errorf("probe %s: %w", modelsURL, err)
			}
			return wp.ProbeResult{Ready: true, Models: models, MaxConcurrency: cfg.MaxConcurrency}, nil
		}
	case "ollama":
		base := parentBase(normalizedBase)
		tagsURL := base + "/api/tags"
		client := ollama.New(base)
		probe = func(pctx context.Context) (wp.ProbeResult, error) {
			models, err := client.Health(pctx)
			if err != nil {
				return wp.ProbeResult{Ready: false}, fmt.Errorf("probe %s: %w", tagsURL, err)
			}
			return wp.ProbeResult{Ready: true, Models: models, MaxConcurrency: cfg.MaxConcurrency}, nil
		}
	default:
		logx.Log.Warn().Str("api_style", cfg.APIStyle).Msg("unknown api style; defaulting to openai")
		modelsURL := normalizedBase + "/models"
		client := openaiclient.New(normalizedBase, cfg.CompletionAPIKey)
		probe = func(pctx context.Context) (wp.ProbeResult, error) {
			models, err := client.Models(pctx)
			if err != nil {
				return wp.ProbeResult{Ready: false}, fmt.Errorf("probe %s: %w", modelsURL, err)
			}
			return wp.ProbeResult{Ready: true, Models: models, MaxConcurrency: cfg.MaxConcurrency}, nil
		}
	}
	agentCfg := map[string]string{}
	if cfg.EmbeddingBatchSize > 0 {
		agentCfg["embedding_batch_size"] = strconv.Itoa(cfg.EmbeddingBatchSize)
	}
	for k, v := range backendAgentConfig(backendInfoFromOverride(cfg.CompletionAgentVersion)) {
		agentCfg[k] = v
	}
	gcfg := wp.Config{
		CompletionJobs: true,
		ServerURL:      cfg.ServerURL,
		ClientKey:      cfg.ClientKey,
		BaseURL:        cfg.CompletionBaseURL,
		APIKey:         cfg.CompletionAPIKey,
		ProbeFunc:      probe,
		ProbeInterval:  cfg.ModelPollInterval,
		MaxConcurrency: cfg.MaxConcurrency,
		ClientID:       cfg.ClientID,
		ClientName:     cfg.ClientName,
		StatusAddr:     cfg.StatusAddr,
		MetricsAddr:    cfg.MetricsAddr,
		TokenBasename:  "llm",
		DrainTimeout:   cfg.DrainTimeout,
		RequestTimeout: cfg.RequestTimeout,
		Reconnect:      cfg.Reconnect,
		ConfigFile:     cfg.ConfigFile,
		AgentConfig:    agentCfg,
	}
	if cfg.NormalizeEmbeddingNFC {
		gcfg.TransformBody = normalizeEmbeddingRequest
	}
	hostAgentConfig, heartbeatSampler, err := buildHostTelemetry()
	if err != nil {
		logx.Log.Warn().Err(err).Msg("host telemetry unavailable")
	} else {
		for k, v := range hostAgentConfig {
			gcfg.AgentConfig[k] = v
		}
		gcfg.HeartbeatSampleFunc = heartbeatSampler
	}
	gcfg.ProbeFunc = wrapProbeWithBackendInfo(gcfg.ProbeFunc, normalizedBase, cfg.CompletionAPIKey)
	if err := wp.Run(ctx, gcfg); err != nil {
		logx.Log.Fatal().Err(err).Msg("worker exited")
	}
}

func wrapProbeWithBackendInfo(probe wp.ProbeFunc, baseURL, apiKey string) wp.ProbeFunc {
	if probe == nil {
		return nil
	}
	return func(ctx context.Context) (wp.ProbeResult, error) {
		res, err := probe(ctx)
		if err != nil || !res.Ready {
			return res, err
		}
		if shouldDiscoverBackendInfo(wp.GetAgentConfig()) {
			if cfg := backendAgentConfig(discoverBackendInfo(ctx, baseURL, apiKey)); len(cfg) > 0 {
				res.AgentConfig = cfg
			}
		}
		return res, nil
	}
}

func normalizeBase(raw string) string {
	return strings.TrimRight(raw, "/")
}

func parentBase(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		base := strings.TrimRight(raw, "/")
		if base == "" {
			return base
		}
		if i := strings.LastIndexByte(base, '/'); i > 0 {
			return base[:i]
		}
		return base
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return u.String()
	}
	dir := path.Dir(p)
	if dir == "." {
		dir = ""
	}
	u.Path = dir
	return u.String()
}

func captureCLIOverrides(args []string) map[string]string {
	overrides := map[string]string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if name == "" {
			continue
		}
		var value string
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			value = name[eq+1:]
			name = name[:eq]
		} else {
			if i+1 < len(args) && (len(args[i+1]) == 0 || args[i+1][0] != '-') {
				value = args[i+1]
				i++
			} else {
				value = "true"
			}
		}
		overrides[name] = value
	}
	return overrides
}
