package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/urfave/cli/v3"
	"go.uber.org/zap"

	"github.com/spacelift-io/prometheus-exporter/client/session"
	"github.com/spacelift-io/prometheus-exporter/logging"
)

var (
	listenAddress     string
	flagListenAddress = &cli.StringFlag{
		Name:        "listen-address",
		Aliases:     []string{"l"},
		Value:       ":9953",
		Usage:       "The address to listen on for HTTP requests",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_LISTEN_ADDRESS"),
		Destination: &listenAddress,
	}

	apiEndpoint     string
	flagAPIEndpoint = &cli.StringFlag{
		Name:        "api-endpoint",
		Aliases:     []string{"e"},
		Usage:       "Your spacelift API endpoint (e.g. https://myaccount.app.spacelift.io)",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_API_ENDPOINT"),
		Required:    true,
		Destination: &apiEndpoint,
	}

	caCertPath     string
	flagCACertPath = &cli.StringFlag{
		Name:        "ca-cert-path",
		Usage:       "Path to a PEM-encoded CA certificate to trust in addition to system certificates",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_CA_CERT_PATH"),
		Destination: &caCertPath,
	}

	apiKeyID     string
	flagAPIKeyID = &cli.StringFlag{
		Name:        "api-key-id",
		Aliases:     []string{"k"},
		Usage:       "Your spacelift API key ID",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_API_KEY_ID"),
		Required:    true,
		Destination: &apiKeyID,
	}

	apiKeySecret     string
	flagAPIKeySecret = &cli.StringFlag{
		Name:        "api-key-secret",
		Aliases:     []string{"s"},
		Usage:       "Your spacelift API key secret. Mutually exclusive with --api-key-secret-file.",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_API_KEY_SECRET"),
		Destination: &apiKeySecret,
	}

	apiKeySecretFile     string
	flagAPIKeySecretFile = &cli.StringFlag{
		Name: "api-key-secret-file",
		Usage: "Path to a file containing the spacelift API key secret. The file is re-read on every " +
			"token refresh, so this is the right choice for rotating secrets such as Kubernetes " +
			"projected service-account tokens used with OIDC API keys. Mutually exclusive with --api-key-secret.",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_API_KEY_SECRET_FILE"),
		Destination: &apiKeySecretFile,
	}

	isDevelopment     bool
	flagIsDevelopment = &cli.BoolFlag{
		Name:        "is-development",
		Aliases:     []string{"d"},
		Usage:       "Uses settings appropriate during local development",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_IS_DEVELOPMENT"),
		Destination: &isDevelopment,
	}

	scrapeTimeout     time.Duration
	flagScrapeTimeout = &cli.DurationFlag{
		Name:        "scrape-timeout",
		Aliases:     []string{"t"},
		Usage:       "The maximum duration to wait for a response from the Spacelift API during scraping",
		Sources:     cli.EnvVars("SPACELIFT_PROMEX_SCRAPE_TIMEOUT"),
		Value:       time.Second * 5,
		Destination: &scrapeTimeout,
	}

	flagPartialScrapes = &cli.BoolFlag{
		Name: "partial-scrapes",
		Usage: "Serve the metrics of the collectors that succeeded when another collector fails, instead of " +
			"failing the whole scrape. A scrape in which no collector succeeds still returns HTTP 500",
		Sources: cli.EnvVars("SPACELIFT_PROMEX_PARTIAL_SCRAPES"),
	}
)

// collectorCLIFlags returns one --[no-]collector.<name> flag per collector, in
// the node_exporter idiom, and one --collector.<name>.cache-ttl flag.
func collectorCLIFlags() []cli.Flag {
	flags := make([]cli.Flag, 0, 2*len(collectorSpecs))
	for _, spec := range collectorSpecs {
		env := "SPACELIFT_PROMEX_COLLECTOR_" + strings.ToUpper(spec.name)
		flags = append(flags,
			&cli.BoolWithInverseFlag{
				Name:    "collector." + spec.name,
				Usage:   "Enable the " + spec.name + " collector",
				Value:   spec.defaultEnabled,
				Sources: cli.EnvVars(env),
			},
			&cli.DurationFlag{
				Name: cacheTTLFlagName(spec.name),
				Usage: "Serve the " + spec.name + " collector's last result for this long instead of " +
					"querying the API on every scrape. A failure is retried after at most 30s, or this duration if " +
					"shorter, and a request cut short by --scrape-timeout is not kept. 0 queries on every scrape",
				Sources: cli.EnvVars(env + "_CACHE_TTL"),
			},
		)
	}

	return flags
}

