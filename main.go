package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"relay-monitor/internal/checker"
	"relay-monitor/internal/clientprofile"
	"relay-monitor/internal/config"
	"relay-monitor/internal/provider"
	"relay-monitor/internal/proxy"
	"relay-monitor/internal/scheduler"
	"relay-monitor/internal/server"
	"relay-monitor/internal/store"
)

// Thread-safe timestamped printer
var printMu sync.Mutex

func tprint(format string, args ...any) {
	printMu.Lock()
	defer printMu.Unlock()
	ts := time.Now().Format("15:04:05")
	fmt.Printf("[%s] %s\n", ts, fmt.Sprintf(format, args...))
}

// randomProxyKey returns a cryptographically random proxy API key. A guessable
// key (e.g. one derived from a timestamp) is unacceptable for a credential that
// gates the proxy, so a crypto/rand failure is fatal rather than silently
// downgraded to something weaker.
func randomProxyKey() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		log.Fatalf("generate proxy key: %v", err)
	}
	return "sk-relay-" + hex.EncodeToString(buf[:])
}

func main() {
	args := os.Args[1:]

	// Parse flags
	var (
		runAll      bool
		listOnly    bool
		fingerprint bool
		addMode     bool
		removeMode  bool
		serveMode   bool
	)
	var positional []string

	for _, a := range args {
		switch a {
		case "--all":
			runAll = true
		case "--list":
			listOnly = true
		case "--fingerprint":
			fingerprint = true
		case "--add":
			addMode = true
		case "--remove":
			removeMode = true
		case "--serve", "serve":
			serveMode = true
		case "--help", "-h":
			printUsage()
			return
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "Unknown option %s\n", a)
				os.Exit(2)
			}
			positional = append(positional, a)
		}
	}

	// No args = serve mode (dashboard is the default)
	if len(os.Args) == 1 {
		serveMode = true
	}

	// Load config
	cfg, err := config.LoadConfig("config.toml")
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		os.Exit(1)
	}

	// Load providers
	providers, err := config.LoadProviders(cfg.ProvidersFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "providers error: %v\n", err)
		os.Exit(1)
	}

	if addMode || removeMode {
		lock, lockErr := config.LockState(cfg.ProvidersFile + ".lock")
		online := errors.Is(lockErr, config.ErrInUse)
		if lockErr != nil && !online {
			log.Fatalf("lock providers: %v", lockErr)
		}
		if lock != nil {
			defer lock.Close()
		}
		providers, err = config.LoadProviders(cfg.ProvidersFile)
		if err != nil {
			log.Fatalf("load providers: %v", err)
		}
		if addMode {
			runAddProvider(cfg.ProvidersFile, providers, cfg, online)
		} else {
			runRemoveProvider(cfg.ProvidersFile, providers, cfg, online)
		}
		return
	}

	if len(providers) == 0 && !serveMode {
		fmt.Printf("No providers configured. Use --add or edit %s\n", cfg.ProvidersFile)
		return
	}

	// Create engine
	client, err := checker.NewClient(cfg.TLSCAFiles, cfg.OutboundProxyURL)
	if err != nil {
		log.Fatalf("upstream client: %v", err)
	}
	engine := &checker.Engine{
		Client:               client,
		MaxConcurrency:       cfg.MaxConcurrency,
		RequestInterval:      cfg.RequestInterval.Duration,
		MaxModelsPerProvider: cfg.MaxModelsPerProvider,
	}

	// Context with Ctrl+C handling
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("Interrupt received, shutting down...")
		cancel()
		<-sigCh
		os.Exit(1)
	}()

	// Serve mode: start dashboard
	if serveMode {
		runServe(ctx, cfg, engine, providers)
		return
	}
	versionCtx, cancelVersionRefresh := context.WithTimeout(ctx, 10*time.Second)
	if err := clientprofile.RefreshLatestVersions(versionCtx); err != nil {
		log.Printf("[clientprofile] latest CLI version refresh failed: %v", err)
	}
	cancelVersionRefresh()

	providers = slices.DeleteFunc(providers, func(p provider.Provider) bool { return p.Disabled })
	// CLI modes below
	if !runAll && !listOnly && len(positional) == 0 {
		providers = selectProviders(providers)
	} else if len(positional) > 0 {
		providers = filterByName(providers, positional)
	}

	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.Name
	}
	fmt.Printf("Testing %d providers: %s\n", len(providers), strings.Join(names, ", "))

	if listOnly {
		runListModels(ctx, engine, providers)
		return
	}
	if fingerprint {
		plan, err := store.ReadFingerprintPlan(filepath.Join(cfg.DataDir, "relay-monitor.db"), providers)
		if err != nil {
			log.Fatalf("读取巡检记录失败，未发送请求。请先完成面板巡检。%v", err)
		}
		tprint("能力回归 · %d 站 · %d 个模型", plan.Selected, plan.Models)
		for i, site := range plan.Stations {
			if ctx.Err() != nil {
				break
			}
			if site.Skip != "" {
				tprint("%s · 跳过 · %s", site.Name, site.Skip)
				continue
			}
			for _, r := range engine.RunFingerprintModels(ctx, providers[i], site.Targets, func(msg string) { tprint("%s", msg) }) {
				fmt.Printf("%s/%s · %d 分 · %s\n", site.Name, r.Model, r.TotalScore, provider.AssessmentLabel(r.Verdict))
			}
		}
		return
	}

	// Basic test mode (CLI)

	results := engine.RunBasicCheck(ctx, providers, func(msg string) { tprint("%s", msg) })

	order := make(map[string]int)
	for i, p := range providers {
		order[p.Name] = i
	}
	sort.Slice(results, func(i, j int) bool {
		return order[results[i].Provider] < order[results[j].Provider]
	})

	printReport(results)

	if ctx.Err() != nil {
		fmt.Println("\nTest interrupted, partial results shown above.")
	}
}

