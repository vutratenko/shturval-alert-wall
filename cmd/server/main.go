package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/vutratenko/shturval-alert-wall/internal/aggregate"
	"github.com/vutratenko/shturval-alert-wall/internal/analysis"
	"github.com/vutratenko/shturval-alert-wall/internal/auth"
	"github.com/vutratenko/shturval-alert-wall/internal/authorization"
	"github.com/vutratenko/shturval-alert-wall/internal/config"
	"github.com/vutratenko/shturval-alert-wall/internal/discovery"
	"github.com/vutratenko/shturval-alert-wall/internal/fake"
	"github.com/vutratenko/shturval-alert-wall/internal/httpapi"
	"github.com/vutratenko/shturval-alert-wall/internal/metrics"
	"github.com/vutratenko/shturval-alert-wall/internal/model"
	"github.com/vutratenko/shturval-alert-wall/internal/push"
	"github.com/vutratenko/shturval-alert-wall/internal/source"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	authclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//go:embed static/*
var content embed.FS

func main() {
	if os.Getenv("RUN_MODE") == "reader" {
		if err := runReader(); err != nil {
			slog.Error("reader", "err", err)
			os.Exit(1)
		}
		return
	}
	if os.Getenv("RUN_MODE") == "executor" {
		if err := runExecutor(); err != nil {
			slog.Error("executor", "err", err)
			os.Exit(1)
		}
		return
	}
	cfg := config.Load()
	if raw := os.Getenv("SHTURVAL_RBAC_ENABLED"); raw != "" && raw != "true" && raw != "false" {
		slog.Error("SHTURVAL_RBAC_ENABLED must be true or false")
		os.Exit(1)
	}
	if cfg.ShturvalRBAC && !cfg.Auth.Enabled {
		slog.Error("SHTURVAL_RBAC_ENABLED requires AUTH_ENABLED")
		os.Exit(1)
	}
	var addr string
	flag.StringVar(&addr, "http-bind-address", cfg.HTTPBind, "HTTP listen address")
	flag.Parse()

	static, _ := fs.Sub(content, "static")
	hub := httpapi.NewHub()
	pushStore, err := push.Open(cfg.PushStorePath)
	if err != nil {
		slog.Error("push store", "err", err)
		os.Exit(1)
	}
	fakeSrc := prepareFake(cfg)
	refresh := &discovery.Refreshing{Discoverer: discovery.Discoverer{Static: cfg.StaticSources}}
	api := &httpapi.Server{
		Hub:       hub,
		Static:    static,
		Push:      pushStore,
		Silence:   cfg.SilenceAllowed(),
		SelectURL: cfg.VMSelectURL,
		Sources:   func() []source.Source { return buildSources(cfg, refresh, fakeSrc) },
	}
	dispatcher := &push.Dispatcher{
		Store: pushStore,
		Send: (&push.WebSender{
			PublicKey:  pushStore.PublicKey(),
			PrivateKey: pushStore.PrivateKey(),
			Subject:    cfg.PushSubject,
		}).Send,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if os.Getenv("ANALYSIS_ENABLED") == "true" {
		plannerURL, token, path := os.Getenv("ANALYSIS_PLANNER_URL"), os.Getenv("ANALYSIS_PLANNER_TOKEN"), os.Getenv("ANALYSIS_DB_PATH")
		if !cfg.ShturvalRBAC || plannerURL == "" || token == "" || path == "" {
			slog.Error("analysis requires Shturval RBAC, planner URL, token and database path")
			os.Exit(1)
		}
		store, err := analysis.Open(path)
		if err != nil {
			slog.Error("open analysis store", "err", err)
			os.Exit(1)
		}
		defer store.Close()
		api.Analyses = httpapi.NewAnalyses(ctx, store, analysis.Planner{URL: plannerURL, Token: token})
		if err := configureInvestigation(api.Analyses); err != nil {
			slog.Error("investigation config", "err", err)
			os.Exit(1)
		}
	}
	if os.Getenv("REMEDIATION_ENABLED") == "true" {
		fix := &analysis.ExecutorClient{
			URL: os.Getenv("REMEDIATION_EXECUTOR_URL"), Token: os.Getenv("REMEDIATION_EXECUTOR_TOKEN"),
			Cluster: os.Getenv("REMEDIATION_CLUSTER"), Namespace: os.Getenv("REMEDIATION_NAMESPACE"),
		}
		redirect, err := url.Parse(cfg.Auth.RedirectURL)
		if api.Analyses == nil || err != nil || redirect.Scheme != "https" || redirect.Host == "" ||
			fix.URL == "" || fix.Token == "" || fix.Cluster == "" || fix.Namespace == "" {
			slog.Error("invalid remediation configuration")
			os.Exit(1)
		}
		if err := json.Unmarshal([]byte(os.Getenv("REMEDIATION_USERS")), &api.Analyses.Users); err != nil || len(api.Analyses.Users) == 0 {
			slog.Error("remediation requires mapped Shturval users")
			os.Exit(1)
		}
		if err := json.Unmarshal([]byte(os.Getenv("REMEDIATION_GROUPS")), &api.Analyses.Groups); err != nil {
			slog.Error("invalid remediation group map")
			os.Exit(1)
		}
		api.Analyses.Fix = fix
		api.Analyses.Origin = redirect.Scheme + "://" + redirect.Host
	}

	var k8s client.Reader
	needK8s := (cfg.DiscoveryEnabled && cfg.SourceMode != "fake" && cfg.SourceMode != "vmselect") || cfg.Auth.Enabled
	if needK8s {
		restCfg, err := rest.InClusterConfig()
		if err != nil {
			restCfg, err = clientcmdRestConfig()
			if err != nil {
				slog.Warn("k8s client unavailable", "err", err)
			}
		}
		if restCfg != nil {
			c, err := client.New(restCfg, client.Options{})
			if err != nil {
				slog.Warn("k8s client", "err", err)
			} else {
				k8s = c
				if cfg.DiscoveryEnabled {
					refresh.Discoverer.Client = k8s
				}
			}
		}
	}

	var authSvc *auth.Service
	if cfg.Auth.Enabled {
		if k8s == nil {
			slog.Error("AUTH_ENABLED requires kubernetes client")
			os.Exit(1)
		}
		if cfg.Auth.RedirectURL == "" {
			slog.Error("AUTH_REDIRECT_URL required when auth enabled")
			os.Exit(1)
		}
		authSvc, err = auth.Bootstrap(ctx, k8s, cfg.Auth.Namespace, cfg.Auth.OIDCClientName, cfg.Auth.RedirectURL, cfg.Auth.SessionTTL, cfg.Auth.CookieSecret)
		if err != nil {
			slog.Error("oidc bootstrap", "err", err)
			os.Exit(1)
		}
		slog.Info("oidc auth enabled", "client", cfg.Auth.OIDCClientName)
	}
	if cfg.ShturvalRBAC {
		authSvc.EnableServerSessions()
		policy := &authorization.Cache{Reader: k8s, BackendNamespace: cfg.PermissionsNamespace, ScopeNamespaces: cfg.ScopeNamespaces}
		projector := authorization.Projector{Thresholds: cfg.Mood, GroupWindow: cfg.GroupWindow}
		api.Policy, api.Identity, api.Projector = policy, authSvc.Identity, projector
		dispatcher.Policy, dispatcher.Identity, dispatcher.Projector = policy, authSvc.Identity, projector
		go refreshPolicy(ctx, policy)
	}
	handler := api.Handler()
	if authSvc != nil {
		handler = authSvc.Wrap(handler)
	}

	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second}

	go runPoller(ctx, cfg, refresh, hub, dispatcher, fakeSrc)
	go func() {
		slog.Info("listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("http", "err", err)
			os.Exit(1)
		}
	}()
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
}