func cacheTTLFlagName(collector string) string {
	return "collector." + collector + ".cache-ttl"
}

// collectorCacheTTLs reads the cache TTL flags, keyed by collector name.
func collectorCacheTTLs(cmd *cli.Command) (map[string]time.Duration, error) {
	out := make(map[string]time.Duration, len(collectorSpecs))
	for _, spec := range collectorSpecs {
		ttl := cmd.Duration(cacheTTLFlagName(spec.name))
		if ttl < 0 {
			return nil, fmt.Errorf("--%s must not be negative", cacheTTLFlagName(spec.name))
		}
		out[spec.name] = ttl
	}

	return out, nil
}

// ignoredCacheTTLs lists, in flag order, the disabled collectors that were
// given a positive cache TTL. The TTL has no effect on them, so the caller
// warns rather than dropping it silently.
func ignoredCacheTTLs(enabled map[string]bool, ttls map[string]time.Duration) []string {
	var out []string
	for _, spec := range collectorSpecs {
		if ttls[spec.name] > 0 && !enabled[spec.name] {
			out = append(out, spec.name)
		}
	}

	return out
}

// collectorSelection reads the collector flags into the map newCollectors takes.
func collectorSelection(cmd *cli.Command) map[string]bool {
	out := make(map[string]bool, len(collectorSpecs))
	for _, spec := range collectorSpecs {
		out[spec.name] = cmd.Bool("collector." + spec.name)
	}

	return out
}

var serveCommand *cli.Command = &cli.Command{
	Name:  "serve",
	Usage: "Starts the Prometheus exporter",
	Flags: append([]cli.Flag{
		flagListenAddress,
		flagAPIEndpoint,
		flagCACertPath,
		flagAPIKeyID,
		flagIsDevelopment,
		flagScrapeTimeout,
		flagPartialScrapes,
	}, collectorCLIFlags()...),
	MutuallyExclusiveFlags: []cli.MutuallyExclusiveFlags{
		{
			Required: true,
			Flags: [][]cli.Flag{
				{flagAPIKeySecret},
				{flagAPIKeySecretFile},
			},
		},
	},
	Action: func(ctx context.Context, cmd *cli.Command) error {
		ctx = logging.Init(ctx, isDevelopment)
		logger := logging.FromContext(ctx).Sugar()

		if scrapeTimeout <= 0 {
			return cli.Exit("scrape-timeout must be greater than 0", ExitCodeStartupError)
		}

		if url, err := url.Parse(apiEndpoint); err != nil || url.Scheme == "" || url.Host == "" {
			return cli.Exit(fmt.Sprintf("api-endpoint %q does not seem to be a valid URL", apiEndpoint), ExitCodeStartupError)
		}

		selection := collectorSelection(cmd)
		collectors := newCollectors(selection)
		if len(collectors) == 0 {
			return cli.Exit("every collector is disabled, so there would be nothing to export", ExitCodeStartupError)
		}

		cacheTTLs, err := collectorCacheTTLs(cmd)
		if err != nil {
			return cli.Exit(err.Error(), ExitCodeStartupError)
		}
		for _, name := range ignoredCacheTTLs(selection, cacheTTLs) {
			logger.Warnw("Ignoring the cache TTL of a disabled collector",
				"collector", name, "flag", "--"+cacheTTLFlagName(name), "cache_ttl", cacheTTLs[name].String())
		}
		collectors = withCacheTTLs(collectors, cacheTTLs)

		secretProvider, err := buildSecretProvider(apiKeySecret, apiKeySecretFile)
		if err != nil {
			return cli.Exit(err.Error(), ExitCodeStartupError)
		}

		httpClient, err := newHTTPClient(caCertPath)
		if err != nil {
			return cli.Exit(fmt.Sprintf("could not configure HTTP client: %v", err), ExitCodeStartupError)
		}

		logger.Info("Prepping exporter for lift-off")

		session, err := func() (session.Session, error) {
			sessionCtx, cancel := context.WithTimeout(ctx, time.Second*5)
			defer cancel()
			return session.NewWithSecretProvider(sessionCtx, httpClient, apiEndpoint, apiKeyID, secretProvider)
		}()
		if err != nil {
			logger.Fatalw("failed to create Spacelift API session", zap.Error(err))
			return cli.Exit("could not create session from Spacelift API key", ExitCodeStartupError)
		}

		logger.Info("Successfully created Spacelift API session")

		http.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`
			<html>
				<head>
					<title>Spacelift Prometheus Exporter</title>
				</head>
				<body>
					Welcome to the Spacelift Prometheus exporter! Please find the available metrics at <a href="/metrics">/metrics</a>.
				</body>
			</html>`))
		}))

		// Create a new registry.
		reg := prometheus.NewRegistry()

		partialScrapes := cmd.Bool(flagPartialScrapes.Name)
		if optIn := enabledOptIn(selection); len(optIn) > 0 && !partialScrapes {
			logger.Warnw("Opt-in collectors are enabled without --partial-scrapes: a failure or timeout in one of them fails the whole scrape, "+
				"default metrics included. Consider enabling --partial-scrapes",
				"collectors", strings.Join(optIn, ", "))
		}

		exporter, err := newExporter(ctx, httpClient, session, scrapeTimeout, collectors, partialScrapes)
		if err != nil {
			return cli.Exit(fmt.Sprintf("could not create Spacelift collector: %v", err), ExitCodeStartupError)
		}
		reg.MustRegister(exporter)

		names := make([]string, 0, len(collectors))
		for _, c := range collectors {
			name := c.Name()
			if ttl := cacheTTLs[name]; ttl > 0 {
				name += " (cache TTL " + ttl.String() + ")"
			}
			names = append(names, name)
		}
		logger.Infow("Collectors enabled", "collectors", strings.Join(names, ", "))

		// Expose the registered metrics via HTTP.
		http.Handle("/metrics", newMetricsHandler(reg))

		http.Handle("/health", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("Countdown complete - ready to serve metrics!"))
		}))

		listenAddress := cmd.String(flagListenAddress.Name)

		logger.Info("Ready for launch! Listening on ", listenAddress)

		server := http.Server{Addr: listenAddress, ReadHeaderTimeout: time.Second * 5}

		go func() {
			if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Fatalw("Error running HTTP server", zap.Error(err))
			}
		}()

		// Wait for interrupt signal to gracefully shutdown the server.
		<-ctx.Done()

		logger.Info("Received stop signal - shutting down exporter")

		ctx, cancel := context.WithTimeout(ctx, time.Second*5)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			logger.Errorw("Failed to gracefully shutdown exporter", zap.Error(err))
		}

		logger.Info("Exporter has landed successfully!")

		return nil
	},
}