func runServe(ctx context.Context, cfg *config.AppConfig, engine *checker.Engine, providers []provider.Provider) {
	// Acquire the listening address before touching the database of another
	// running instance (startup recovery marks interrupted jobs).
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var workers sync.WaitGroup
	workers.Go(func() { clientprofile.RunVersionUpdater(ctx) })
	// Open SQLite
	dbPath := filepath.Join(cfg.DataDir, "relay-monitor.db")
	for _, lockPath := range []string{dbPath + ".lock", cfg.ProvidersFile + ".lock"} {
		lock, err := config.LockState(lockPath)
		if err != nil {
			log.Fatalf("lock state %s: %v", lockPath, err)
		}
		defer lock.Close()
	}
	st, err := store.New(dbPath)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer st.Close()
	if err := server.RecoverProviderCommit(st, cfg.ProvidersFile); err != nil {
		log.Fatalf("recover provider configuration: %v", err)
	}
	providers, err = config.LoadProviders(cfg.ProvidersFile)
	if err != nil {
		log.Fatalf("load providers: %v", err)
	}

	if err := st.Cleanup(cfg.RetentionDays); err != nil {
		log.Printf("cleanup: %v", err)
	}

	// Retention must run on a schedule, not only at startup: this is a
	// long-lived process, and check history grows between restarts.
	workers.Go(func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := st.Cleanup(cfg.RetentionDays); err != nil {
					log.Printf("cleanup: %v", err)
				}
			}
		}
	})

	// Apply offline configuration edits before any persisted snapshot is routable.
	for _, prov := range providers {
		if _, err := st.BindProvider(prov.Name, prov); err != nil {
			log.Fatalf("bind provider %q: %v", prov.Name, err)
		}
	}
	if _, statErr := os.Stat(cfg.ProvidersFile); statErr == nil {
		names := make([]string, len(providers))
		for i, prov := range providers {
			names[i] = prov.Name
		}
		if err := st.DeleteProvidersExcept(names); err != nil {
			log.Fatalf("reconcile removed providers: %v", err)
		}
	} else if !os.IsNotExist(statErr) {
		log.Fatalf("stat providers file: %v", statErr)
	}
	// Create server
	srv, err := server.New(cfg, st, engine, providers)
	if err != nil {
		log.Fatalf("create server: %v", err)
	}

	// Set up proxy if enabled
	var p *proxy.Proxy
	if cfg.Proxy.Enabled {
		proxyCfg := cfg.Proxy
		// Auto-generate API key if empty
		if proxyCfg.APIKey == "" {
			proxyCfg.APIKey = randomProxyKey()
			keyPath := filepath.Join(cfg.DataDir, "proxy-api.key")
			if err := writeSessionKey(keyPath, proxyCfg.APIKey); err != nil {
				log.Fatalf("save generated proxy key: %v", err)
			}
			log.Printf("Generated proxy API key is available to the service owner in %s", keyPath)
		}
		p = proxy.New(&proxyCfg, engine.Client, st)
		srv.SetProxy(p)

		srv.LoadRoutingTable()
		log.Printf("Proxy: http://%s/v1", cfg.Listen)
	}

	// Start a scheduled full check only when due.
	// The callback re-reads the live provider list on every tick. Closing over
	// the startup slice would freeze the scheduler on a snapshot taken at boot,
	// so anything added, edited, disabled or deleted through the dashboard would
	// never reach a scheduled check until the process restarted.
	sched := scheduler.New(cfg.CheckInterval.Duration, func(sctx context.Context) {
		if err := srv.ReloadProviders(); err != nil {
			log.Printf("reload providers: %v", err)
		}
		mode := checker.ModeFull
		if due, err := st.NeedsFullCheck(); err == nil && !due {
			mode = checker.ModeQuick
		}
		srv.RunCheckAndStore(sctx, srv.ProvidersSnapshot(), "scheduled", mode)
	})
	srv.SetScheduler(sched)

	// Start scheduler in background
	last, err := st.LastScheduledCheck()
	if err != nil {
		log.Printf("read last scheduled check: %v", err)
	}
	// An empty snapshot after a failed check still has a scheduled timestamp.
	// Repeated restarts must not launch another sweep before the interval.
	workers.Go(func() { sched.Start(ctx, last) })
	err = srv.Serve(ctx, listener)
	stop()
	srv.StopJobs()
	workers.Wait()
	if p != nil {
		p.Traces().Stop()
	}
	if err != nil {
		log.Printf("server: %v", err)
	}

}

