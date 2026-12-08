// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/virtualben89/caldav-carddav-archiver/internal/config"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
	"github.com/virtualben89/caldav-carddav-archiver/internal/export"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

const actorCLI = "cli"

// app bundles what commands need. st is nil without a database URL.
type app struct {
	cfg      *config.Config
	log      *slog.Logger
	st       *store.Store
	box      *secrets.Box
	migrated []string
}

// setup loads config, connects and migrates the database (if configured)
// and builds the secret box (required when needKey).
func setup(ctx context.Context, needKey, jsonLogs bool) (*app, error) {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return nil, err
	}
	hopts := &slog.HandlerOptions{Level: cfg.LogLevel}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, hopts)
	if jsonLogs {
		h = slog.NewJSONHandler(os.Stdout, hopts)
	}
	a := &app{cfg: cfg, log: slog.New(h)}
	slog.SetDefault(a.log)
	if cfg.MasterKey != nil {
		if a.box, err = secrets.New(cfg.MasterKey); err != nil {
			return nil, err
		}
	} else if needKey {
		return nil, errors.New("ARCHIVER_MASTER_KEY is required for this command")
	}
	if cfg.DatabaseURL == "" {
		return a, nil
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.SyncConcurrency)
	if err != nil {
		return nil, err
	}
	a.st = &store.Store{Pool: pool}
	if a.migrated, err = db.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	// Persistent counters (sync runs, notifications, exports, restore, retention)
	// go to the database from every process, CLI included.
	metrics.Sink = func(name, labels string, v float64) {
		mctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.st.AddMetricTotal(mctx, name, labels, v); err != nil {
			a.log.Warn("persisting metric failed", "metric", name, "err", err)
		}
	}
	if len(a.migrated) > 0 {
		a.log.Info("database migrated", "applied", a.migrated)
		if err := store.Audit(ctx, pool, actorCLI, "db.migrate", "", "", map[string]any{"applied": a.migrated}); err != nil {
			pool.Close()
			return nil, err
		}
	}
	return a, nil
}

// setupDB is setup for commands that require the database.
func setupDB(ctx context.Context, needKey bool) (*app, error) {
	a, err := setup(ctx, needKey, false)
	if err != nil {
		return nil, err
	}
	if a.st == nil {
		return nil, errors.New("ARCHIVER_DATABASE_URL is required for this command")
	}
	return a, nil
}

func (a *app) close() {
	if a.st != nil {
		a.st.Pool.Close()
	}
}

func (a *app) syncer() *syncer.Syncer {
	return syncer.New(a.st, a.box, syncer.Options{
		DeleteGuardPercent: a.cfg.DeleteGuardPercent,
		DeleteGuardMin:     a.cfg.DeleteGuardMin,
		FullResyncInterval: a.cfg.FullResyncInterval,
		MaxResponseBytes:   a.cfg.DAVMaxResponseBytes,
		MaxResourceBytes:   a.cfg.DAVMaxResourceBytes,
		UserAgent:          "caldav-carddav-archiver/" + version,
		Logger:             a.log,
	})
}

func (a *app) restorer(sy *syncer.Syncer) *restore.Engine {
	return restore.New(a.st, a.box, sy.ServerSlot, restore.Options{
		Concurrency:      a.cfg.RestoreConcurrency,
		Prefix:           a.cfg.RestorePrefix,
		Instance:         a.cfg.InstanceName,
		UserAgent:        "caldav-carddav-archiver/" + version,
		MaxResponseBytes: a.cfg.DAVMaxResponseBytes,
		MaxResourceBytes: a.cfg.DAVMaxResourceBytes,
		Location:         a.cfg.Location,
		Logger:           a.log,
	})
}

func newFlags(name, desc string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(fs.Output(), "usage: archiver %s\n\n%s\n", name, desc)
		var has bool
		fs.VisitAll(func(*flag.Flag) { has = true })
		if has {
			_, _ = fmt.Fprintln(fs.Output(), "\nflags:")
			fs.PrintDefaults()
		}
	}
	return fs
}

