package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Aloeidae/ton-pages/internal/audit"
	"github.com/Aloeidae/ton-pages/internal/bag"
	"github.com/Aloeidae/ton-pages/internal/dns"
	"github.com/Aloeidae/ton-pages/internal/pinner"
	"github.com/Aloeidae/ton-pages/internal/preview"
	"github.com/Aloeidae/ton-pages/internal/publish"
	"github.com/Aloeidae/ton-pages/internal/scaffold"
	"github.com/Aloeidae/ton-pages/internal/seeder"
	"github.com/Aloeidae/ton-pages/internal/verify"
)

var (
	newSeedRunner          = seeder.NewRunner
	newPinnerClient        = pinner.NewClient
	discoverProviders      = pinner.DiscoverProviders
	resolveOnChainDNS      = dns.ResolveOnChain
	inspectStorageContract = pinner.InspectStorageContractV1
)

var Version = "0.3.0"

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printRootUsage(stdout)
		return 0
	}

	cmd := args[0]
	rest := args[1:]

	var err error
	switch cmd {
	case "init":
		err = runInit(rest, stdout, stderr)
	case "audit":
		err = runAudit(rest, stdout, stderr)
	case "publish":
		err = runPublish(ctx, rest, stdout, stderr)
	case "pack":
		err = runPack(rest, stdout, stderr)
	case "preview":
		err = runPreview(ctx, rest, stdout, stderr)
	case "seed":
		err = runSeed(ctx, rest, stdout, stderr)
	case "providers":
		err = runProviders(ctx, rest, stdout, stderr)
	case "pin":
		err = runPin(ctx, rest, stdout, stderr)
	case "dns-update":
		err = runDNSUpdate(ctx, rest, stdout, stderr)
	case "deploy":
		err = runDeploy(ctx, rest, stdout, stderr)
	case "rollback":
		err = runRollback(ctx, rest, stdout, stderr)
	case "history":
		err = runHistory(rest, stdout, stderr)
	case "verify":
		err = runVerify(ctx, rest, stdout, stderr)
	case "status":
		err = runStatus(ctx, rest, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "ton-pages %s\n", Version)
		return 0
	case "help", "--help", "-h":
		printRootUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		printRootUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if !errors.Is(err, errSilentExit) {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	return 0
}

var errSilentExit = errors.New("exit non-zero")

func printRootUsage(w io.Writer) {
	fmt.Fprintln(w, "ton-pages - static site deployment toolchain for .ton Sites")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  ton-pages <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  init        Scaffold a zero-dependency Tonnet-ready site (minimal, landing, spa)")
	fmt.Fprintln(w, "  audit       Check a static site for clearnet assets, broken links, and dotfiles")
	fmt.Fprintln(w, "  publish     One-command wizard: pack, auto-seed, 1-tap TonConnect approve, and live sync")
	fmt.Fprintln(w, "  pack        Pack a static site into a real TON Storage bag or verify one")
	fmt.Fprintln(w, "  preview     Serve a packed TON Storage bag locally with redirects and SPA routing")
	fmt.Fprintln(w, "  seed        Seed a packed TON Storage bag over ADNL/DHT until synced or duration ends")
	fmt.Fprintln(w, "  providers   Discover live mainnet TON Storage providers from mytonprovider.org")
	fmt.Fprintln(w, "  pin         Pin a bag via TON Storage providers (ADNL/RLDP) or HTTP gateways")
	fmt.Fprintln(w, "  dns-update  Build TEP-81 TON DNS and optional PagesRegistry update payloads")
	fmt.Fprintln(w, "  deploy      Run pack, pin, release recording, DNS update, and live verification")
	fmt.Fprintln(w, "  rollback    List releases or roll back a .ton domain to a prior verified bag")
	fmt.Fprintln(w, "  history     Show recorded deployment history")
	fmt.Fprintln(w, "  verify      Verify live .ton DNS records, ADNL/RLDP reachability, or HTTP gateways")
	fmt.Fprintln(w, "  status      Check live .ton domain + Storage Contract V1 or recorded provider leases")
	fmt.Fprintln(w, "  version     Print CLI version")
}

func runInit(args []string, stdout, stderr io.Writer) error {
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i:]...)
			break
		}
		positional = append(positional, args[i])
	}

	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", "", "target directory (defaults to current directory)")
	tmpl := fs.String("template", scaffold.TemplateMinimal, "starter template: minimal, landing, or spa")
	force := fs.Bool("force", false, "overwrite existing files")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	restPos := append(positional, fs.Args()...)
	if *dir == "" && len(restPos) >= 1 {
		*dir = restPos[0]
	}
	if strings.TrimSpace(*dir) == "" {
		*dir = "."
	}

	res, err := scaffold.Init(scaffold.Options{
		Dir:      *dir,
		Template: *tmpl,
		Force:    *force,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSON(stdout, res)
	}
	fmt.Fprintf(stdout, "Initialized %s template in %s\n", res.Template, res.Dir)
	for _, f := range res.Files {
		fmt.Fprintf(stdout, "  + %s\n", f)
	}
	fmt.Fprintf(stdout, "\nNext: ton-pages audit %s && ton-pages publish %s mysite.ton\n", *dir, *dir)
	return nil
}

func runAudit(args []string, stdout, stderr io.Writer) error {
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i:]...)
			break
		}
		positional = append(positional, args[i])
	}

	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", "", "static site directory to audit")
	strict := fs.Bool("strict", false, "fail on warnings as well as errors")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	restPos := append(positional, fs.Args()...)
	if *dir == "" && len(restPos) >= 1 {
		*dir = restPos[0]
	}
	if strings.TrimSpace(*dir) == "" {
		return errors.New("usage: ton-pages audit <dir> [--strict] [--json]")
	}

	rep, err := audit.Run(*dir)
	if err != nil {
		return err
	}
	failed := rep.Errors > 0 || (*strict && rep.Warnings > 0)

	if *jsonOut {
		_ = writeJSON(stdout, rep)
		if failed {
			return errSilentExit
		}
		return nil
	}

	fmt.Fprintf(stdout, "Audited %s (%d files): %d errors, %d warnings\n", rep.Dir, rep.FilesScanned, rep.Errors, rep.Warnings)
	if len(rep.Findings) > 0 {
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "SEVERITY\tCODE\tFILE\tMESSAGE\n")
		for _, f := range rep.Findings {
			loc := f.File
			if f.Line > 0 {
				loc = fmt.Sprintf("%s:%d", f.File, f.Line)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", strings.ToUpper(f.Severity), f.Code, loc, f.Message)
		}
		_ = tw.Flush()
	}
	if failed {
		return fmt.Errorf("audit failed (%d errors, %d warnings)", rep.Errors, rep.Warnings)
	}
	return nil
}