func runExecutor() error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	executor := analysis.Executor{
		Kube: kube, Token: os.Getenv("REMEDIATION_EXECUTOR_TOKEN"),
		Scope: analysis.Target{Cluster: os.Getenv("REMEDIATION_CLUSTER"), Namespace: os.Getenv("REMEDIATION_NAMESPACE")},
		Names: strings.Fields(os.Getenv("REMEDIATION_DEPLOYMENTS")),
	}
	if executor.Token == "" || executor.Scope.Cluster == "" || executor.Scope.Namespace == "" || len(executor.Names) == 0 {
		return fmt.Errorf("invalid executor configuration")
	}
	return runInternalHTTP(executor.Handler())
}

func configureInvestigation(a *httpapi.Analyses) error {
	a.InvestigationEnabled = os.Getenv("INVESTIGATION_ENABLED") == "true"
	address, token := os.Getenv("INVESTIGATION_READER_URL"), os.Getenv("INVESTIGATION_READER_TOKEN")
	if address == "" && !a.InvestigationEnabled {
		return nil
	}
	a.ReaderCluster = os.Getenv("INVESTIGATION_CLUSTER")
	a.ReaderNamespace = os.Getenv("INVESTIGATION_NAMESPACE")
	if address == "" || token == "" || a.ReaderCluster == "" || a.ReaderNamespace == "" {
		return fmt.Errorf("reader URL, token, cluster and namespace are required")
	}
	if err := json.Unmarshal([]byte(os.Getenv("INVESTIGATION_USERS")), &a.ReaderUsers); err != nil || len(a.ReaderUsers) == 0 {
		return fmt.Errorf("verified investigation users are required")
	}
	if err := json.Unmarshal([]byte(os.Getenv("INVESTIGATION_GROUPS")), &a.ReaderGroups); err != nil {
		return fmt.Errorf("invalid investigation groups")
	}
	a.Reader = &analysis.ReaderClient{URL: address, Token: token}
	return nil
}

