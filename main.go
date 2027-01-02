// showback: agnostic rating/showback engine over ClickHouse.
// Ingests contract-emitted UsageRecords, rates them against versioned price
// lists (temporal join in ClickHouse materialized views) and serves the
// resulting ShowbackRecords/rollups to snowplow.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/krateo-platformops/showback/internal/auth"
	"github.com/krateo-platformops/showback/internal/budget"
	"github.com/krateo-platformops/showback/internal/checker"
	"github.com/krateo-platformops/showback/internal/controllers"
	"github.com/krateo-platformops/showback/internal/credit"
	"github.com/krateo-platformops/showback/internal/derive"
	"github.com/krateo-platformops/showback/internal/handlers"
	"github.com/krateo-platformops/showback/internal/repair"
	"github.com/krateo-platformops/showback/internal/startup"
	"github.com/krateo-platformops/showback/internal/store"
	"github.com/krateo-platformops/showback/internal/telemetry"
	"github.com/krateo-platformops/showback/internal/tenantaccess"
	"github.com/krateo-platformops/showback/internal/units"
)

// The fence report looks back this far and runs this often (it limits the report only: the fence itself has no horizon).
const (
	fenceLookback = 72 * time.Hour
	fenceEvery    = 5 * time.Minute
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	// The chart's clean-up hook (switch-off): remove the budget Alerts and leave. It needs no store.
	if len(os.Args) > 1 && os.Args[1] == "remove-budget-alerts" {
		if err := removeBudgetAlerts(os.Getenv("BUDGET_NAMESPACE")); err != nil {
			log.Error("removing the budget alerts", slog.Any("err", err))
			os.Exit(1)
		}
		log.Info("no budget alert is left")
		return
	}
	// The chart's clean-up hook after an upgrade: remove the Roles and RoleBindings earlier releases made for the tenant pages. It needs no store.
	if len(os.Args) > 1 && os.Args[1] == "remove-old-access" {
		if err := removeOldAccess(log, os.Getenv("ACCESS_PAGES")); err != nil {
			log.Error("removing the old access to the tenant pages", slog.Any("err", err))
			os.Exit(1)
		}
		log.Info("no old access object is left")
		return
	}

	// A value that is set but is not a boolean is refused: a typo must not leave the connection plain.
	tlsOn, err := envBoolStrict("CLICKHOUSE_TLS")
	if err != nil {
		log.Error("CLICKHOUSE_TLS", slog.Any("err", err))
		os.Exit(1)
	}

	cfg := store.Config{
		Addr:     envStr("CLICKHOUSE_ADDR", "localhost:9000"),
		Database: envStr("CLICKHOUSE_DATABASE", "showback"),
		Username: envStr("CLICKHOUSE_USERNAME", "default"),
		Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		// CLICKHOUSE_TLS turns on an encrypted, verified connection (off by default). CLICKHOUSE_TLS_CA_FILE adds a CA to the
		// system roots; CLICKHOUSE_TLS_SERVER_NAME names the server when it is not the host of CLICKHOUSE_ADDR.
		TLS: store.TLSConfig{
			Enabled:    tlsOn,
			CAFile:     os.Getenv("CLICKHOUSE_TLS_CA_FILE"),
			ServerName: os.Getenv("CLICKHOUSE_TLS_SERVER_NAME"),
			Log:        log,
		},
	}

	// RAW_RETENTION_MONTHS: months raw usage/rated rows are kept (default 13); 0 keeps them forever.
	if v := os.Getenv("RAW_RETENTION_MONTHS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Error("RAW_RETENTION_MONTHS must be a whole number of months, 0 or more", slog.String("value", v))
			os.Exit(1)
		}
		cfg.RawMonths = n
	} else {
		cfg.RawMonths = 13
	}

	// SAMPLES_RETENTION_DAYS: days the raw one-minute utilization samples are kept (default 0: samples are off); the hourly rollup is kept.
	if v := os.Getenv("SAMPLES_RETENTION_DAYS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Error("SAMPLES_RETENTION_DAYS must be a whole number of days, 0 or more", slog.String("value", v))
			os.Exit(1)
		}
		cfg.SamplesDays = n
	}

	// ZERO_PRICE_TENANTS: comma-separated tenants whose usage is never priced (default sandbox-test, the
	// tenant blueprint sandbox test runs are metered under); set but empty means none.
	if v, ok := os.LookupEnv("ZERO_PRICE_TENANTS"); ok {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				cfg.ZeroPriceTenants = append(cfg.ZeroPriceTenants, t)
			}
		}
	} else {
		cfg.ZeroPriceTenants = store.DefaultZeroPriceTenants
	}

	if g, err := envDuration("DERIVE_GRACE", 0); err != nil {
		log.Error("DERIVE_GRACE", slog.Any("err", err))
		os.Exit(1)
	} else {
		cfg.DeriveGrace = g
	}

	st, err := store.Open(cfg, log)
	if err != nil {
		log.Error("store open failed", slog.Any("err", err))
		os.Exit(1)
	}
	defer st.Close()

	waitTimeout, err := envDuration("CLICKHOUSE_WAIT_TIMEOUT", 0)
	if err != nil {
		log.Error("CLICKHOUSE_WAIT_TIMEOUT", slog.Any("err", err))
		os.Exit(1)
	}
	var gate startup.Gate

	az, err := buildAuth(log)
	if err != nil {
		log.Error("auth setup failed", slog.Any("err", err))
		os.Exit(1)
	}

	// The checker's limits also judge the freshness the portal pages show, so the page and the alert agree.
	cc := checker.Config{Log: log, StaleAfter: map[string]time.Duration{}}
	{
		var err error
		for env, feed := range map[string]string{"CHECKER_STALE_COMPUTE": store.FeedCompute, "CHECKER_STALE_EXTERNAL": store.FeedExternal, "CHECKER_STALE_LLM": store.FeedLLM} {
			if err == nil {
				cc.StaleAfter[feed], err = envDuration(env, 0)
			}
		}
		if err == nil {
			cc.NeverAfter, err = envDuration("CHECKER_NEVER_AFTER", 0)
		}
		if err != nil {
			log.Error("checker settings", slog.Any("err", err))
			os.Exit(1)
		}
	}

	opts := []handlers.Option{handlers.WithFreshness(cc), handlers.WithReady(gate.Ready)}
	// USAGE_METRICS: which metrics are levels and which are counts, as JSON (the chart's usageMetrics). Unset, the built-in table applies.
	if v := os.Getenv("USAGE_METRICS"); v != "" {
		m, err := units.Parse(v)
		if err != nil {
			log.Error("USAGE_METRICS", slog.Any("err", err))
			os.Exit(1)
		}
		opts = append(opts, handlers.WithUsageMetrics(m))
	}
	// GET /v1/credit: the credit state ConfigMap. Unset (the chart sets both with the composition pages), the endpoint answers 503; nothing
	// here defaults to a cluster's names.
	if ns, name := os.Getenv("CREDIT_STATE_NAMESPACE"), os.Getenv("CREDIT_STATE_NAME"); ns != "" || name != "" {
		ttl, err := envDuration("CREDIT_STATE_CACHE_TTL", 10*time.Second)
		if err != nil {
			log.Error("credit state settings", slog.Any("err", err))
			os.Exit(1)
		}
		rc, err := rest.InClusterConfig()
		if err != nil {
			log.Error("the credit state needs an in-cluster configuration", slog.Any("err", err))
			os.Exit(1)
		}
		dyn, err := dynamic.NewForConfig(rc)
		if err != nil {
			log.Error("credit state: dynamic client", slog.Any("err", err))
			os.Exit(1)
		}
		src, err := credit.NewKubeSource(dyn, ns, name, ttl)
		if err != nil {
			log.Error("credit state settings: CREDIT_STATE_NAMESPACE and CREDIT_STATE_NAME", slog.Any("err", err))
			os.Exit(1)
		}
		opts = append(opts, handlers.WithCredit(src))
	}

	// GET /v1/budgets: the tenant's own budgets, read from the Budget objects of the platform namespace (the loop below evaluates them).
	var budgetDyn dynamic.Interface
	budgetNS := os.Getenv("BUDGET_NAMESPACE")
	if envBool("BUDGETS_ENABLED", false) {
		if budgetNS == "" {
			log.Error("BUDGET_NAMESPACE is required when BUDGETS_ENABLED is true (the platform namespace: the only one whose budgets are evaluated)")
			os.Exit(1)
		}
		rc, err := rest.InClusterConfig()
		if err != nil {
			log.Error("budgets need an in-cluster configuration", slog.Any("err", err))
			os.Exit(1)
		}
		if budgetDyn, err = dynamic.NewForConfig(rc); err != nil {
			log.Error("budgets: dynamic client", slog.Any("err", err))
			os.Exit(1)
		}
		opts = append(opts, handlers.WithBudgets(budget.NewReader(budgetDyn, budgetNS)))
	}

	mux := http.NewServeMux()
	handlers.Routes(mux, st, log, az, opts...)

	// Stored usage without a rating is found, logged and rated (internal/repair). Off unless REPAIR_UNRATED_ENABLED=true:
	// rating a stored row raises the total of a period that was already shown, so it happens only when somebody asks for it.
	var repairer *repair.Repairer
	if envBool("REPAIR_UNRATED_ENABLED", false) {
		rcfg := repair.Config{Log: log}
		for name, d := range map[string]*time.Duration{"REPAIR_UNRATED_EVERY": &rcfg.Every, "REPAIR_UNRATED_AFTER": &rcfg.After, "REPAIR_UNRATED_LOOKBACK": &rcfg.Lookback} {
			v, err := envDuration(name, 0)
			if err != nil {
				log.Error(name, slog.Any("err", err))
				os.Exit(1)
			}
			*d = v
		}
		repairer = repair.New(st, rcfg)
	}

	// One OpenTelemetry server span per HTTP call (route pattern, method, status; nothing a caller typed), only when an OTLP endpoint is set
	// (OTEL_EXPORTER_OTLP_ENDPOINT). A failure to start it is logged and never stops the service: measuring must not break billing.
	flushTraces, tracing, terr := telemetry.Setup(context.Background())
	if terr != nil {
		log.Warn("tracing not started", slog.Any("err", terr))
	} else if tracing {
		log.Info("tracing on", slog.String("service", telemetry.ServiceName))
	}

	srv := &http.Server{
		Addr:              ":" + envStr("PORT", "8080"),
		Handler:           telemetry.Middleware(gate.Wrap(mux)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// On a stop: requests in flight are finished and the last spans are sent, within startup.ShutdownLimit; main waits for that on every way out.
	waitShutdown := startup.OnDone(ctx, srv, startup.ShutdownLimit, flushTraces)
	defer waitShutdown()

	// The HTTP server is up before ClickHouse is: /healthz answers 200 (liveness, so a pod that is correctly waiting is not killed),
	// /readyz answers 503 and the data endpoints 503 until the schema is migrated.
	serveErr := make(chan error, 1)
	go func() {
		log.Info("showback listening", slog.String("addr", srv.Addr), slog.String("database", cfg.Database))
		serveErr <- srv.ListenAndServe()
	}()

	// Wait for ClickHouse and migrate, retrying transient errors (DNS, refused, timeout, not ready) with a capped backoff; a permanent
	// one (authentication, a SQL error in the embedded DDL) exits. Nothing below that writes or reads rows runs before this succeeds.
	if envBool("MIGRATE", true) {
		w := startup.Waiter{Log: log, Backoff: startup.DefaultBackoff, Deadline: waitTimeout}
		err := w.Wait(ctx, "migration", func(c context.Context) error {
			c, cancel := context.WithTimeout(c, 2*time.Minute)
			defer cancel()
			return st.Migrate(c)
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Error("migration failed", slog.Any("err", err))
			os.Exit(1)
		}
	}
	gate.Open()
	log.Info("showback ready")

	// The showback.krateo.io controllers (PriceList, Charge, MeterDefinition): off unless the chart enables them, because they need the
	// CRDs and the grants the chart ships with them.
	if envBool("CONTROLLERS_ENABLED", false) {
		rc, err := rest.InClusterConfig()
		if err != nil {
			log.Error("controllers need an in-cluster configuration", slog.Any("err", err))
			os.Exit(1)
		}
		dyn, err := dynamic.NewForConfig(rc)
		if err != nil {
			log.Error("controllers: dynamic client", slog.Any("err", err))
			os.Exit(1)
		}
		resync, err := time.ParseDuration(envStr("CONTROLLERS_RESYNC", "10m"))
		if err != nil {
			log.Error("CONTROLLERS_RESYNC must be a duration", slog.Any("err", err))
			os.Exit(1)
		}
		mgr := controllers.New(dyn, st, controllers.Config{Org: envStr("SHOWBACK_ORG", store.DefaultOrg), Resync: resync, Log: log})
		go func() {
			if err := mgr.Run(ctx); err != nil {
				log.Error("controllers stopped", slog.Any("err", err))
			}
		}()
	}

	// Budgets: advisory limits on the cost showback rates, evaluated from the daily rollups (see internal/budget). Needs the Budget CRD.
	if budgetDyn != nil {
		ns := budgetNS
		interval, err := envDuration("BUDGET_INTERVAL", 5*time.Minute)
		if err != nil {
			log.Error("BUDGET_INTERVAL must be a duration", slog.Any("err", err))
			os.Exit(1)
		}
		dyn := budgetDyn
		bcfg := budget.Config{Namespace: ns, Interval: interval, Fresh: cc, Log: log}
		if envBool("BUDGET_ALERTS_ENABLED", false) { // the chart's Alerts per threshold exist: remove those of a threshold taken out of a budget
			bcfg.Pruner = budget.NewAlertPruner(dyn)
		}
		go budget.New(dyn, st, budget.NewEventNotifier(dyn), bcfg).Run(ctx)
	}

	// Composition-level showback loops: the derivation of ledger windows into usage rows, and the checker that logs the markers the chart's
	// Alerts count. Off unless the chart enables them.
	if envBool("DERIVE_ENABLED", false) {
		dc := derive.Config{Log: log}
		var err error
		if dc.Interval, err = envDuration("DERIVE_INTERVAL", 5*time.Minute); err == nil {
			if dc.Grace, err = envDuration("DERIVE_GRACE", store.DefaultDeriveGrace); err == nil {
				dc.Lookback, err = envDuration("DERIVE_LOOKBACK", 72*time.Hour)
			}
		}
		if err != nil {
			log.Error("derivation settings", slog.Any("err", err))
			os.Exit(1)
		}
		go derive.Run(ctx, st, dc)
	}
	// Lease-epoch fencing of billing is applied when rated rows are read (showback_fence and showback_rated, ddl/005b-c): nothing is stored
	// and nothing here changes a row. This loop only reports, every few minutes, a window whose pieces overlap inside ONE epoch, which must not
	// happen and is never trimmed or summed in silence (marker showback.fence.same_epoch_overlap).
	go func() {
		for {
			now := time.Now().UTC()
			if r, err := st.FenceReport(ctx, now.Add(-fenceLookback), now.Add(time.Hour)); err != nil {
				log.Warn("fence report failed", slog.Any("err", err))
			} else if r.SameEpochOverlap > 0 || r.Trimmed > 0 {
				log.Info("fence: pieces overlapped by a newer lease epoch are rated for what no newer piece covers", slog.Int("windows", r.Windows), slog.Int("trimmed", r.Trimmed), slog.Int("sameEpochOverlaps", r.SameEpochOverlap))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(fenceEvery):
			}
		}
	}()
	if repairer != nil {
		go repairer.Run(ctx)
		// GET /metrics listens on a port of its own, never on the API port. METRICS_ADDR empty (the default) = not served.
		if addr := os.Getenv("METRICS_ADDR"); addr != "" {
			mm := http.NewServeMux()
			mm.HandleFunc("GET /metrics", repairer.Metrics)
			go func() {
				ms := &http.Server{Addr: addr, Handler: mm, ReadHeaderTimeout: 5 * time.Second}
				// A failure here is logged and never stops the service: measuring must not break billing.
				if err := ms.ListenAndServe(); err != nil {
					log.Error("metrics listener", slog.Any("err", err))
				}
			}()
		}
	}
	// The hourly rollup of the one-minute samples (idempotent: it re-rolls the last two hours each pass, so a late minute is folded in).
	if st.SamplesEnabled() {
		go func() {
			for {
				if n, err := st.RollupSamples(ctx, time.Now()); err != nil {
					log.Warn("samples rollup failed", slog.Any("err", err))
				} else if n > 0 {
					log.Info("samples rolled up", slog.Int("hours", n))
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(10 * time.Minute):
				}
			}
		}()
	}
	if envBool("CHECKER_ENABLED", false) {
		go checker.Run(ctx, st, cc)
	}

	if err := <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("server failed", slog.Any("err", err))
		os.Exit(1)
	}
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envDuration reads a Go duration; unset gives def.
func envDuration(key string, def time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s must be a duration: %q", key, v)
	}
	return d, nil
}

// envBoolStrict reads a boolean that is false when unset and an error when set to anything else than exactly true or false
// (not 1, t, T, TRUE, 0 ...): a typo must not be read as a value.
func envBoolStrict(key string) (bool, error) {
	switch v := os.Getenv(key); v {
	case "":
		return false, nil
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("%s must be exactly true or false", key)
}

func envBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def
	}
	return b
}