func newMetricsHandler(gatherer prometheus.Gatherer) http.Handler {
	return promhttp.HandlerFor(
		gatherer,
		promhttp.HandlerOpts{
			// Opt into OpenMetrics to support exemplars.
			EnableOpenMetrics: true,
		},
	)
}

func newHTTPClient(caCertPath string) (*http.Client, error) {
	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("could not load system cert pool: %w", err)
	}

	if rootCAs == nil {
		rootCAs = x509.NewCertPool()
	}

	if caCertPath != "" {
		certPEM, err := os.ReadFile(filepath.Clean(caCertPath))
		if err != nil {
			return nil, fmt.Errorf("could not read CA cert file %q: %w", caCertPath, err)
		}

		if ok := rootCAs.AppendCertsFromPEM(certPEM); !ok {
			return nil, fmt.Errorf("could not parse CA cert file %q: no certificates found", caCertPath)
		}
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		RootCAs:    rootCAs,
		MinVersion: tls.VersionTLS12,
	}

	return &http.Client{Transport: transport}, nil
}

// buildSecretProvider returns a SecretProvider derived from exactly one of the
// two CLI inputs. The file-backed provider re-reads its file on every
// invocation so that rotating tokens (e.g. Kubernetes projected
// service-account tokens) are picked up automatically.
func buildSecretProvider(secret, secretFile string) (session.SecretProvider, error) {
	switch {
	case secret != "" && secretFile != "":
		return nil, fmt.Errorf("--api-key-secret and --api-key-secret-file are mutually exclusive")
	case secret == "" && secretFile == "":
		return nil, fmt.Errorf("one of --api-key-secret or --api-key-secret-file is required")
	case secretFile != "":
		path := filepath.Clean(secretFile)
		// Read once up front so misconfigurations fail fast at startup
		// rather than on the first token refresh.
		if _, err := readSecretFile(path); err != nil {
			return nil, err
		}
		return func() (string, error) { return readSecretFile(path) }, nil
	default:
		return session.StaticSecret(secret), nil
	}
}

func readSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("could not read API key secret from %q: %w", path, err)
	}

	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("API key secret file %q is empty", path)
	}

	return secret, nil
}