func runReader() error {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	kube, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	authorizer, err := authclient.NewForConfig(cfg)
	if err != nil {
		return err
	}
	reader := analysis.Reader{Kube: kube, Auth: authorizer, Token: os.Getenv("INVESTIGATION_READER_TOKEN"),
		Namespace: os.Getenv("INVESTIGATION_NAMESPACE")}
	if reader.Token == "" || reader.Namespace == "" {
		return fmt.Errorf("reader token and namespace are required")
	}
	return runInternalHTTP(reader.Handler())
}

func runInternalHTTP(handler http.Handler) error {
	srv := &http.Server{Addr: ":8080", Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	err := srv.ListenAndServe()
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func refreshPolicy(ctx context.Context, policy *authorization.Cache) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		refresh, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := policy.Refresh(refresh)
		cancel()
		if err != nil {
			slog.Warn("Shturval policy refresh failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func runPoller(ctx context.Context, cfg config.Config, refresh *discovery.Refreshing, hub *httpapi.Hub, alerts *push.Dispatcher, fakeSrc *fake.FileSource) {
	var scopedPush chan [2]model.Snapshot
	if cfg.ShturvalRBAC {
		scopedPush = make(chan [2]model.Snapshot, 1)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case pair := <-scopedPush:
					alerts.NotifyScoped(ctx, pair[0], pair[1])
				}
			}
		}()
	}
	_ = refreshSources(ctx, cfg, refresh)
	if cfg.DiscoveryEnabled {
		go func() {
			t := time.NewTicker(cfg.DiscoveryEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					_ = refreshSources(ctx, cfg, refresh)
				}
			}
		}()
	}
	t := time.NewTicker(cfg.PollInterval)
	defer t.Stop()
	pollOnce(ctx, cfg, refresh, hub, alerts, fakeSrc, scopedPush)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pollOnce(ctx, cfg, refresh, hub, alerts, fakeSrc, scopedPush)
		}
	}
}

func refreshSources(ctx context.Context, cfg config.Config, refresh *discovery.Refreshing) error {
	if cfg.SourceMode == "fake" || cfg.SourceMode == "vmselect" {
		return nil
	}
	return refresh.Refresh(ctx)
}

func pollOnce(ctx context.Context, cfg config.Config, refresh *discovery.Refreshing, hub *httpapi.Hub, alerts *push.Dispatcher, fakeSrc *fake.FileSource, scopedPush chan [2]model.Snapshot) {
	start := time.Now()
	sources := buildSources(cfg, refresh, fakeSrc)
	if len(sources) == 0 {
		slog.Warn("no alert sources configured")
	}
	p := &aggregate.Poller{Sources: sources, Timeout: cfg.PollTimeout, Th: cfg.Mood, GroupWindow: cfg.GroupWindow, RunbookBase: cfg.RunbookBaseURL}
	fetches := pollFetches(ctx, cfg, p)
	for _, f := range fetches {
		v := 0.0
		if f.Reachable {
			v = 1
		}
		metrics.SourceUp.WithLabelValues(f.Name).Set(v)
	}
	snap := aggregate.Build(fetches, time.Now().UTC(), cfg.Mood, cfg.GroupWindow, cfg.RunbookBaseURL)
	snap.Silence = cfg.SilenceAllowed()
	prev := hub.Snapshot()
	events := hub.Update(snap)
	if scopedPush != nil {
		select {
		case scopedPush <- [2]model.Snapshot{prev, snap}:
		default:
			slog.Warn("scoped push queue full")
		}
	} else if alerts != nil {
		go alerts.Notify(ctx, events)
	}
	metrics.PollDuration.Observe(time.Since(start).Seconds())
}

func pollFetches(ctx context.Context, cfg config.Config, p *aggregate.Poller) []aggregate.ClusterFetch {
	fetches := p.Poll(ctx)
	if cfg.SourceMode == "vmselect" || cfg.SourceMode == "alertmanager" {
		return aggregate.ExpandByClusterLabel(fetches)
	}
	return fetches
}

func buildSources(cfg config.Config, refresh *discovery.Refreshing, fakeSrc *fake.FileSource) []source.Source {
	switch cfg.SourceMode {
	case "fake":
		if fakeSrc == nil {
			return nil
		}
		return []source.Source{fakeSrc}
	case "vmselect":
		if cfg.VMSelectURL == "" {
			slog.Error("VMSELECT_URL required")
			return nil
		}
		return []source.Source{&source.VMSelect{SelectURL: cfg.VMSelectURL}}
	default:
		return refresh.Snapshot()
	}
}

func prepareFake(cfg config.Config) *fake.FileSource {
	if cfg.SourceMode != "fake" {
		return nil
	}
	path := cfg.FakeAlertsPath
	if path == "" {
		for _, p := range []string{"config/samples/fake-alerts.json", "/config/samples/fake-alerts.json"} {
			if _, err := os.Stat(p); err == nil {
				path = p
				break
			}
		}
		if path == "" {
			path = "config/samples/fake-alerts.json"
		}
	}
	return &fake.FileSource{ClusterName: "demo", Path: path}
}

// clientcmdRestConfig loads kubeconfig when not in-cluster.
func clientcmdRestConfig() (*rest.Config, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	kubeCfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})
	return kubeCfg.ClientConfig()
}