// buildAuth reads AUTH_MODE (enforce|off, default enforce), AUTH_AUDIENCE, AUTH_CACHE_TTL and
// AUTH_WRITERS (a JSON array of {user, sources, admin}) and AUTH_READERS (a JSON array of
// {user, metrics}: who may call GET /v1/usage/sum).
func buildAuth(log *slog.Logger) (*auth.Authenticator, error) {
	mode := auth.Mode(envStr("AUTH_MODE", string(auth.ModeEnforce)))
	var writers []auth.Writer
	if raw := os.Getenv("AUTH_WRITERS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &writers); err != nil {
			return nil, fmt.Errorf("AUTH_WRITERS: %w", err)
		}
	}
	var readers []auth.Reader
	if raw := os.Getenv("AUTH_READERS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &readers); err != nil {
			return nil, fmt.Errorf("AUTH_READERS: %w", err)
		}
	}
	ttl := 60 * time.Second
	if v := os.Getenv("AUTH_CACHE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("AUTH_CACHE_TTL: %w", err)
		}
		ttl = d
	}
	var rev auth.Reviewer
	switch mode {
	case auth.ModeOff:
		log.Warn("AUTH_MODE=off: write endpoints are UNAUTHENTICATED; this is for tests, never for production")
	case auth.ModeEnforce:
		kr, err := auth.NewKubeReviewerInCluster()
		if err != nil {
			return nil, err
		}
		rev = kr
		if len(writers) == 0 {
			log.Warn("auth enforce with no writers: every write will be refused (403)")
		}
	}
	for _, msg := range auth.SourceWarnings(writers) {
		log.Warn(msg)
	}
	az, err := auth.New(mode, envStr("AUTH_AUDIENCE", "showback"), rev, writers, ttl)
	if err != nil {
		return nil, err
	}
	if err := az.SetReaders(readers); err != nil {
		return nil, err
	}
	// Reads across tenants: the signed-in user's JWT, verified against authn's key. Nothing has a default that names a cluster; unset
	// (all of AUTH_JWT_*, AUTH_ADMIN_GROUPS), nobody may read across tenants.
	if v, groups, err := buildJWT(); err != nil {
		return nil, err
	} else if v != nil {
		az.SetAdminJWT(v, groups)
	}
	return az, nil
}

