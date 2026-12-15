package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	porkbun "github.com/kjaleshire/external-dns-porkbun-webhook/provider"
	"github.com/oklog/run"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/version"
	"github.com/prometheus/exporter-toolkit/web"
	webhook "sigs.k8s.io/external-dns/provider/webhook/api"
)

var (
	logFormat         = kingpin.Flag("log-format", "The format in which log messages are printed (default: text, options: logfmt, json)").Default("logfmt").Envar("PORKBUN_LOG_FORMAT").String()
	logLevel          = kingpin.Flag("log-level", "Set the level of logging. (default: info, options: panic, debug, info, warning, error, fatal)").Default("info").Envar("PORKBUN_LOG_LEVEL").String()
	listenAddr        = kingpin.Flag("listen-address", "The address this plugin listens on").Default(":8888").Envar("PORKBUN_LISTEN_ADDRESS").String()
	metricsListenAddr = kingpin.Flag("metrics-listen-address", "The address this plugin provides metrics on").Default(":8080").Envar("PORKBUN_METRICS_LISTEN_ADDRESS").String()
	tlsConfig         = kingpin.Flag("tls-config", "Path to TLS config file.").Envar("PORKBUN_TLS_CONFIG").Default("").String()

	domainFilter = kingpin.Flag("domain-filter", "Limit possible target zones by a domain suffix; specify multiple times for multiple domains").Required().Envar("PORKBUN_DOMAIN_FILTER").Strings()
	dryRun       = kingpin.Flag("dry-run", "Run without connecting to Porkbun's API").Default("false").Envar("PORKBUN_DRY_RUN").Bool()
	apiKey       = kingpin.Flag("porkbun-api-key", "The API key to connect to Porkbun's API").Required().Envar("PORKBUN_API_KEY").String()
	apiSecret    = kingpin.Flag("porkbun-secret-key", "The API secret to connect to Porkbun's API").Required().Envar("PORKBUN_SECRET_KEY").String()
)

func main() {

	kingpin.Version(version.Info())
	kingpin.Parse()

	logger := newLogger(*logFormat, *logLevel)
	logger.Info("starting external-dns Porkbun webhook plugin", "version", version.Version, "revision", version.Revision)

	// version.NewCollector was removed from prometheus/common; register an
	// equivalent build info collector directly to keep the metric unchanged.
	prometheus.DefaultRegisterer.MustRegister(prometheus.NewGaugeFunc(
		prometheus.GaugeOpts{
			Namespace: "external_dns_porkbun",
			Name:      "build_info",
			Help:      "A metric with a constant '1' value labeled by version, revision, branch, goversion from which external_dns_porkbun was built, and the goos and goarch for the build.",
			ConstLabels: prometheus.Labels{
				"version":   version.Version,
				"revision":  version.GetRevision(),
				"branch":    version.Branch,
				"goversion": version.GoVersion,
				"goos":      version.GoOS,
				"goarch":    version.GoArch,
				"tags":      version.GetTags(),
			},
		},
		func() float64 { return 1 },
	))

	metricsMux := buildMetricsServer(prometheus.DefaultGatherer, logger)
	metricsServer := http.Server{
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second}

	metricsFlags := web.FlagConfig{
		WebListenAddresses: &[]string{*metricsListenAddr},
		WebSystemdSocket:   new(bool),
		WebConfigFile:      tlsConfig,
	}

	webhookMux, err := buildWebhookServer(logger)
	if err != nil {
		logger.Error("Failed to create provider", "error", err)
		os.Exit(1)
	}
	webhookServer := http.Server{
		Handler:           webhookMux,
		ReadHeaderTimeout: 5 * time.Second}

	webhookFlags := web.FlagConfig{
		WebListenAddresses: &[]string{*listenAddr},
		WebSystemdSocket:   new(bool),
		WebConfigFile:      tlsConfig,
	}

	var g run.Group

	// Run Metrics server
	{
		g.Add(func() error {
			logger.Info("Started external-dns-porkbun-webhook metrics server", "address", *metricsListenAddr)
			return web.ListenAndServe(&metricsServer, &metricsFlags, logger)
		}, func(error) {
			ctxShutDown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = metricsServer.Shutdown(ctxShutDown)
		})
	}
	// Run webhook API server
	{
		g.Add(func() error {
			logger.Info("Started external-dns-porkbun-webhook webhook server", "address", *listenAddr)
			return web.ListenAndServe(&webhookServer, &webhookFlags, logger)
		}, func(error) {
			ctxShutDown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = webhookServer.Shutdown(ctxShutDown)
		})
	}

	if err := g.Run(); err != nil {
		logger.Error("run server group error", "error", err)
		os.Exit(1)
	}

}