func runPublish(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	// Support both `ton-pages publish ./site myapp.ton [flags]` and flag-only invocation.
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i:]...)
			break
		}
		positional = append(positional, args[i])
	}

	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", "", "source static site directory")
	domain := fs.String("domain", "", "target .ton domain")
	owner := fs.String("owner", "", "owner TON wallet address (optional if connecting via TonConnect)")
	ownerAlias := fs.String("owner-address", "", "alias for --owner")
	dnsAddr := fs.String("dns-address", "", "optional explicit .ton DNS NFT address")
	providers := fs.String("providers", "auto", "comma-separated providers or 'auto'")
	replicas := fs.Int("replicas", pinner.DefaultReplicas, "storage replicas")
	leaseDays := fs.Int("lease-days", pinner.DefaultLeaseDays, "storage lease duration in days")
	spa := fs.Bool("spa", true, "enable SPA fallback routing to index.html")
	stateDir := fs.String("state-dir", ".ton-pages", "state and bag output directory")
	globalConfig := fs.String("global-config", "", "TON global config path or URL")
	registry := fs.String("registry", pinner.DefaultProviderRegistryURL, "provider discovery registry URL")
	listen := fs.String("listen", "127.0.0.1:8090", "local publish wizard listen address")
	seedListen := fs.String("seed-listen", seeder.DefaultListenAddr, "UDP listen address for embedded ADNL/DHT seeder")
	publicIP := fs.String("public-ip", "", "optional public IP to publish in TON DHT for inbound seeding")
	noAudit := fs.Bool("no-audit", false, "skip automatic pre-flight Tonnet site audit")
	noOpen := fs.Bool("no-open", false, "do not auto-open the browser")
	timeout := fs.Duration("timeout", publish.DefaultTimeout, "probe timeout")
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}

	restPos := append(positional, fs.Args()...)
	if *dir == "" && len(restPos) >= 1 {
		*dir = restPos[0]
	}
	if *domain == "" && len(restPos) >= 2 {
		*domain = restPos[1]
	}
	if strings.TrimSpace(*dir) == "" || strings.TrimSpace(*domain) == "" {
		return errors.New("usage: ton-pages publish <dir> <domain.ton> [--owner EQ...]")
	}
	ownerVal := strings.TrimSpace(*owner)
	if ownerVal == "" {
		ownerVal = strings.TrimSpace(*ownerAlias)
	}

	pub := publish.New(publish.Options{
		SourceDir:      *dir,
		Domain:         *domain,
		StateDir:       *stateDir,
		OwnerAddress:   ownerVal,
		DNSAddress:     *dnsAddr,
		Providers:      splitCSV(*providers),
		Replicas:       *replicas,
		LeaseDays:      *leaseDays,
		SPA:            *spa,
		GlobalConfig:   *globalConfig,
		RegistryURL:    *registry,
		ListenAddr:     *listen,
		SeedListenAddr: *seedListen,
		PublicIP:       *publicIP,
		NoAudit:        *noAudit,
		Timeout:        *timeout,
	})

	fmt.Fprintf(stdout, "Packing %s and probing mainnet TON Storage providers...\n", *dir)
	if err := pub.Prepare(ctx); err != nil {
		return err
	}
	url, err := pub.Start(ctx)
	if err != nil {
		_ = pub.Close(context.Background())
		return err
	}
	defer pub.Close(context.Background())

	snap := pub.Snapshot()
	fmt.Fprintf(stdout, "\nPublish Wizard: %s\n", url)
	fmt.Fprintf(stdout, "Local Preview:  %s/preview/\n", url)
	fmt.Fprintf(stdout, "Domain:         %s (DNS NFT: %s)\n", snap.Domain, snap.DNSAddress)
	if snap.DNSOwnerAddress != "" {
		fmt.Fprintf(stdout, "DNS Owner:      %s\n", snap.DNSOwnerAddress)
	}
	fmt.Fprintf(stdout, "Bag ID:         %s\n", snap.BagID)
	seederSummary := "stopped"
	if snap.SeederActive {
		if snap.SeederMode == seeder.ModeDHTInbound && snap.SeederAddr != "" {
			seederSummary = fmt.Sprintf("dht-inbound (%s)", snap.SeederAddr)
		} else {
			seederSummary = "nat-outbound traversal"
		}
	} else if snap.SeederError != "" {
		seederSummary = "error: " + snap.SeederError
	}
	fmt.Fprintf(stdout, "Providers:      %d selected (seeder: %s)\n", len(snap.Providers), seederSummary)
	if snap.Audit != nil {
		fmt.Fprintf(stdout, "Audit:          %d errors, %d warnings (%d files scanned)\n", snap.Audit.Errors, snap.Audit.Warnings, snap.Audit.FilesScanned)
	}
	fmt.Fprintf(stdout, "Est. Cost:      %.4f TON (%d days, includes refundable gas reserve)\n", float64(snap.TotalCostNanoton)/1e9, snap.LeaseDays)
	fmt.Fprintf(stdout, "\nOpen %s to approve in one tap. Press Ctrl+C once all providers reach 100%%.\n", url)

	if !*noOpen {
		_ = publish.OpenBrowser(url)
	}

	<-ctx.Done()
	return nil
}

func runPack(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pack", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", "", "source static site directory")
	out := fs.String("out", filepath.Join(".ton-pages", "bag"), "output bag directory")
	chunkSize := fs.Int64("chunk-size", bag.DefaultChunkSize, "TON Storage piece size in bytes")
	spa := fs.Bool("spa", false, "enable SPA fallback routing to index.html")
	includeDotfiles := fs.Bool("include-dotfiles", false, "include dotfiles except .git")
	description := fs.String("description", "", "optional TON Storage bag description")
	verifyOnly := fs.Bool("verify", false, "verify an existing bag directory against its TON Storage Merkle root and bagId")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	setFlags := visitedFlags(fs)
	if *verifyOnly {
		target := *out
		if setFlags["dir"] && !setFlags["out"] {
			target = *dir
		}
		res, err := bag.Verify(target)
		if *jsonOut && res != nil {
			_ = writeJSON(stdout, res)
			if err != nil {
				return errSilentExit
			}
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "VERIFIED %s\n", res.BagID)
		fmt.Fprintf(stdout, "Files checked:  %d\n", res.CheckedFiles)
		fmt.Fprintf(stdout, "Pieces checked: %d\n", res.CheckedChunks)
		return nil
	}

	if strings.TrimSpace(*dir) == "" {
		return errors.New("--dir is required")
	}

	manifest, err := bag.Pack(bag.PackOptions{
		SourceDir:       *dir,
		OutDir:          *out,
		ChunkSize:       *chunkSize,
		SPA:             *spa,
		IncludeDotfiles: *includeDotfiles,
		Description:     *description,
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		return writeJSON(stdout, manifest)
	}

	fmt.Fprintf(stdout, "Bag ID:      %s\n", manifest.BagID)
	fmt.Fprintf(stdout, "Merkle Root: %s\n", manifest.RootHash)
	fmt.Fprintf(stdout, "Header Hash: %s\n", manifest.HeaderHash)
	fmt.Fprintf(stdout, "Files:       %d\n", len(manifest.Files))
	fmt.Fprintf(stdout, "Total Size:  %d bytes (data: %d bytes, header: %d bytes)\n", manifest.TotalSize, manifest.DataSize, manifest.HeaderSize)
	fmt.Fprintf(stdout, "Pieces:      %d (%d bytes/piece)\n", manifest.ChunkCount, manifest.ChunkSize)
	if manifest.Routing.SPA {
		fmt.Fprintf(stdout, "SPA Mode:    enabled (fallback: %s)\n", fallbackLabel(manifest.Routing.Fallback))
	}
	fmt.Fprintf(stdout, "Output:      %s\n", *out)
	return nil
}

func runPreview(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("preview", flag.ContinueOnError)
	fs.SetOutput(stderr)

	bagDir := fs.String("bag", filepath.Join(".ton-pages", "bag"), "path to packed bag directory")
	listen := fs.String("listen", preview.DefaultListenAddr, "HTTP listen address")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*bagDir) == "" {
		return errors.New("--bag is required")
	}

	return preview.ListenAndServe(ctx, *bagDir, *listen, func(addr string, m *bag.Manifest) {
		fmt.Fprintf(stdout, "Preview:  http://%s\n", addr)
		fmt.Fprintf(stdout, "Bag ID:   %s\n", m.BagID)
		fmt.Fprintf(stdout, "Files:    %d (SPA: %v, redirects: %d)\n", len(m.Files), m.Routing.SPA, len(m.Routing.Redirects))
	})
}