// Each generated key lasts for one process lifetime. Use a private replacement
// file so restarting never exposes the new key through an old file's permissions.
func writeSessionKey(path, key string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".proxy-key-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = fmt.Fprintln(f, key)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func filterByName(providers []provider.Provider, names []string) []provider.Provider {
	nameSet := make(map[string]bool)
	for _, n := range names {
		nameSet[strings.ToLower(n)] = true
	}
	var filtered []provider.Provider
	for _, p := range providers {
		if nameSet[strings.ToLower(p.Name)] {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		fmt.Println("No matching providers. Available:")
		for _, p := range providers {
			fmt.Printf("  %s\n", p.Name)
		}
		os.Exit(1)
	}
	return filtered
}

func printUsage() {
	fmt.Println(`relay-monitor — relay station monitoring tool

Usage:
  relay-monitor                  Start dashboard (default)
  relay-monitor serve            Start dashboard
  relay-monitor --all            CLI: test all providers
  relay-monitor --list           CLI: list models only
  relay-monitor --fingerprint    CLI: fingerprint mode
  relay-monitor --add            Add a new provider
  relay-monitor --remove         Remove a provider
  relay-monitor <name> ...       CLI: test specific providers`)
}

func selectProviders(providers []provider.Provider) []provider.Provider {
	fmt.Println("\nAvailable providers:")
	fmt.Println("   0. Test all")
	for i, p := range providers {
		tag := ""
		if p.APIFormat == "responses" {
			tag = " [responses]"
		}
		fmt.Printf("  %2d. %s%s\n", i+1, p.Name, tag)
	}

	fmt.Print("\nEnter numbers (comma/space separated, 0=all, enter=all): ")
	var input string
	fmt.Scanln(&input)
	input = strings.TrimSpace(input)
	if input == "" || input == "0" {
		return providers
	}

	parts := strings.FieldsFunc(input, func(r rune) bool {
		return r == ',' || r == ' '
	})

	var selected []provider.Provider
	seen := make(map[int]bool)
	for _, s := range parts {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
			continue
		}
		if n == 0 {
			return providers
		}
		if n >= 1 && n <= len(providers) && !seen[n] {
			selected = append(selected, providers[n-1])
			seen[n] = true
		}
	}
	if len(selected) == 0 {
		return providers
	}
	return selected
}

func runListModels(ctx context.Context, engine *checker.Engine, providers []provider.Provider) {
	type listResult struct {
		name   string
		models []string
		err    string
	}

	results := make([]listResult, len(providers))
	var wg sync.WaitGroup

	sem := make(chan struct{}, max(1, engine.MaxConcurrency))
	for i, p := range providers {
		wg.Add(1)
		go func(i int, p provider.Provider) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			providerCtx := provider.WithOutboundProxy(ctx, p.UseOutboundProxy)
			models, err := engine.FetchModels(providerCtx, p.BaseURL, p.APIKey, p.ClientProfile())
			r := listResult{name: p.Name}
			if err != nil {
				r.err = err.Error()
			} else {
				r.models = models
			}
			results[i] = r
		}(i, p)
	}
	wg.Wait()

	for _, r := range results {
		fmt.Printf("\n--- %s ---\n", r.name)
		if r.err != "" {
			fmt.Printf("  (error: %s)\n", r.err)
			continue
		}
		for _, m := range r.models {
			skip := ""
			if provider.ShouldSkip(m) {
				skip = "  [SKIP]"
			}
			fmt.Printf("  %s  [%s]%s\n", m, provider.IdentifyVendor(m), skip)
		}
	}
}

