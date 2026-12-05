// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// serverCredential implements "server set-api-key" and "server set-service-account".
func serverCredential(ctx context.Context, name string, args []string) error {
	var fs = newFlags("server set-api-key --id N [--clear] < key",
		"Store the provider management API key (read from stdin or a no-echo prompt; never a flag).")
	if name == "set-service-account" {
		fs = newFlags("server set-service-account --id N --username U [--clear] < secret",
			"Store the service-account login (Stalwart: account with the \"impersonate\" permission).\nThe password is read from stdin or a no-echo prompt.")
	}
	id := fs.Int64("id", 0, "server ID (required)")
	clearIt := fs.Bool("clear", false, "remove the stored credential")
	username := ""
	if name == "set-service-account" {
		fs.StringVar(&username, "username", "", "service account login, e.g. archiver@example.com")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 || fs.NArg() > 0 || (name == "set-service-account" && !*clearIt && (username == "" || strings.ContainsAny(username, "%:"))) {
		fs.Usage()
		return errors.New("--id is required (and --username without % or : for set-service-account)")
	}
	secret := ""
	if !*clearIt {
		prompt := "API key"
		if name == "set-service-account" {
			prompt = "Service account password"
		}
		var err error
		if secret, err = readSecret("", prompt); err != nil {
			return err
		}
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	if name == "set-api-key" {
		err = a.st.SetServerAPIKey(ctx, actorCLI, a.box, *id, strings.TrimSpace(secret))
	} else {
		if *clearIt {
			username = ""
		}
		err = a.st.SetServerServiceAccount(ctx, actorCLI, a.box, *id, username, secret)
	}
	if errors.Is(err, store.ErrInUse) {
		return errors.New("the service account is used by archive accounts; it cannot be removed")
	}
	if err != nil {
		return err
	}
	fmt.Printf("server %d: %s %s\n", *id, strings.TrimPrefix(name, "set-"), map[bool]string{true: "removed", false: "stored"}[*clearIt])
	return nil
}

func (a *app) provider(sv store.Server) (provider.Provider, error) {
	key, err := sv.APIKey(a.box)
	if err != nil {
		return nil, err
	}
	return provider.New(provider.Config{Kind: sv.Kind, BaseURL: sv.BaseURL, APIURL: sv.APIURL, APIKey: key,
		TLSSkipVerify: sv.TLSSkipVerify, CAPEM: sv.CAPEM, UserAgent: "caldav-carddav-archiver/" + version})
}

// listRemote lists the server's accounts, records and audits the check.
func (a *app) listRemote(ctx context.Context, serverID int64) (store.Server, []provider.RemoteAccount, error) {
	sv, err := a.st.GetServer(ctx, serverID)
	if err != nil {
		return sv, nil, fmt.Errorf("server %d: %w", serverID, err)
	}
	p, err := a.provider(sv)
	var accs []provider.RemoteAccount
	if err == nil {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		accs, err = p.ListAccounts(lctx)
		cancel()
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_ = a.st.RecordAPICheck(context.WithoutCancel(ctx), sv.ID, msg)
	if aerr := store.Audit(context.WithoutCancel(ctx), a.st.Pool, actorCLI, "provider.list", "server", fmt.Sprint(sv.ID),
		map[string]any{"ok": err == nil, "accounts": len(accs), "error_kind": provider.KindOf(err)}); aerr != nil && err == nil {
		err = aerr
	}
	return sv, accs, err
}

func cmdProvider(ctx context.Context, args []string) error {
	name, args, err := sub(args, "list-accounts, import")
	if err != nil {
		return err
	}
	switch name {
	case "list-accounts":
		fs := newFlags("provider list-accounts --server N [--json]", "List the accounts of a Mailcow or Stalwart server via its management API.")
		serverID := fs.Int64("server", 0, "server ID (required)")
		asJSON := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *serverID <= 0 || fs.NArg() > 0 {
			fs.Usage()
			return errors.New("--server is required")
		}
		a, err := setupDB(ctx, true)
		if err != nil {
			return err
		}
		defer a.close()
		sv, accs, err := a.listRemote(ctx, *serverID)
		if err != nil {
			return err
		}
		archived, err := archivedMap(ctx, a.st, sv.ID)
		if err != nil {
			return err
		}
		if *asJSON {
			type row struct {
				provider.RemoteAccount
				ArchivedAccountID int64 `json:"archived_account_id,omitempty"`
			}
			out := make([]row, 0, len(accs))
			for _, ra := range accs {
				out = append(out, row{ra, archived[strings.ToLower(ra.Email)]})
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tEMAIL\tNAME\tDOMAIN\tACTIVE\tKIND\tARCHIVED")
		for _, ra := range accs {
			arch := "-"
			if id := archived[strings.ToLower(ra.Email)]; id != 0 {
				arch = fmt.Sprintf("account %d", id)
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\n", ra.ID, ra.Email, ra.Name, ra.Domain, ra.Active, ra.Kind, arch)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "%d accounts\n", len(accs))
		return nil
	case "import":
		return providerImport(ctx, args)
	}
	return errUsage
}

func archivedMap(ctx context.Context, st *store.Store, serverID int64) (map[string]int64, error) {
	accs, err := st.ServerAccounts(ctx, serverID)
	if err != nil {
		return nil, err
	}
	m := map[string]int64{}
	for _, a := range accs {
		m[strings.ToLower(a.Email)] = a.ID
	}
	return m, nil
}

func providerImport(ctx context.Context, args []string) error {
	fs := newFlags("provider import --server N (--email a@x,b@y | --all-new) --auth-mode service_account|app_password [flags]",
		"Create archive accounts for remote accounts and test each DAV connection.\n"+
			"app_password mode reads \"email<TAB>password\" lines from stdin (accounts without a line are skipped).\n"+
			"Accounts already archived on the server are left untouched.")
	serverID := fs.Int64("server", 0, "server ID (required)")
	emails := fs.String("email", "", "comma-separated addresses to import")
	allNew := fs.Bool("all-new", false, "import every remote account not archived yet (active ones only)")
	mode := fs.String("auth-mode", "", "service_account or app_password (required)")
	interval := fs.Duration("interval", 0, "sync interval override, e.g. 30m")
	keepFailed := fs.Bool("keep-failed-enabled", false, "keep accounts enabled even if their connection test fails")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *serverID <= 0 || (*emails == "") == !*allNew || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("--server and exactly one of --email or --all-new are required")
	}
	if *mode != importer.ModeServiceAccount && *mode != importer.ModeAppPassword {
		return errors.New("--auth-mode must be service_account or app_password")
	}
	if *interval != 0 && *interval < time.Minute {
		return errors.New("--interval must be at least 1m")
	}
	var passwords map[string]string
	if *mode == importer.ModeAppPassword {
		var err error
		if passwords, err = readPasswordLines(os.Stdin); err != nil {
			return err
		}
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	sv, remote, err := a.listRemote(ctx, *serverID)
	if err != nil {
		return err
	}
	archived, err := archivedMap(ctx, a.st, sv.ID)
	if err != nil {
		return err
	}
	byEmail := map[string]provider.RemoteAccount{}
	for _, ra := range remote {
		byEmail[strings.ToLower(ra.Email)] = ra
	}
	var sel []provider.RemoteAccount
	if *allNew {
		for _, ra := range remote {
			if ra.Active && archived[strings.ToLower(ra.Email)] == 0 {
				sel = append(sel, ra)
			}
		}
	} else {
		for _, e := range strings.Split(*emails, ",") {
			ra, ok := byEmail[strings.ToLower(strings.TrimSpace(e))]
			if !ok {
				return fmt.Errorf("%q is not an account on the server", strings.TrimSpace(e))
			}
			sel = append(sel, ra)
		}
	}
	if len(sel) == 0 {
		fmt.Println("nothing to import")
		return nil
	}
	res, err := importer.Run(ctx, a.st, a.box, a.syncer().Client, importer.Request{Server: sv, Accounts: sel, Mode: *mode,
		Passwords: passwords, Interval: *interval, DisableFailed: !*keepFailed, Actor: actorCLI})
	clear(passwords)
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "EMAIL\tACCOUNT\tRESULT\tENABLED\tCALENDARS\tADDRESSBOOKS\tERROR")
	bad := 0
	for _, r := range res {
		if r.Status == importer.StatusFailed || r.Status == importer.StatusError || r.Status == importer.StatusSkipped {
			bad++
		}
		_, _ = fmt.Fprintf(tw, "%s\t%d\t%s\t%v\t%d\t%d\t%s\n", r.Email, r.AccountID, r.Status, r.Enabled, r.Calendars, r.AddressBooks, r.Error)
	}
	_ = tw.Flush()
	if err != nil {
		return err
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d accounts not imported cleanly", bad, len(res))
	}
	return nil
}

// readPasswordLines reads "email<TAB>password" lines (max 1 MiB total).
func readPasswordLines(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	sc.Buffer(make([]byte, 0, 8192), 8192)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		email, pw, ok := strings.Cut(line, "\t")
		if !ok || strings.TrimSpace(email) == "" || pw == "" || len(pw) > 4096 {
			return nil, fmt.Errorf("stdin line %d: expected \"email<TAB>password\"", n) // never echo the line
		}
		out[strings.ToLower(strings.TrimSpace(email))] = pw
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("reading passwords from stdin failed")
	}
	if len(out) == 0 {
		return nil, errors.New("no \"email<TAB>password\" lines on stdin")
	}
	return out, nil
}