func runSeed(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	fs.SetOutput(stderr)

	bagDir := fs.String("bag", filepath.Join(".ton-pages", "bag"), "path to packed bag directory")
	listen := fs.String("listen", seeder.DefaultListenAddr, "UDP listen address for ADNL/DHT seeding")
	publicIP := fs.String("public-ip", "", "optional public IP to publish in TON DHT for inbound seeding")
	globalConfig := fs.String("global-config", "", "TON global.config.json URL or file path (defaults to mainnet)")
	duration := fs.Duration("duration", seeder.DefaultDuration, "maximum seeding duration")
	untilSynced := fs.Bool("until-synced", false, "poll providers until min-replicas report 100% synced, then exit")
	providersRaw := fs.String("providers", "", "comma-separated provider keys, HTTP gateway URLs, or 'auto' to poll when --until-synced is set")
	autoProviders := fs.Bool("auto-providers", false, "automatically discover live mainnet TON Storage providers")
	registry := fs.String("registry", pinner.DefaultProviderRegistryURL, "provider discovery registry API URL")
	minUptime := fs.Float64("min-uptime", pinner.DefaultDiscoverMinUptime, "minimum provider uptime percentage for auto discovery")
	statePath := fs.String("state", filepath.Join(".ton-pages", "state.json"), "optional state.json path for contract address lookup")
	minReplicas := fs.Int("min-replicas", seeder.DefaultMinReplicas, "minimum synced providers required for --until-synced")
	pollInterval := fs.Duration("poll-interval", seeder.DefaultPollInterval, "provider status poll interval when --until-synced is set")
	timeout := fs.Duration("timeout", seeder.DefaultTimeout, "timeout per provider status poll")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*bagDir) == "" {
		return errors.New("--bag is required")
	}

	providers, err := resolveProvidersArg(ctx, *providersRaw, *autoProviders, *minReplicas, *registry, *minUptime, *timeout)
	if err != nil {
		return err
	}

	runner := newSeedRunner()
	res, err := runner.Run(ctx, seeder.Options{
		BagDir:       *bagDir,
		ListenAddr:   *listen,
		PublicIP:     *publicIP,
		GlobalConfig: *globalConfig,
		Duration:     *duration,
		UntilSynced:  *untilSynced,
		Providers:    providers,
		StatePath:    *statePath,
		MinReplicas:  *minReplicas,
		PollInterval: *pollInterval,
		Timeout:      *timeout,
	})

	if *jsonOut && res != nil {
		_ = writeJSON(stdout, res)
		if err != nil {
			return errSilentExit
		}
		return nil
	}
	if res != nil {
		fmt.Fprintf(stdout, "Bag ID:      %s\n", res.BagID)
		fmt.Fprintf(stdout, "ADNL ID:     %s\n", res.ADNLID)
		fmt.Fprintf(stdout, "Listen:      %s\n", res.ListenAddr)
		if res.Mode != "" {
			if res.PublicAddr != "" {
				fmt.Fprintf(stdout, "Reachability: %s (%s)\n", res.Mode, res.PublicAddr)
			} else {
				fmt.Fprintf(stdout, "Reachability: %s\n", res.Mode)
			}
		}
		fmt.Fprintf(stdout, "Pieces:      %d (%d bytes)\n", res.PieceCount, res.TotalSize)
		fmt.Fprintf(stdout, "Stop Reason: %s (%dms, uploaded %d bytes, peers %d)\n", res.StopReason, res.ElapsedMs, res.UploadedBytes, res.PeersSeen)
		if res.UntilSynced {
			fmt.Fprintf(stdout, "Synced:      %d/%d providers (polls: %d)\n", res.SyncedReplicas, res.MinReplicas, res.PollCount)
		}
	}
	return err
}

func runProviders(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("providers", flag.ContinueOnError)
	fs.SetOutput(stderr)

	limit := fs.Int("limit", pinner.DefaultDiscoverLimit, "maximum number of providers to return")
	minUptime := fs.Float64("min-uptime", pinner.DefaultDiscoverMinUptime, "minimum provider uptime percentage")
	minFreeGB := fs.Float64("min-free-gb", 0, "minimum free storage space in GB")
	registry := fs.String("registry", pinner.DefaultProviderRegistryURL, "provider discovery registry API URL")
	format := fs.String("format", "table", "output format: table, csv, or json")
	timeout := fs.Duration("timeout", pinner.DefaultDiscoverTimeout, "registry HTTP request timeout")
	jsonOut := fs.Bool("json", false, "output JSON (shorthand for --format json)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	outFormat := strings.ToLower(strings.TrimSpace(*format))
	if *jsonOut {
		outFormat = "json"
	}
	switch outFormat {
	case "table", "csv", "json":
	default:
		return fmt.Errorf("invalid --format %q: expected table, csv, or json", *format)
	}

	providers, err := discoverProviders(ctx, pinner.DiscoverOptions{
		RegistryURL: *registry,
		Limit:       *limit,
		MinUptime:   *minUptime,
		MinFreeGB:   *minFreeGB,
		Timeout:     *timeout,
	})
	if err != nil {
		return err
	}

	switch outFormat {
	case "json":
		return writeJSON(stdout, providers)
	case "csv":
		fmt.Fprintln(stdout, pinner.FormatProvidersCSV(providers))
		return nil
	default:
		if len(providers) == 0 {
			fmt.Fprintln(stdout, "No eligible TON Storage providers found.")
			return nil
		}
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "URI\tLOCATION\tUPTIME\tRATING\tFREE (GB)\tPRICE (NANOTON)\n")
		for _, p := range providers {
			fmt.Fprintf(tw, "%s\t%s\t%.2f%%\t%.2f\t%.1f\t%d\n",
				p.URI,
				p.LocationLabel(),
				p.Uptime,
				p.Rating,
				p.FreeSpaceGB,
				p.PriceNanoton,
			)
		}
		return tw.Flush()
	}
}

func runPin(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("pin", flag.ContinueOnError)
	fs.SetOutput(stderr)

	bagRef := fs.String("bag", "", "bagId (64 hex chars) or path to packed bag directory")
	providersRaw := fs.String("providers", "", "comma-separated TON Storage provider URIs (ton://<hex>, provider:<hex>), HTTP gateway URLs, or 'auto'")
	autoProviders := fs.Bool("auto-providers", false, "automatically discover live mainnet TON Storage providers")
	registry := fs.String("registry", pinner.DefaultProviderRegistryURL, "provider discovery registry API URL")
	minUptime := fs.Float64("min-uptime", pinner.DefaultDiscoverMinUptime, "minimum provider uptime percentage for auto discovery")
	replicas := fs.Int("replicas", pinner.DefaultReplicas, "required independent replicas")
	maxPrice := fs.Uint64("max-price-nanoton", 0, "maximum lease price per provider in nanoton (0 = unlimited)")
	leaseDays := fs.Int("lease-days", pinner.DefaultLeaseDays, "storage lease duration in days")
	ownerAddr := fs.String("owner-address", "", "TON wallet address that owns the on-chain Storage V1 contract (required for native TON providers)")
	globalConfig := fs.String("global-config", "", "TON global.config.json URL or file path (defaults to mainnet for native TON providers)")
	domain := fs.String("domain", "", "optional .ton domain to associate in state")
	statePath := fs.String("state", filepath.Join(".ton-pages", "state.json"), "state file path")
	timeout := fs.Duration("timeout", pinner.DefaultTimeout, "request timeout per provider")
	dryRun := fs.Bool("dry-run", false, "probe and select providers without uploading or building contract tx")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*bagRef) == "" {
		return errors.New("--bag is required")
	}
	providers, err := resolveProvidersArg(ctx, *providersRaw, *autoProviders, *replicas, *registry, *minUptime, *timeout)
	if err != nil {
		return err
	}
	if len(providers) == 0 {
		return errors.New("--providers is required (or pass --providers auto)")
	}

	bagID, bagDir, manifest, err := resolveBagInput(*bagRef)
	if err != nil {
		return err
	}

	var totalSize, pieceSize, chunkCount int64
	var headerHash, rootHash string
	if manifest != nil {
		totalSize = manifest.TotalSize
		pieceSize = manifest.ChunkSize
		chunkCount = manifest.ChunkCount
		headerHash = manifest.HeaderHash
		rootHash = manifest.RootHash
	}

	client := newPinnerClient(*timeout)
	res, pinErr := client.Pin(ctx, pinner.PinOptions{
		BagID:           bagID,
		BagDir:          bagDir,
		RootHash:        rootHash,
		PieceSize:       pieceSize,
		TotalSize:       totalSize,
		ChunkCount:      chunkCount,
		HeaderHash:      headerHash,
		Providers:       providers,
		Replicas:        *replicas,
		MaxPriceNanoton: *maxPrice,
		LeaseDays:       *leaseDays,
		OwnerAddress:    *ownerAddr,
		GlobalConfig:    *globalConfig,
		DryRun:          *dryRun,
	})

	if pinErr == nil && !*dryRun {
		st, err := pinner.LoadState(*statePath)
		if err != nil {
			return err
		}
		normDomain := ""
		if strings.TrimSpace(*domain) != "" {
			normDomain, err = dns.NormalizeDomain(*domain)
			if err != nil {
				return err
			}
		}
		st.UpsertBagMeta(bagID, normDomain, rootHash, pieceSize, totalSize, chunkCount, res.Leases, time.Now().UTC().Unix())
		if err := pinner.SaveState(*statePath, st); err != nil {
			return err
		}
	}

	if *jsonOut && res != nil {
		_ = writeJSON(stdout, res)
		if pinErr != nil {
			return errSilentExit
		}
		return nil
	}
	if pinErr != nil {
		return pinErr
	}

	if *dryRun {
		fmt.Fprintf(stdout, "Dry-run plan (%s) for bag %s (%d replicas):\n", res.Mode, res.BagID, res.Replicas)
		for _, u := range res.Selected {
			fmt.Fprintf(stdout, "  - %s\n", u)
		}
		return nil
	}

	fmt.Fprintf(stdout, "Mode: %s\n", res.Mode)
	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "PROVIDER\tID\tSTATUS\tPRICE (NANOTON)\tEXPIRES\n")
	for _, l := range res.Leases {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			l.ProviderURL,
			shortHex(l.ProviderID),
			l.Status,
			l.PriceNanoton,
			formatUnix(l.ExpiresAt),
		)
	}
	_ = tw.Flush()
	if res.StorageContract != nil {
		fmt.Fprintf(stdout, "Storage Contract: %s\n", res.StorageContract.ContractAddress)
		fmt.Fprintf(stdout, "Funding Amount:   %d nanoton\n", res.StorageContract.FundingAmountNanoton)
		fmt.Fprintf(stdout, "Fund Link:        %s\n", res.StorageContract.TonTransferLink)
	}
	fmt.Fprintf(stdout, "State updated: %s\n", *statePath)
	return nil
}

func runDNSUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("dns-update", flag.ContinueOnError)
	fs.SetOutput(stderr)

	domain := fs.String("domain", "", "target .ton domain")
	bagRef := fs.String("bag", "", "bagId (64 hex chars) or path to packed bag directory")
	siteADNL := fs.String("site-adnl", "", "optional 64-hex ADNL address for site record")
	dnsAddr := fs.String("dns-address", "", "optional .ton DNS NFT contract address")
	registryAddr := fs.String("registry-address", "", "optional PagesRegistry contract address")
	walletVer := fs.String("wallet-version", dns.DefaultWalletVersion, "wallet version (v5r1, v4r2)")
	amount := fs.Uint64("amount-nanoton", dns.DefaultDNSAmountNanoton, "attached TON amount in nanoton")
	queryID := fs.Uint64("query-id", 0, "internal message query_id")
	globalConfig := fs.String("global-config", "", "optional TON global.config.json URL or path to inspect current on-chain DNS records")
	liteserver := fs.String("liteserver", "", "optional single liteserver host:port:base64_pubkey to inspect on-chain DNS records")
	timeout := fs.Duration("timeout", dns.DefaultResolveTimeout, "liteserver resolution timeout")
	tonConnect := fs.Bool("tonconnect-link", false, "include TonConnect universal link and payload")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*domain) == "" {
		return errors.New("--domain is required")
	}
	if strings.TrimSpace(*bagRef) == "" {
		return errors.New("--bag is required")
	}

	bagID, _, _, err := resolveBagInput(*bagRef)
	if err != nil {
		return err
	}

	var onChain *dns.ResolvedDomain
	if strings.TrimSpace(*globalConfig) != "" || strings.TrimSpace(*liteserver) != "" {
		onChain, err = resolveOnChainDNS(ctx, *domain, dns.ResolveOptions{
			GlobalConfig: *globalConfig,
			Liteserver:   *liteserver,
			Timeout:      *timeout,
		})
		if err != nil {
			return err
		}
	}

	plan, err := dns.BuildUpdatePlan(dns.UpdateOptions{
		Domain:            *domain,
		BagID:             bagID,
		SiteADNL:          *siteADNL,
		DNSAddress:        *dnsAddr,
		RegistryAddress:   *registryAddr,
		WalletVersion:     *walletVer,
		AmountNanoton:     *amount,
		QueryID:           *queryID,
		IncludeTonConnect: *tonConnect,
		OnChain:           onChain,
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		return writeJSON(stdout, plan)
	}

	printDNSPlan(stdout, plan)
	return nil
}

type deployOutput struct {
	Domain              string            `json:"domain"`
	BagID               string            `json:"bag_id"`
	ReleaseID           string            `json:"release_id,omitempty"`
	CommitSHA           string            `json:"commit_sha,omitempty"`
	PinnedProviders     []string          `json:"pinned_providers"`
	DNSLink             string            `json:"dns_link"`
	StorageContractLink string            `json:"storage_contract_link,omitempty"`
	AtomicBundle        *dns.AtomicBundle `json:"atomic_bundle,omitempty"`
	DryRun              bool              `json:"dry_run"`
	Manifest            *bag.Manifest     `json:"manifest"`
	Pin                 *pinner.PinResult `json:"pin,omitempty"`
	DNS                 *dns.UpdatePlan   `json:"dns"`
	Verify              *verify.Report    `json:"verify,omitempty"`
}

func runDeploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)

	dir := fs.String("dir", "", "static site build directory")
	domainRaw := fs.String("domain", "", "target .ton domain")
	stateDir := fs.String("state-dir", ".ton-pages", "state directory for bag, state.json, and releases.json")
	outDir := fs.String("out", "", "bag output directory (defaults to <state-dir>/bag)")
	chunkSize := fs.Int64("chunk-size", bag.DefaultChunkSize, "TON Storage piece size in bytes")
	spa := fs.Bool("spa", false, "enable SPA fallback routing to index.html")
	includeDotfiles := fs.Bool("include-dotfiles", false, "include dotfiles except .git")
	providersRaw := fs.String("providers", "", "comma-separated TON Storage provider URIs, HTTP gateway URLs, or 'auto'")
	autoProviders := fs.Bool("auto-providers", false, "automatically discover live mainnet TON Storage providers")
	registry := fs.String("registry", pinner.DefaultProviderRegistryURL, "provider discovery registry API URL")
	minUptime := fs.Float64("min-uptime", pinner.DefaultDiscoverMinUptime, "minimum provider uptime percentage for auto discovery")
	replicas := fs.Int("replicas", 2, "minimum storage replicas")
	maxPrice := fs.Uint64("max-price-nanoton", 0, "maximum lease price per provider in nanoton")
	leaseDays := fs.Int("lease-days", pinner.DefaultLeaseDays, "storage lease duration in days")
	ownerAddr := fs.String("owner-address", "", "TON wallet address owning the Storage V1 contract (for native TON providers)")
	siteADNL := fs.String("site-adnl", "", "optional 64-hex ADNL address for site record")
	dnsAddr := fs.String("dns-address", "", "optional .ton DNS NFT contract address")
	registryAddr := fs.String("registry-address", "", "optional PagesRegistry contract address")
	dnsWebhook := fs.String("dns-webhook", "", "optional HTTP webhook to deliver DNS update payload")
	walletVer := fs.String("wallet-version", dns.DefaultWalletVersion, "wallet version")
	tonConnect := fs.Bool("tonconnect-link", false, "include TonConnect link and payload")
	verifyURL := fs.String("verify-url", "", "optional HTTP gateway URL for post-deploy verification")
	globalConfig := fs.String("global-config", "", "optional TON global.config.json URL or path for native provider/DNS/ADNL operations")
	liteserver := fs.String("liteserver", "", "optional single liteserver host:port:base64_pubkey for native DNS verification")
	checkADNL := fs.Bool("check-adnl", false, "verify ADNL/RLDP reachability over TON DHT during post-deploy check")
	commitSHA := fs.String("commit", "", "git commit SHA (auto-detected if omitted)")
	timeout := fs.Duration("timeout", pinner.DefaultTimeout, "request timeout")
	dryRun := fs.Bool("dry-run", false, "pack and select providers without uploading or writing history")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*dir) == "" {
		return errors.New("--dir is required")
	}
	domain, err := dns.NormalizeDomain(*domainRaw)
	if err != nil {
		return err
	}

	bagOut := *outDir
	if strings.TrimSpace(bagOut) == "" {
		bagOut = filepath.Join(*stateDir, "bag")
	}

	manifest, err := bag.Pack(bag.PackOptions{
		SourceDir:       *dir,
		OutDir:          bagOut,
		ChunkSize:       *chunkSize,
		SPA:             *spa,
		IncludeDotfiles: *includeDotfiles,
	})
	if err != nil {
		return err
	}

	providers, err := resolveProvidersArg(ctx, *providersRaw, *autoProviders, *replicas, *registry, *minUptime, *timeout)
	if err != nil {
		return err
	}
	if len(providers) == 0 && !*dryRun && *replicas > 0 {
		return errors.New("--providers is required (or pass --providers auto or --dry-run)")
	}

	var pinRes *pinner.PinResult
	pinnedURLs := []string{}
	storageContractLink := ""
	if len(providers) > 0 {
		client := newPinnerClient(*timeout)
		pinRes, err = client.Pin(ctx, pinner.PinOptions{
			BagID:           manifest.BagID,
			BagDir:          bagOut,
			RootHash:        manifest.RootHash,
			PieceSize:       manifest.ChunkSize,
			TotalSize:       manifest.TotalSize,
			ChunkCount:      manifest.ChunkCount,
			HeaderHash:      manifest.HeaderHash,
			Providers:       providers,
			Replicas:        *replicas,
			MaxPriceNanoton: *maxPrice,
			LeaseDays:       *leaseDays,
			OwnerAddress:    *ownerAddr,
			GlobalConfig:    *globalConfig,
			DryRun:          *dryRun,
		})
		if err != nil {
			return err
		}
		if pinRes.StorageContract != nil {
			storageContractLink = pinRes.StorageContract.TonTransferLink
		}
		if *dryRun {
			pinnedURLs = append(pinnedURLs, pinRes.Selected...)
		} else {
			for _, l := range pinRes.Leases {
				pinnedURLs = append(pinnedURLs, l.ProviderURL)
			}
			statePath := filepath.Join(*stateDir, "state.json")
			st, err := pinner.LoadState(statePath)
			if err != nil {
				return err
			}
			st.UpsertBagMeta(manifest.BagID, domain, manifest.RootHash, manifest.ChunkSize, manifest.TotalSize, manifest.ChunkCount, pinRes.Leases, time.Now().UTC().Unix())
			if err := pinner.SaveState(statePath, st); err != nil {
				return err
			}
		}
	}

	var onChain *dns.ResolvedDomain
	if strings.TrimSpace(*dnsAddr) == "" && (strings.TrimSpace(*globalConfig) != "" || strings.TrimSpace(*liteserver) != "") {
		onChain, err = resolveOnChainDNS(ctx, domain, dns.ResolveOptions{
			GlobalConfig: *globalConfig,
			Liteserver:   *liteserver,
			Timeout:      *timeout,
		})
		if err != nil {
			return err
		}
	}

	dnsPlan, err := dns.BuildUpdatePlan(dns.UpdateOptions{
		Domain:            domain,
		BagID:             manifest.BagID,
		SiteADNL:          *siteADNL,
		DNSAddress:        *dnsAddr,
		RegistryAddress:   *registryAddr,
		WalletVersion:     *walletVer,
		IncludeTonConnect: *tonConnect,
		OnChain:           onChain,
	})
	if err != nil {
		return err
	}

	var atomicBundle *dns.AtomicBundle
	if pinRes != nil && pinRes.StorageContract != nil {
		atomicBundle, err = dns.BuildAtomicBundle(
			&pinRes.StorageContract.TonConnectMessage,
			dnsPlan,
			strings.TrimSpace(*registryAddr) != "",
			nil,
		)
		if err != nil {
			return err
		}
	}

	commit := strings.TrimSpace(*commitSHA)
	if commit == "" {
		commit = detectCommitSHA()
	}

	out := deployOutput{
		Domain:              domain,
		BagID:               manifest.BagID,
		CommitSHA:           commit,
		PinnedProviders:     pinnedURLs,
		DNSLink:             dnsPlan.PrimaryLink,
		StorageContractLink: storageContractLink,
		AtomicBundle:        atomicBundle,
		DryRun:              *dryRun,
		Manifest:            manifest,
		Pin:                 pinRes,
		DNS:                 dnsPlan,
	}

	if !*dryRun {
		histPath := filepath.Join(*stateDir, dns.HistoryFileName)
		hist, err := dns.LoadHistory(histPath)
		if err != nil {
			return err
		}
		rel := hist.RecordDeploy(dns.Release{
			Domain:     domain,
			BagID:      manifest.BagID,
			CommitSHA:  commit,
			CreatedAt:  time.Now().UTC().Unix(),
			Providers:  pinnedURLs,
			PinCount:   len(pinnedURLs),
			TotalSize:  manifest.TotalSize,
			ChunkCount: manifest.ChunkCount,
			DNSLink:    dnsPlan.PrimaryLink,
		})
		if err := dns.SaveHistory(histPath, hist); err != nil {
			return err
		}
		out.ReleaseID = rel.ID

		if strings.TrimSpace(*dnsWebhook) != "" {
			if err := dns.SendWebhook(ctx, *dnsWebhook, dnsPlan); err != nil {
				return err
			}
		}
	}

	var verifyErr error
	hasVerifyTarget := strings.TrimSpace(*verifyURL) != "" || strings.TrimSpace(*liteserver) != "" || (strings.TrimSpace(*globalConfig) != "" && *checkADNL)
	if hasVerifyTarget && !*dryRun {
		rep, err := verify.Run(ctx, verify.Options{
			Domain:        domain,
			GatewayURL:    *verifyURL,
			GlobalConfig:  *globalConfig,
			Liteserver:    *liteserver,
			CheckADNL:     *checkADNL,
			ExpectedBagID: manifest.BagID,
			ExpectedADNL:  *siteADNL,
			Timeout:       *timeout,
		})
		out.Verify = rep
		verifyErr = err
	}

	if *jsonOut {
		_ = writeJSON(stdout, out)
		if verifyErr != nil {
			return errSilentExit
		}
		return nil
	}

	fmt.Fprintf(stdout, "Domain:      %s\n", out.Domain)
	fmt.Fprintf(stdout, "Bag ID:      %s\n", out.BagID)
	if out.ReleaseID != "" {
		fmt.Fprintf(stdout, "Release ID:  %s\n", out.ReleaseID)
	}
	if out.CommitSHA != "" {
		fmt.Fprintf(stdout, "Commit:      %s\n", out.CommitSHA)
	}
	fmt.Fprintf(stdout, "Pinned:      %d providers\n", len(out.PinnedProviders))
	if out.StorageContractLink != "" {
		fmt.Fprintf(stdout, "Fund Link:   %s\n", out.StorageContractLink)
	}
	fmt.Fprintf(stdout, "DNS Link:    %s\n", out.DNSLink)
	if out.AtomicBundle != nil {
		fmt.Fprintf(stdout, "Atomic W5:   %d messages (%s, valid until %s)\n", out.AtomicBundle.MessageCount, out.AtomicBundle.WalletVersion, formatUnix(out.AtomicBundle.ValidUntil))
	}
	if out.Verify != nil {
		fmt.Fprintf(stdout, "Verify:      mode=%s ok=%v status=%d latency=%dms\n", out.Verify.Mode, out.Verify.OK, out.Verify.HTTPStatus, out.Verify.TotalLatencyMs)
	}
	if verifyErr != nil {
		return verifyErr
	}
	return nil
}

type rollbackOutput struct {
	Domain        string            `json:"domain"`
	TargetRelease dns.Release       `json:"target_release"`
	NewRelease    *dns.Release      `json:"new_release,omitempty"`
	PinHealth     *pinner.BagHealth `json:"pin_health,omitempty"`
	DNS           *dns.UpdatePlan   `json:"dns"`
	DryRun        bool              `json:"dry_run"`
}