func printReport(results []*checker.ProviderResult) {
	fmt.Println()
	fmt.Println(strings.Repeat("=", 70))
	fmt.Printf("  Report  %s\n", time.Now().Format("2006-01-02 15:04"))
	fmt.Println(strings.Repeat("=", 70))

	type modelEntry struct {
		provider string
		model    string
		status   string
		correct  bool
		latency  int64
		answer   string
		err      string
	}

	vendorMap := make(map[string][]modelEntry)
	for _, pr := range results {
		for _, r := range pr.Results {
			ans := checker.TruncateRunes(r.Answer, 40)
			ans = strings.ReplaceAll(ans, "\n", " ")
			errMsg := checker.TruncateRunes(r.Error, 60)
			vendorMap[r.Vendor] = append(vendorMap[r.Vendor], modelEntry{
				provider: pr.Provider,
				model:    r.Model,
				status:   r.Status,
				correct:  r.Correct,
				latency:  r.LatencyMs,
				answer:   ans,
				err:      errMsg,
			})
		}
	}

	vendors := make([]string, 0, len(vendorMap))
	for v := range vendorMap {
		vendors = append(vendors, v)
	}
	sort.Strings(vendors)

	for _, vendor := range vendors {
		items := vendorMap[vendor]
		correctCount := 0
		for _, x := range items {
			if x.correct {
				correctCount++
			}
		}
		fmt.Printf("\n--- %s (%d/%d correct) ---\n", vendor, correctCount, len(items))

		sort.Slice(items, func(i, j int) bool {
			if items[i].correct != items[j].correct {
				return items[i].correct
			}
			if (items[i].status == "ok") != (items[j].status == "ok") {
				return items[i].status == "ok"
			}
			return items[i].latency < items[j].latency
		})

		for _, x := range items {
			if x.status == "ok" {
				tag := "WRONG"
				if x.correct {
					tag = " OK "
				}
				fmt.Printf("  [%s] %6.2fs  %-12s  %s\n", tag, float64(x.latency)/1000, x.provider, x.model)
				if !x.correct {
					fmt.Printf("         answer: %s\n", x.answer)
				}
			} else {
				fmt.Printf("  [FAIL]         %-12s  %s  %s\n", x.provider, x.model, x.err)
			}
		}
	}

	fmt.Printf("\n%s\n", strings.Repeat("=", 70))
	fmt.Println("  Best 2 per vendor")
	fmt.Println(strings.Repeat("=", 70))
	for _, vendor := range vendors {
		items := vendorMap[vendor]
		var correctItems []modelEntry
		for _, x := range items {
			if x.correct {
				correctItems = append(correctItems, x)
			}
		}
		sort.Slice(correctItems, func(i, j int) bool {
			return correctItems[i].latency < correctItems[j].latency
		})
		if len(correctItems) == 0 {
			fmt.Printf("  %s: no available models\n", vendor)
			continue
		}
		top := correctItems
		if len(top) > 2 {
			top = top[:2]
		}
		for i, x := range top {
			fmt.Printf("  %s #%d: %s/%s (%.2fs)\n", vendor, i+1, x.provider, x.model, float64(x.latency)/1000)
		}
	}
}