// newLogger creates a slog.Logger writing to stderr in the given format
// (logfmt or json) and filters messages below the given level.
func newLogger(format string, level string) *slog.Logger {
	handlerOpts := &slog.HandlerOptions{
		Level:     parseLogLevel(level),
		AddSource: true,
	}

	var handler slog.Handler
	switch format {
	case "json":
		handler = slog.NewJSONHandler(os.Stderr, handlerOpts)
	case "logfmt":
		handler = slog.NewTextHandler(os.Stderr, handlerOpts)
	default:
		fmt.Printf("Error: Unknown log format: %s\n", format)
		os.Exit(1)
	}

	return slog.New(handler)
}

// parseLogLevel maps the supported log level names to slog levels.
// panic and fatal are mapped to error since slog has no dedicated levels
// for them; the process exits on fatal errors regardless.
func parseLogLevel(level string) slog.Level {
	switch strings.ToLower(level) {
	case "debug":
		return slog.LevelDebug
	case "warning":
		return slog.LevelWarn
	case "error", "panic", "fatal":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func buildMetricsServer(registry prometheus.Gatherer, logger *slog.Logger) *http.ServeMux {
	mux := http.NewServeMux()

	var healthzPath = "/healthz"
	var metricsPath = "/metrics"
	// var rootPath = "/"

	// Add healthzPath
	mux.HandleFunc(healthzPath, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(http.StatusText(http.StatusOK)))
	})

	// Add metricsPath
	mux.Handle(metricsPath, promhttp.HandlerFor(
		registry,
		promhttp.HandlerOpts{
			EnableOpenMetrics: true,
		}))

	// Add index
	// landingConfig := web.LandingConfig{
	// 	Name:        "external-dns-porkbun-webhook",
	// 	Description: "external-dns webhook provider for Porkbun",
	// 	Version:     version.Info(),
	// 	Links: []web.LandingLinks{
	// 		{
	// 			Address: metricsPath,
	// 			Text:    "Metrics",
	// 		},
	// 	},
	// }
	// landingPage, err := web.NewLandingPage(landingConfig)
	// if err != nil {
	// 	logger.Error("failed to create landing page", "error", err)
	// }
	// mux.Handle(rootPath, landingPage)

	return mux
}

func buildWebhookServer(logger *slog.Logger) (*http.ServeMux, error) {
	mux := http.NewServeMux()

	var rootPath = "/"
	var recordsPath = "/records"
	var adjustEndpointsPath = "/adjustendpoints"

	ncProvider, err := porkbun.NewPorkbunProvider(domainFilter, *apiKey, *apiSecret, *dryRun, logger)
	if err != nil {
		return nil, err
	}

	p := webhook.WebhookServer{
		Provider: ncProvider,
	}

	// Add negotiatePath
	mux.HandleFunc(rootPath, p.NegotiateHandler)
	// Add adjustEndpointsPath
	mux.HandleFunc(adjustEndpointsPath, p.AdjustEndpointsHandler)
	// Add recordsPath
	mux.HandleFunc(recordsPath, p.RecordsHandler)

	return mux, nil
}