func runRollback(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	fs.SetOutput(stderr)

	domainRaw := fs.String("domain", "", "target .ton domain")
	to := fs.String("to", "", "target release ID or bagId (defaults to previous release)")
	listOnly := fs.Bool("list", false, "list prior releases without applying rollback")
	stateDir := fs.String("state-dir", ".ton-pages", "state directory")
	minReplicas := fs.Int("min-replicas", 1, "minimum healthy provider pins required on target bag")
	siteADNL := fs.String("site-adnl", "", "optional 64-hex ADNL address for site record")
	dnsAddr := fs.String("dns-address", "", "optional .ton DNS NFT contract address")
	registryAddr := fs.String("registry-address", "", "optional PagesRegistry contract address")
	walletVer := fs.String("wallet-version", dns.DefaultWalletVersion, "wallet version")
	tonConnect := fs.Bool("tonconnect-link", false, "include TonConnect link and payload")
	globalConfig := fs.String("global-config", "", "TON global.config.json URL or file path for DNS NFT resolution and native TON provider checks")
	liteserver := fs.String("liteserver", "", "optional single liteserver host:port:base64_pubkey for on-chain DNS NFT resolution")
	skipPinCheck := fs.Bool("skip-pin-check", false, "skip live provider pin check")
	timeout := fs.Duration("timeout", pinner.DefaultTimeout, "request timeout")
	dryRun := fs.Bool("dry-run", false, "preview rollback without updating releases.json")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	domain, err := dns.NormalizeDomain(*domainRaw)
	if err != nil {
		return err
	}

	histPath := filepath.Join(*stateDir, dns.HistoryFileName)
	hist, err := dns.LoadHistory(histPath)
	if err != nil {
		return err
	}

	if *listOnly {
		releases := hist.List(domain, 0)
		if *jsonOut {
			return writeJSON(stdout, releases)
		}
		printHistoryTable(stdout, releases, false)
		return nil
	}

	target, err := hist.FindRollbackTarget(domain, *to)
	if err != nil {
		return err
	}

	var bagHealth *pinner.BagHealth
	activeProviders := append([]string(nil), target.Providers...)
	if !*skipPinCheck {
		statePath := filepath.Join(*stateDir, "state.json")
		st, err := pinner.LoadState(statePath)
		if err != nil {
			return err
		}
		bs, ok := st.Bags[target.BagID]
		if !ok {
			leases := make([]pinner.ProviderLease, 0, len(target.Providers))
			for _, u := range target.Providers {
				leases = append(leases, pinner.ProviderLease{ProviderURL: u})
			}
			bs = pinner.BagState{BagID: target.BagID, Domain: domain, Leases: leases}
		}
		if len(bs.Leases) > 0 {
			client := pinner.NewClient(*timeout)
			bh := client.CheckBagHealth(ctx, bs, pinner.StatusOptions{
				MinReplicas:  *minReplicas,
				RenewBefore:  24 * time.Hour,
				GlobalConfig: *globalConfig,
			})
			bagHealth = &bh
			if bh.ActiveReplicas < *minReplicas {
				return fmt.Errorf("rollback target %s has %d active pins, below required %d", target.BagID, bh.ActiveReplicas, *minReplicas)
			}
			activeProviders = activeProviders[:0]
			for _, l := range bh.Leases {
				if l.Active {
					activeProviders = append(activeProviders, l.ProviderURL)
				}
			}
		}
	}

	var onChain *dns.ResolvedDomain
	if strings.TrimSpace(*dnsAddr) == "" && (strings.TrimSpace(*globalConfig) != "" || strings.TrimSpace(*liteserver) != "") {
		onChain, err = resolveOnChainDNS(ctx, domain, dns.ResolveOptions{
			GlobalConfig: *globalConfig,
			Liteserver:   *liteserver,
			Timeout:      *timeout,
		})
		if err != nil {
			return err
		}
	}

	plan, err := dns.BuildUpdatePlan(dns.UpdateOptions{
		Domain:            domain,
		BagID:             target.BagID,
		SiteADNL:          *siteADNL,
		DNSAddress:        *dnsAddr,
		RegistryAddress:   *registryAddr,
		WalletVersion:     *walletVer,
		IncludeTonConnect: *tonConnect,
		Rollback:          true,
		OnChain:           onChain,
	})
	if err != nil {
		return err
	}

	out := rollbackOutput{
		Domain:        domain,
		TargetRelease: *target,
		PinHealth:     bagHealth,
		DNS:           plan,
		DryRun:        *dryRun,
	}

	if !*dryRun {
		newRel := hist.RecordRollback(domain, *target, activeProviders, plan.PrimaryLink, time.Now().UTC().Unix())
		if err := dns.SaveHistory(histPath, hist); err != nil {
			return err
		}
		out.NewRelease = &newRel
	}

	if *jsonOut {
		return writeJSON(stdout, out)
	}

	fmt.Fprintf(stdout, "Rollback %s -> %s (bag %s)\n", domain, target.ID, target.BagID)
	if out.NewRelease != nil {
		fmt.Fprintf(stdout, "Recorded Release: %s (from %s)\n", out.NewRelease.ID, out.NewRelease.RollbackFrom)
	}
	if bagHealth != nil {
		fmt.Fprintf(stdout, "Active Pins:      %d/%d\n", bagHealth.ActiveReplicas, bagHealth.RecordedLeases)
	}
	fmt.Fprintf(stdout, "Registry Op:      %s (%s)\n", plan.RegistryMessage.Operation, plan.RegistryMessage.OpCodeHex)
	fmt.Fprintf(stdout, "DNS Link:         %s\n", plan.PrimaryLink)
	return nil
}

func runHistory(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(stderr)

	domainRaw := fs.String("domain", "", "filter by .ton domain")
	stateDir := fs.String("state-dir", ".ton-pages", "state directory")
	limit := fs.Int("limit", 20, "maximum releases to display")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	domain := ""
	if strings.TrimSpace(*domainRaw) != "" {
		var err error
		domain, err = dns.NormalizeDomain(*domainRaw)
		if err != nil {
			return err
		}
	}

	hist, err := dns.LoadHistory(filepath.Join(*stateDir, dns.HistoryFileName))
	if err != nil {
		return err
	}
	releases := hist.List(domain, *limit)
	if *jsonOut {
		return writeJSON(stdout, releases)
	}
	printHistoryTable(stdout, releases, domain == "")
	return nil
}