// Interactive CLI changes go through the live owner when the service is
// running, so a stale file snapshot cannot undo a dashboard edit.
func submitProviderChange(cfg *config.AppConfig, method, path string, form url.Values) error {
	host, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return err
	}
	if host == "" || net.ParseIP(host).IsUnspecified() {
		host = "127.0.0.1"
	}
	if host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("manage this listener through its authenticated dashboard")
	}
	req, err := http.NewRequest(method, "http://"+net.JoinHostPort(host, port)+path, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cfg.AdminPassword != "" {
		req.SetBasicAuth("admin", cfg.AdminPassword)
	}
	client := &http.Client{Timeout: 45 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("dashboard returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func runAddProvider(path string, providers []provider.Provider, cfg *config.AppConfig, online bool) {
	fmt.Println("\n=== Add Provider ===")
	name := prompt("Name: ")
	if name == "" {
		fmt.Println("Cancelled")
		return
	}
	baseURL := prompt("Base URL (e.g. https://example.com/v1): ")
	if baseURL == "" {
		fmt.Println("Cancelled")
		return
	}
	apiKey := prompt("API Key (sk-xxx): ")
	if apiKey == "" {
		fmt.Println("Cancelled")
		return
	}
	fmtStr := prompt("API format (enter=chat, r=responses): ")
	clientStr := prompt("Client mode (enter=generic, c=codex, cc=claude_code, a=CC/CX auto): ")

	if !config.ValidBaseURL(baseURL) || !provider.ValidName(name) {
		fmt.Fprintln(os.Stderr, "Invalid provider name or URL")
		return
	}
	for _, p := range providers {
		if strings.EqualFold(p.Name, name) || config.SameHost(p.BaseURL, baseURL) {
			fmt.Fprintln(os.Stderr, "Duplicate provider name or host")
			return
		}
	}
	entry := provider.Provider{Name: name, BaseURL: baseURL, APIKey: apiKey}
	if strings.HasPrefix(strings.ToLower(fmtStr), "r") {
		entry.APIFormat = "responses"
	}
	switch strings.ToLower(strings.TrimSpace(clientStr)) {
	case "c", "codex":
		entry.ClientMode = provider.ClientModeCodex
	case "cc", "claude", "claude_code", "claude-code":
		entry.ClientMode = provider.ClientModeClaudeCode
	case "a", "auto":
		entry.ClientMode = provider.ClientModeAuto
	}

	if online {
		if err := submitProviderChange(cfg, http.MethodPost, "/api/v1/providers", url.Values{"name": {entry.Name}, "base_url": {entry.BaseURL}, "api_key": {entry.APIKey}, "api_format": {entry.APIFormat}, "client_mode": {entry.ClientMode}}); err != nil {
			log.Fatalf("add provider: %v", err)
		}
		fmt.Printf("Added %s\n", name)
		return
	}
	fmt.Printf("Validating %s...\n", name)
	client, err := checker.NewClient(cfg.TLSCAFiles, cfg.OutboundProxyURL)
	if err != nil {
		log.Fatalf("upstream client: %v", err)
	}
	engine := &checker.Engine{Client: client}
	models, err := engine.FetchModels(context.Background(), baseURL, apiKey, clientprofile.Config{Mode: entry.ClientMode})
	if err != nil {
		fmt.Printf("  %s\n", err)
		confirm := prompt("Add anyway? (y/N): ")
		if strings.ToLower(confirm) != "y" {
			fmt.Println("Cancelled")
			return
		}
	} else {
		fmt.Printf("  OK, %d models found\n", len(models))
	}

	providers = append(providers, entry)
	if err := config.SaveProviders(path, providers); err != nil {
		fmt.Fprintf(os.Stderr, "save error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Added %s, total %d providers. Config: %s\n", name, len(providers), path)
}

func runRemoveProvider(path string, providers []provider.Provider, cfg *config.AppConfig, online bool) {
	if len(providers) == 0 {
		fmt.Println("No providers to remove.")
		return
	}
	fmt.Println("\n=== Remove Provider ===")
	for i, p := range providers {
		fmt.Printf("  %2d. %s  (%s)\n", i+1, p.Name, p.BaseURL)
	}

	raw := prompt("\nNumbers to remove (comma/space separated): ")
	if raw == "" {
		fmt.Println("Cancelled")
		return
	}

	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' })
	toRemove := make(map[int]bool)
	for _, s := range parts {
		var n int
		if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n >= 1 && n <= len(providers) {
			toRemove[n-1] = true
		}
	}
	if len(toRemove) == 0 {
		fmt.Println("No valid selection")
		return
	}

	var names []string
	for i := range toRemove {
		names = append(names, providers[i].Name)
	}
	confirm := prompt(fmt.Sprintf("Delete %s? (y/N): ", strings.Join(names, ", ")))
	if strings.ToLower(confirm) != "y" {
		fmt.Println("Cancelled")
		return
	}

	if online {
		for _, name := range names {
			if err := submitProviderChange(cfg, http.MethodDelete, "/api/v1/providers/"+url.PathEscape(name), nil); err != nil {
				log.Fatalf("delete %s: %v", name, err)
			}
		}
		fmt.Printf("Removed %d providers\n", len(names))
		return
	}
	var remaining []provider.Provider
	for i, p := range providers {
		if !toRemove[i] {
			remaining = append(remaining, p)
		}
	}
	if err := config.SaveProviders(path, remaining); err != nil {
		fmt.Fprintf(os.Stderr, "save error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Removed %d, %d remaining.\n", len(toRemove), len(remaining))
}

func prompt(label string) string {
	fmt.Print(label)
	var s string
	fmt.Scanln(&s)
	return strings.TrimSpace(s)
}