func sub(args []string, cmds string) (string, []string, error) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(os.Stderr, "subcommands: "+cmds)
		if len(args) == 0 {
			return "", nil, errUsage
		}
		return "", nil, flag.ErrHelp
	}
	return args[0], args[1:], nil
}

func parseID(fs *flag.FlagSet) (int64, error) {
	if fs.NArg() != 1 {
		fs.Usage()
		return 0, errors.New("expected exactly one ID argument")
	}
	id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid ID %q", fs.Arg(0))
	}
	return id, nil
}

// --- server ---

func cmdServer(ctx context.Context, args []string) error {
	name, args, err := sub(args, "add, list, set-api-key, set-service-account")
	if err != nil {
		return err
	}
	switch name {
	case "set-api-key", "set-service-account":
		return serverCredential(ctx, name, args)
	case "add":
		fs := newFlags("server add --kind K --name N --url U [--ca-file F] [--tls-skip-verify]", "Register a source CalDAV/CardDAV server.")
		kind := fs.String("kind", "", "server kind: stalwart, mailcow or generic (required)")
		nm := fs.String("name", "", "unique display name (required)")
		u := fs.String("url", "", "base URL, e.g. https://mail.example.com (required)")
		caFile := fs.String("ca-file", "", "PEM file with an additional trusted CA")
		skip := fs.Bool("tls-skip-verify", false, "disable TLS certificate verification (insecure)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if err := validateServer(*kind, *nm, *u); err != nil {
			return err
		}
		var caPEM string
		if *caFile != "" {
			b, err := os.ReadFile(*caFile)
			if err != nil {
				return err
			}
			if caPEM, err = validatePEM(b); err != nil {
				return err
			}
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		id, err := a.st.CreateServer(ctx, actorCLI, store.Server{
			Kind: *kind, Name: *nm, BaseURL: strings.TrimRight(*u, "/"), TLSSkipVerify: *skip, CAPEM: caPEM,
		})
		if err != nil {
			return err
		}
		if *skip {
			fmt.Fprintln(os.Stderr, "warning: TLS verification is disabled for this server")
		}
		fmt.Printf("server %d created\n", id)
		return nil
	case "list":
		fs := newFlags("server list", "List source servers.")
		if err := fs.Parse(args); err != nil {
			return err
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		servers, err := a.st.ListServers(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tKIND\tNAME\tURL\tTLS")
		for _, s := range servers {
			tls := "verify"
			switch {
			case s.TLSSkipVerify:
				tls = "SKIP-VERIFY"
			case s.CAPEM != "":
				tls = "custom CA"
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", s.ID, s.Kind, s.Name, s.BaseURL, tls)
		}
		return tw.Flush()
	}
	return errUsage
}

func validateServer(kind, name, raw string) error {
	switch kind {
	case "stalwart", "mailcow", "generic":
	default:
		return errors.New("--kind must be stalwart, mailcow or generic")
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("--name is required")
	}
	if err := dav.CheckBaseURL(raw); err != nil {
		return fmt.Errorf("--url %w", err)
	}
	if strings.HasPrefix(raw, "http:") {
		fmt.Fprintln(os.Stderr, "warning: plain http URL: DAV credentials will be sent unencrypted")
	}
	return nil
}

func validatePEM(b []byte) (string, error) {
	if err := dav.CheckCAPEM(b); err != nil {
		return "", fmt.Errorf("--ca-file: %w", err)
	}
	return string(b), nil
}

// --- account ---

func cmdAccount(ctx context.Context, args []string) error {
	name, args, err := sub(args, "add, list, enable, disable, test, purge, restore-credential")
	if err != nil {
		return err
	}
	switch name {
	case "add":
		return accountAdd(ctx, args)
	case "restore-credential":
		return accountRestoreCredential(ctx, args)
	case "purge":
		return accountPurge(ctx, args)
	case "list":
		fs := newFlags("account list", "List archived accounts.")
		if err := fs.Parse(args); err != nil {
			return err
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		accs, err := a.st.ListAccounts(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tSERVER\tEMAIL\tUSERNAME\tMODE\tINTERVAL\tENABLED\tLAST SYNC\tSTATUS")
		for _, c := range accs {
			iv, last := "default", "never"
			if c.SyncInterval > 0 {
				iv = c.SyncInterval.String()
			}
			if c.LastSyncAt != nil {
				last = c.LastSyncAt.Local().Format(time.DateTime)
			}
			_, _ = fmt.Fprintf(tw, "%d\t%d\t%s\t%s\t%s\t%s\t%v\t%s\t%s\n", c.ID, c.ServerID, c.Email, c.Username, c.AuthMode, iv, c.Enabled, last, c.LastStatus)
		}
		return tw.Flush()
	case "enable", "disable":
		fs := newFlags("account "+name+" ID", strings.ToUpper(name[:1])+name[1:]+" scheduled and manual syncs of an account.")
		if err := fs.Parse(args); err != nil {
			return err
		}
		id, err := parseID(fs)
		if err != nil {
			return err
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		if err := a.st.SetAccountEnabled(ctx, actorCLI, id, name == "enable"); err != nil {
			return err
		}
		fmt.Printf("account %d %sd\n", id, name)
		return nil
	case "test":
		fs := newFlags("account test ID", "Run discovery only and print the collections that would be archived.")
		if err := fs.Parse(args); err != nil {
			return err
		}
		id, err := parseID(fs)
		if err != nil {
			return err
		}
		a, err := setupDB(ctx, true)
		if err != nil {
			return err
		}
		defer a.close()
		acc, err := a.st.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		srv, err := a.st.GetServer(ctx, acc.ServerID)
		if err != nil {
			return err
		}
		c, err := a.syncer().Client(acc, srv)
		if err != nil {
			return err
		}
		tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cols, err := c.Discover(tctx, acc.PrincipalURL)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "KIND\tHREF\tNAME\tCOMPONENTS\tSYNC-TOKEN")
		for _, col := range cols {
			tok := "no"
			if col.SyncToken != "" {
				tok = "yes"
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", col.Kind, col.Href, col.DisplayName, strings.Join(col.Components, ","), tok)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Printf("%d collections found\n", len(cols))
		return nil
	}
	return errUsage
}

func accountAdd(ctx context.Context, args []string) error {
	fs := newFlags("account add --server ID --email E [flags] < secret",
		"Add an account to archive. The password / app password is read from stdin\n"+
			"(first line) or from --secret-file; it is never accepted as a flag value.")
	serverID := fs.Int64("server", 0, "source server ID (required)")
	email := fs.String("email", "", "account e-mail address (required)")
	username := fs.String("username", "", "DAV login (default: the e-mail; Stalwart service account: user@dom%svc@dom)")
	mode := fs.String("auth-mode", "app_password", "app_password or service_account")
	principal := fs.String("principal-url", "", "principal URL or path, skips well-known discovery")
	interval := fs.Duration("interval", 0, "sync interval override, e.g. 30m (default: ARCHIVER_SYNC_INTERVAL)")
	display := fs.String("display-name", "", "display name")
	secretFile := fs.String("secret-file", "", "read the secret from this file instead of stdin")
	useSvc := fs.Bool("use-service-account", false, "service_account mode with the server's stored service account (no secret read)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *useSvc {
		*mode = "service_account"
	}
	if *serverID <= 0 || strings.TrimSpace(*email) == "" {
		fs.Usage()
		return errors.New("--server and --email are required")
	}
	if *mode != "app_password" && *mode != "service_account" {
		return errors.New("--auth-mode must be app_password or service_account")
	}
	if *interval != 0 && *interval < time.Minute {
		return errors.New("--interval must be at least 1m")
	}
	if *username == "" {
		*username = *email
	}
	secret := ""
	if !*useSvc {
		var err error
		if secret, err = readSecret(*secretFile, "Secret"); err != nil {
			return err
		}
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	id, err := a.st.CreateAccount(ctx, actorCLI, a.box, store.Account{
		ServerID: *serverID, Email: *email, DisplayName: *display, AuthMode: *mode, Username: *username,
		PrincipalURL: *principal, SyncInterval: *interval,
	}, secret)
	if err != nil {
		return err
	}
	fmt.Printf("account %d created\n", id)
	return nil
}

func accountPurge(ctx context.Context, args []string) error {
	fs := newFlags("account purge --id N --confirm EMAIL [--delete-account]",
		"Permanently delete an account's archive (collections, items, versions, deletion history,\n"+
			"sync runs). Cannot be undone. Without --delete-account the account stays (disabled).")
	id := fs.Int64("id", 0, "account ID (required)")
	confirm := fs.String("confirm", "", "the account's e-mail address, as confirmation (required)")
	delAcc := fs.Bool("delete-account", false, "also delete the account itself and its user assignments")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 || *confirm == "" || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("--id and --confirm are required")
	}
	a, err := setupDB(ctx, false)
	if err != nil {
		return err
	}
	defer a.close()
	res, err := a.st.PurgeAccount(ctx, actorCLI, *id, *confirm, *delAcc)
	if err != nil {
		return err
	}
	fmt.Printf("account %d purged: %d collections, %d items, %d versions, %d sync runs deleted\n",
		*id, res.Collections, res.Items, res.Versions, res.Runs)
	if res.AccountDeleted {
		fmt.Println("the account was deleted")
	} else {
		fmt.Println("the account was disabled; enable it to archive again")
	}
	return nil
}

// readSecret reads the first line of path or stdin (max 4 KiB).
func readSecret(path, prompt string) (string, error) {
	r := io.Reader(os.Stdin)
	if path != "" {
		f, err := os.Open(path) //nolint:gosec // operator-provided path
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		r = f
	} else if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) { //nolint:gosec // fd fits int
		fmt.Fprint(os.Stderr, prompt+" (input hidden): ")
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", errors.New("reading secret failed")
		}
		if len(b) > 4096 {
			return "", errors.New("secret too long")
		}
		if len(b) == 0 {
			return "", errors.New("empty secret: provide it on stdin or via --secret-file")
		}
		return string(b), nil
	}
	line, err := bufio.NewReaderSize(io.LimitReader(r, 4096), 4096).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("reading secret failed")
	}
	secret := strings.TrimRight(line, "\r\n")
	if secret == "" {
		return "", errors.New("empty secret: provide it on stdin or via --secret-file")
	}
	return secret, nil
}

// --- sync ---

func cmdSync(ctx context.Context, args []string) error {
	fs := newFlags("sync --account ID | --all", "Sync now and print a run summary. Exits 1 if a run is not successful.")
	accountID := fs.Int64("account", 0, "account ID")
	all := fs.Bool("all", false, "sync all enabled accounts sequentially")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*accountID > 0) == *all {
		fs.Usage()
		return errors.New("use exactly one of --account or --all")
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	ids := []int64{*accountID}
	if *all {
		accs, err := a.st.ListAccounts(ctx)
		if err != nil {
			return err
		}
		ids = ids[:0]
		for _, acc := range accs {
			if acc.Enabled {
				ids = append(ids, acc.ID)
			}
		}
	}
	sy := a.syncer()
	bad := 0
	for _, id := range ids {
		sum, err := sy.SyncAccount(ctx, id, actorCLI)
		if err != nil {
			fmt.Printf("account %d: %v\n", id, err)
			bad++
			continue
		}
		fmt.Printf("account %d run %d: %s in %s\n  collections %d, new %d, changed %d, deleted %d, unchanged %d\n",
			id, sum.RunID, sum.Status, sum.Duration.Round(time.Millisecond), sum.CollectionsSeen, sum.New, sum.Changed, sum.Deleted, sum.Unchanged)
		for _, e := range sum.Errors {
			fmt.Println("  error: " + e)
		}
		if sum.Status != "success" {
			bad++
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d syncs not successful", bad, len(ids))
	}
	return nil
}

// --- export ---

func cmdExport(ctx context.Context, args []string) error {
	fs := newFlags("export --account ID [--collection ID] [--at RFC3339] [--include-deleted] --out FILE|-",
		"Write an account or collection as ZIP (same format as the web export).")
	accountID := fs.Int64("account", 0, "account ID (required)")
	collectionID := fs.Int64("collection", 0, "only this collection of the account")
	atFlag := fs.String("at", "", "point in time, RFC 3339 (e.g. 2026-12-01T12:00:00+01:00); default now")
	includeDeleted := fs.Bool("include-deleted", false, "include deleted items (in deleted/ folders)")
	out := fs.String("out", "", `output file, or "-" for stdout (required)`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *accountID <= 0 || *out == "" || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("--account and --out are required")
	}
	var at *time.Time
	if *atFlag != "" {
		t, err := time.Parse(time.RFC3339, *atFlag)
		if err != nil {
			return errors.New("--at: expected RFC 3339, e.g. 2026-12-01T12:00:00Z")
		}
		at = &t
	}
	a, err := setupDB(ctx, false)
	if err != nil {
		return err
	}
	defer a.close()

	w := io.Writer(os.Stdout)
	var f *os.File
	if *out != "-" {
		if f, err = os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			return err
		}
		w = f
	}
	metrics.Exports.Inc()
	res, err := export.Write(ctx, a.st, store.Viewer{Admin: true}, w, export.Options{AccountID: *accountID, CollectionID: *collectionID,
		At: at, IncludeDeleted: *includeDeleted, Instance: a.cfg.InstanceName, AppVersion: version})
	if f != nil {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(*out) // never leave a truncated ZIP behind
		}
	}
	if errors.Is(err, store.ErrNotFound) { // nothing was exported, so nothing to audit (like the web 404)
		return errors.New("account or collection not found (the collection must belong to the account)")
	}
	details := map[string]any{"account_id": *accountID, "collection_id": *collectionID, "include_deleted": *includeDeleted,
		"items": res.Items, "complete": err == nil}
	if at != nil {
		details["at"] = at.UTC().Format(time.RFC3339)
	}
	target, targetID := "account", strconv.FormatInt(*accountID, 10)
	if *collectionID > 0 {
		target, targetID = "collection", strconv.FormatInt(*collectionID, 10)
	}
	if aerr := store.Audit(context.WithoutCancel(ctx), a.st.Pool, actorCLI, "export", target, targetID, details); aerr != nil && err == nil {
		err = aerr
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "exported %d items of %s as of %s\n", res.Items, res.Account, res.At.Format(time.RFC3339))
	return nil
}

// --- rotate-key ---

func cmdRotateKey(ctx context.Context, args []string) error {
	fs := newFlags("rotate-key", "Re-encrypt all stored secrets with ARCHIVER_MASTER_KEY. Secrets under\n"+
		"ARCHIVER_MASTER_KEY_OLD are decrypted with it; all changes happen in one transaction.\n"+
		"Afterwards remove ARCHIVER_MASTER_KEY_OLD.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	keys := [][]byte{}
	if a.cfg.MasterKeyOld != nil {
		keys = append(keys, a.cfg.MasterKeyOld)
	}
	box, err := secrets.New(a.cfg.MasterKey, keys...)
	if err != nil {
		return err
	}
	n, err := a.st.RotateSecrets(ctx, actorCLI, box)
	if err != nil {
		return err
	}
	fmt.Printf("re-encrypted %d secrets with key %s\n", n, box.CurrentKeyID())
	return nil
}