func runVerify(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)

	domain := fs.String("domain", "", "target .ton domain")
	expectedBag := fs.String("expected-bag", "", "expected 64-hex bagId")
	expectedADNL := fs.String("expected-adnl", "", "expected 64-hex site ADNL address")
	expectedBodyHash := fs.String("expected-body-sha256", "", "expected SHA-256 hex of HTTP response body")
	gateway := fs.String("gateway", "", "TON HTTP gateway base URL")
	verifyURL := fs.String("verify-url", "", "alias for --gateway")
	globalConfig := fs.String("global-config", "", "TON global.config.json URL or path for native liteserver DNS verification")
	liteserver := fs.String("liteserver", "", "single TON liteserver host:port:base64_pubkey for native DNS verification")
	checkADNL := fs.Bool("check-adnl", false, "verify ADNL/RLDP reachability via TON DHT when site ADNL record is present")
	reqPath := fs.String("path", "/", "request path to fetch over HTTP gateway")
	timeout := fs.Duration("timeout", verify.DefaultTimeout, "verification timeout")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*domain) == "" {
		return errors.New("--domain is required")
	}
	gw := strings.TrimSpace(*gateway)
	if gw == "" {
		gw = strings.TrimSpace(*verifyURL)
	}

	rep, err := verify.Run(ctx, verify.Options{
		Domain:             *domain,
		GatewayURL:         gw,
		GlobalConfig:       *globalConfig,
		Liteserver:         *liteserver,
		CheckADNL:          *checkADNL,
		Path:               *reqPath,
		ExpectedBagID:      *expectedBag,
		ExpectedADNL:       *expectedADNL,
		ExpectedBodySHA256: *expectedBodyHash,
		Timeout:            *timeout,
	})

	if *jsonOut && rep != nil {
		_ = writeJSON(stdout, rep)
		if err != nil {
			return errSilentExit
		}
		return nil
	}
	if rep != nil {
		fmt.Fprintf(stdout, "Mode:      %s\n", rep.Mode)
		fmt.Fprintf(stdout, "Domain:    %s\n", rep.Domain)
		if rep.TargetURL != "" {
			fmt.Fprintf(stdout, "Target:    %s\n", rep.TargetURL)
		}
		if rep.HTTPStatus > 0 {
			fmt.Fprintf(stdout, "HTTP:      %d (%d bytes, total %dms)\n", rep.HTTPStatus, rep.BodyBytes, rep.TotalLatencyMs)
		} else {
			fmt.Fprintf(stdout, "Latency:   %dms\n", rep.TotalLatencyMs)
		}
		if rep.ObservedBagID != "" {
			fmt.Fprintf(stdout, "Bag ID:    %s\n", rep.ObservedBagID)
		}
		if rep.ObservedADNL != "" {
			fmt.Fprintf(stdout, "Site ADNL: %s\n", rep.ObservedADNL)
		}
		if rep.ObservedADNLAddr != "" {
			fmt.Fprintf(stdout, "Endpoint:  %s\n", rep.ObservedADNLAddr)
		}
		if rep.BodySHA256 != "" {
			fmt.Fprintf(stdout, "Body Hash: %s\n", rep.BodySHA256)
		}
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(tw, "STAGE\tOK\tLATENCY\tDETAIL\n")
		for _, st := range rep.Stages {
			fmt.Fprintf(tw, "%s\t%v\t%dms\t%s\n", st.Name, st.OK, st.LatencyMs, st.Detail)
		}
		_ = tw.Flush()
	}
	return err
}

type domainStatusOutput struct {
	Domain          string                        `json:"domain"`
	DNS             *dns.ResolvedDomain           `json:"dns"`
	EffectiveBagID  string                        `json:"effective_bag_id,omitempty"`
	ContractAddress string                        `json:"contract_address,omitempty"`
	StorageContract *pinner.OnChainContractStatus `json:"storage_contract,omitempty"`
	ContractError   string                        `json:"contract_error,omitempty"`
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i:]...)
			break
		}
		positional = append(positional, args[i])
	}

	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)

	domainRaw := fs.String("domain", "", "optional .ton domain to query live on-chain DNS and Storage Contract V1 status")
	contractFlag := fs.String("contract", "", "optional Storage Contract V1 address to inspect on-chain")
	statePath := fs.String("state", filepath.Join(".ton-pages", "state.json"), "state file path")
	minReplicas := fs.Int("min-replicas", 2, "minimum active replicas required per bag")
	renewBefore := fs.Duration("renew-before", 72*time.Hour, "flag leases expiring within this window")
	globalConfig := fs.String("global-config", "", "TON global.config.json URL or path for native DNS and Storage Contract V1 checks")
	liteserver := fs.String("liteserver", "", "optional single liteserver host:port:base64_pubkey for on-chain queries")
	timeout := fs.Duration("timeout", pinner.DefaultTimeout, "timeout per query")
	jsonOut := fs.Bool("json", false, "output JSON")

	if err := fs.Parse(flagArgs); err != nil {
		return err
	}

	restPos := append(positional, fs.Args()...)
	if strings.TrimSpace(*domainRaw) == "" && len(restPos) >= 1 {
		*domainRaw = restPos[0]
	}

	if strings.TrimSpace(*domainRaw) != "" {
		return runDomainStatus(ctx, *domainRaw, *contractFlag, *statePath, *globalConfig, *liteserver, *timeout, *jsonOut, stdout)
	}

	st, err := pinner.LoadState(*statePath)
	if err != nil {
		return err
	}
	client := newPinnerClient(*timeout)
	report := client.CheckStatus(ctx, st, pinner.StatusOptions{
		MinReplicas:  *minReplicas,
		RenewBefore:  *renewBefore,
		GlobalConfig: *globalConfig,
	})

	if *jsonOut {
		_ = writeJSON(stdout, report)
		if !report.Healthy {
			return errSilentExit
		}
		return nil
	}

	if report.TotalBags == 0 {
		fmt.Fprintf(stdout, "No pinned bags recorded in %s\n", *statePath)
		return errSilentExit
	}

	tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "BAG ID\tDOMAIN\tACTIVE\tEXPIRING\tSTATE\n")
	for _, b := range report.Bags {
		stateLabel := "healthy"
		switch {
		case b.Degraded && b.NeedsRenewal:
			stateLabel = "degraded,renew"
		case b.Degraded:
			stateLabel = "degraded"
		case b.NeedsRenewal:
			stateLabel = "renew"
		}
		fmt.Fprintf(tw, "%s\t%s\t%d/%d\t%d\t%s\n",
			shortHex(b.BagID),
			fallbackDash(b.Domain),
			b.ActiveReplicas,
			b.MinReplicas,
			b.ExpiringLeases,
			stateLabel,
		)
	}
	_ = tw.Flush()

	if !report.Healthy {
		return fmt.Errorf("pin health below threshold (%d degraded, %d expiring)", report.DegradedBags, report.ExpiringBags)
	}
	return nil
}

func runDomainStatus(
	ctx context.Context,
	domainRaw, contractFlag, statePath, globalConfig, liteserver string,
	timeout time.Duration,
	jsonOut bool,
	stdout io.Writer,
) error {
	domain, err := dns.NormalizeDomain(domainRaw)
	if err != nil {
		return err
	}
	resOpts := dns.ResolveOptions{
		GlobalConfig: globalConfig,
		Liteserver:   liteserver,
		Timeout:      timeout,
	}
	resolved, err := resolveOnChainDNS(ctx, domain, resOpts)
	if err != nil {
		return err
	}

	effBag := resolved.EffectiveBagID()
	contractAddr := strings.TrimSpace(contractFlag)
	if contractAddr == "" {
		contractAddr = findContractAddrInState(statePath, domain, effBag)
	}
	if contractAddr == "" && effBag != "" && resolved.OwnerAddress != "" {
		if ownerAddr, oErr := dns.ValidateTONAddress(resolved.OwnerAddress); oErr == nil {
			if st, stErr := pinner.LoadState(statePath); stErr == nil {
				if bs, ok := st.Bags[strings.ToLower(effBag)]; ok && bs.RootHash != "" && bs.TotalSize > 0 && bs.PieceSize > 0 {
					if derived, dErr := pinner.DeriveStorageContractV1Address(effBag, bs.RootHash, uint64(bs.TotalSize), uint32(bs.PieceSize), ownerAddr); dErr == nil {
						contractAddr = derived.Bounce(true).String()
					}
				}
			}
		}
	}

	out := domainStatusOutput{
		Domain:          domain,
		DNS:             resolved,
		EffectiveBagID:  effBag,
		ContractAddress: contractAddr,
	}

	if contractAddr != "" {
		sc, scErr := inspectStorageContract(ctx, contractAddr, resOpts)
		if scErr != nil {
			out.ContractError = scErr.Error()
		} else {
			out.StorageContract = sc
		}
	}

	if jsonOut {
		return writeJSON(stdout, out)
	}

	fmt.Fprintf(stdout, "Domain:           %s\n", out.Domain)
	fmt.Fprintf(stdout, "DNS NFT:          %s\n", fallbackDash(resolved.NFTAddress))
	fmt.Fprintf(stdout, "DNS Owner:        %s\n", fallbackDash(resolved.OwnerAddress))
	fmt.Fprintf(stdout, "Site Bag ID:      %s\n", fallbackDash(resolved.SiteBagID))
	fmt.Fprintf(stdout, "Site ADNL:        %s\n", fallbackDash(resolved.SiteADNL))
	fmt.Fprintf(stdout, "Storage Bag ID:   %s\n", fallbackDash(resolved.StorageBagID))
	fmt.Fprintf(stdout, "Effective Bag ID: %s\n", fallbackDash(effBag))

	if out.ContractAddress != "" {
		fmt.Fprintf(stdout, "\nStorage Contract: %s\n", out.ContractAddress)
		if out.ContractError != "" {
			fmt.Fprintf(stdout, "Contract Error:   %s\n", out.ContractError)
		} else if sc := out.StorageContract; sc != nil {
			if !sc.Deployed {
				fmt.Fprintln(stdout, "Contract State:   not deployed")
			} else {
				fmt.Fprintf(stdout, "Balance:          %.4f TON (%d nanoton)\n", float64(sc.BalanceNanoton)/1e9, sc.BalanceNanoton)
				if sc.DailyBurnNanoton > 0 {
					fmt.Fprintf(stdout, "Daily Burn:       %.6f TON/day\n", float64(sc.DailyBurnNanoton)/1e9)
					fmt.Fprintf(stdout, "Est. Days Left:   %.1f days\n", sc.EstimatedDaysLeft)
				}
				fmt.Fprintf(stdout, "Providers:        %d\n", len(sc.Providers))
				if len(sc.Providers) > 0 {
					tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
					fmt.Fprintf(tw, "PROVIDER KEY\tRATE (NANOTON/MB)\tMAX SPAN\tLAST PROOF\n")
					for _, pr := range sc.Providers {
						fmt.Fprintf(tw, "%s\t%d\t%ds\t%s\n",
							shortHex(pr.ProviderKeyHex),
							pr.RatePerMBNanoton,
							pr.MaxSpanSec,
							formatUnix(pr.LastProofAt),
						)
					}
					_ = tw.Flush()
				}
			}
		}
	}
	return nil
}