// buildJWT reads AUTH_JWT_JWKS_URL or AUTH_JWT_PUBLIC_KEY (one of them), AUTH_JWT_ISSUER, AUTH_JWT_AUDIENCE (optional), AUTH_JWT_REQUIRE_PRINCIPAL (default human), AUTH_JWT_GROUPS_CLAIM,
// AUTH_JWT_ALGS (JSON array, default ["RS256"]), AUTH_JWT_JWKS_TTL, AUTH_JWT_CA_FILE (optional: a PEM CA trusted in addition to the system roots for an https JWKS URL) and AUTH_ADMIN_GROUPS (JSON array). All unset: nil, no error. Partly set:
// an error naming what is missing.
func buildJWT() (*auth.JWTVerifier, []string, error) {
	cfg := auth.JWTConfig{JWKSURL: os.Getenv("AUTH_JWT_JWKS_URL"), PublicKeyPEM: os.Getenv("AUTH_JWT_PUBLIC_KEY"),
		CAFile: os.Getenv("AUTH_JWT_CA_FILE"), Issuer: os.Getenv("AUTH_JWT_ISSUER"), Audience: os.Getenv("AUTH_JWT_AUDIENCE"), GroupsClaim: os.Getenv("AUTH_JWT_GROUPS_CLAIM")}
	// AUTH_JWT_REQUIRE_PRINCIPAL: unset means "human" (a person's sign-in); set to "" turns the check off.
	if v, ok := os.LookupEnv("AUTH_JWT_REQUIRE_PRINCIPAL"); ok {
		cfg.RequirePrincipal = v
	} else {
		cfg.RequirePrincipal = "human"
	}
	var groups []string
	if raw := os.Getenv("AUTH_ADMIN_GROUPS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &groups); err != nil {
			return nil, nil, fmt.Errorf("AUTH_ADMIN_GROUPS: %w", err)
		}
	}
	if raw := os.Getenv("AUTH_JWT_ALGS"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg.Algs); err != nil {
			return nil, nil, fmt.Errorf("AUTH_JWT_ALGS: %w", err)
		}
	}
	if raw := os.Getenv("AUTH_JWT_JWKS_TTL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("AUTH_JWT_JWKS_TTL: %w", err)
		}
		cfg.JWKSTTL = d
	}
	if cfg.JWKSURL == "" && cfg.PublicKeyPEM == "" && cfg.CAFile == "" && cfg.Issuer == "" && cfg.Audience == "" && cfg.GroupsClaim == "" && len(groups) == 0 {
		return nil, nil, nil
	}
	if len(groups) == 0 {
		return nil, nil, errors.New("AUTH_ADMIN_GROUPS: no admin group listed")
	}
	v, err := auth.NewJWTVerifier(cfg)
	if err != nil {
		return nil, nil, err
	}
	return v, groups, nil
}

// removeBudgetAlerts waits at most 4 minutes (inside Helm's default hook wait) for the namespace to hold no budget Alert for 20 seconds.
func removeBudgetAlerts(namespace string) error {
	if namespace == "" {
		return errors.New("BUDGET_NAMESPACE is required")
	}
	rc, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	return budget.RemoveAllAlerts(ctx, dyn, namespace, 20*time.Second, 2*time.Second)
}

// removeOldAccess waits at most 4 minutes (inside Helm's default hook wait) until no old Role or RoleBinding of a tenant page has been there for
// 20 seconds. enabled lists the pages of this release, comma separated.
func removeOldAccess(log *slog.Logger, enabled string) error {
	if enabled == "" {
		return errors.New("ACCESS_PAGES is required")
	}
	rc, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	return tenantaccess.Remove(ctx, dyn, tenantaccess.Options{On: strings.Split(enabled, ","), Settle: 20 * time.Second, Every: 2 * time.Second, Log: log})
}