func findContractAddrInState(statePath, domain, bagID string) string {
	st, err := pinner.LoadState(statePath)
	if err != nil || st == nil {
		return ""
	}
	if bagID != "" {
		if bs, ok := st.Bags[strings.ToLower(bagID)]; ok {
			for _, l := range bs.Leases {
				if l.ContractAddress != "" {
					return l.ContractAddress
				}
			}
		}
	}
	var latestUpdated int64
	var found string
	for _, bs := range st.Bags {
		if !strings.EqualFold(bs.Domain, domain) {
			continue
		}
		for _, l := range bs.Leases {
			if l.ContractAddress != "" && bs.UpdatedAt >= latestUpdated {
				latestUpdated = bs.UpdatedAt
				found = l.ContractAddress
			}
		}
	}
	return found
}

func resolveBagInput(ref string) (bagID string, bagDir string, manifest *bag.Manifest, err error) {
	cleaned := strings.TrimSpace(ref)
	if bag.IsValidBagID(cleaned) {
		return strings.ToLower(cleaned), "", nil, nil
	}
	m, dir, loadErr := bag.LoadManifest(cleaned)
	if loadErr != nil {
		return "", "", nil, fmt.Errorf("resolve bag %q: must be 64-hex bagId or valid bag path (%v)", ref, loadErr)
	}
	return strings.ToLower(m.BagID), dir, m, nil
}

func printDNSPlan(w io.Writer, plan *dns.UpdatePlan) {
	fmt.Fprintf(w, "Domain:             %s\n", plan.Domain)
	fmt.Fprintf(w, "Domain Hash:        %s\n", plan.DomainHash)
	fmt.Fprintf(w, "DNS Address:        %s\n", plan.DNSAddress)
	fmt.Fprintf(w, "Bag ID:             %s\n", plan.BagID)
	fmt.Fprintf(w, "Wallet Version:     %s\n", plan.WalletVersion)
	if plan.OnChain != nil {
		fmt.Fprintf(w, "Live On-Chain Bag:  %s\n", fallbackDash(plan.OnChain.EffectiveBagID()))
		fmt.Fprintf(w, "Live On-Chain ADNL: %s\n", fallbackDash(plan.OnChain.SiteADNL))
	}
	fmt.Fprintf(w, "Storage Key:        %s (sha256(\"storage\"))\n", plan.StorageRecord.CategoryKeyHex)
	fmt.Fprintf(w, "Storage BOC Hex:    %s\n", plan.StorageRecord.BOCHex)
	fmt.Fprintf(w, "Transfer Link:      %s\n", plan.StorageRecord.TonTransferLink)
	if plan.SiteStorageRecord != nil {
		fmt.Fprintf(w, "Site Storage Link:  %s\n", plan.SiteStorageRecord.TonTransferLink)
	}
	if plan.SiteRecord != nil {
		fmt.Fprintf(w, "Site Key:           %s (sha256(\"site\"))\n", plan.SiteRecord.CategoryKeyHex)
		fmt.Fprintf(w, "Site ADNL:          %s\n", plan.SiteADNL)
		fmt.Fprintf(w, "Site Link:          %s\n", plan.SiteRecord.TonTransferLink)
	}
	fmt.Fprintf(w, "Registry Op:        %s (%s)\n", plan.RegistryMessage.Operation, plan.RegistryMessage.OpCodeHex)
	fmt.Fprintf(w, "Registry BOC Hex:   %s\n", plan.RegistryMessage.BOCHex)
	if plan.TonConnect != nil {
		fmt.Fprintf(w, "TonConnect Link:    %s\n", plan.TonConnect.UniversalLink)
	}
}

func printHistoryTable(w io.Writer, releases []dns.Release, showDomain bool) {
	if len(releases) == 0 {
		fmt.Fprintln(w, "No releases recorded.")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if showDomain {
		fmt.Fprintf(tw, "RELEASE\tDOMAIN\tTIMESTAMP\tCOMMIT\tBAG ID\tPINS\tSTATUS\n")
	} else {
		fmt.Fprintf(tw, "RELEASE\tTIMESTAMP\tCOMMIT\tBAG ID\tPINS\tSTATUS\n")
	}
	for _, r := range releases {
		if showDomain {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
				r.ID,
				r.Domain,
				formatUnix(r.CreatedAt),
				shortCommit(r.CommitSHA),
				shortHex(r.BagID),
				r.PinCount,
				r.Status,
			)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n",
				r.ID,
				formatUnix(r.CreatedAt),
				shortCommit(r.CommitSHA),
				shortHex(r.BagID),
				r.PinCount,
				r.Status,
			)
		}
	}
	_ = tw.Flush()
}

func detectCommitSHA() string {
	for _, envKey := range []string{"GITHUB_SHA", "CI_COMMIT_SHA"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return v
		}
	}
	headBytes, err := os.ReadFile(filepath.Join(".git", "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(headBytes))
	if strings.HasPrefix(head, "ref:") {
		refPath := strings.TrimSpace(strings.TrimPrefix(head, "ref:"))
		refBytes, err := os.ReadFile(filepath.Join(".git", filepath.FromSlash(refPath)))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(refBytes))
	}
	return head
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func resolveProvidersArg(
	ctx context.Context,
	rawProviders string,
	autoFlag bool,
	replicas int,
	registryURL string,
	minUptime float64,
	timeout time.Duration,
) ([]string, error) {
	if autoFlag || pinner.IsAutoProvidersSpec(rawProviders) {
		limit := pinner.AutoCandidateCount(replicas)
		discovered, err := discoverProviders(ctx, pinner.DiscoverOptions{
			RegistryURL: registryURL,
			Limit:       limit,
			MinUptime:   minUptime,
			Timeout:     timeout,
		})
		if err != nil {
			return nil, fmt.Errorf("auto-discover storage providers: %w", err)
		}
		uris := pinner.ProviderURIs(discovered)
		if len(uris) == 0 {
			return nil, pinner.ErrNoDiscoveredProviders
		}
		return uris, nil
	}
	return splitCSV(rawProviders), nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func visitedFlags(fs *flag.FlagSet) map[string]bool {
	out := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		out[f.Name] = true
	})
	return out
}

func formatUnix(ts int64) string {
	if ts <= 0 {
		return "-"
	}
	return time.Unix(ts, 0).UTC().Format(time.RFC3339)
}

func shortHex(s string) string {
	if len(s) <= 16 {
		return s
	}
	return s[:16]
}

func shortCommit(s string) string {
	if s == "" {
		return "-"
	}
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

func fallbackLabel(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func fallbackDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
