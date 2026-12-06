// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func cmdRestore(ctx context.Context, args []string) error {
	if len(args) > 0 && (args[0] == "status" || args[0] == "cancel") {
		return restoreJobCmd(ctx, args[0], args[1:])
	}
	fs := newFlags("restore --collection ID | --items ID,ID | --version ID [flags]",
		"Restore archived data into a NEW collection on the server (never overwrites or deletes).\n"+
			"Writes with the target account's restore credential. Without --wait the job is queued\n"+
			"for a running \"serve\"; with --wait it runs in this process.")
	collection := fs.Int64("collection", 0, "restore this collection")
	items := fs.String("items", "", "restore these items (comma-separated item IDs)")
	versionID := fs.Int64("version", 0, "restore exactly this item version")
	atFlag := fs.String("at", "", "point in time, RFC 3339 (default now; not with --version)")
	includeDeleted := fs.Bool("include-deleted", false, "also restore items deleted at that time (--collection)")
	target := fs.Int64("target-account", 0, "write into this archived account (default: the source account)")
	name := fs.String("name", "", `name of the new collection (default "Restored-<date time> <original name>")`)
	newUIDs := fs.Bool("new-uids", false, "assign new UIDs to all items (default: keep, new UID only on conflict)")
	keepSched := fs.Bool("keep-scheduling", false, "keep scheduling as is (the server may send invitations!)")
	dryRun := fs.Bool("dry-run", false, "only print the plan")
	wait := fs.Bool("wait", false, "run the job now in this process and wait for it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	req := restore.Request{CollectionID: *collection, VersionID: *versionID, IncludeDeleted: *includeDeleted,
		TargetAccountID: *target, Name: *name, NewUIDs: *newUIDs, StripScheduling: !*keepSched}
	for _, s := range strings.Split(*items, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("--items: invalid ID %q", s)
		}
		req.ItemIDs = append(req.ItemIDs, id)
	}
	if *atFlag != "" {
		t, err := time.Parse(time.RFC3339, *atFlag)
		if err != nil {
			return errors.New("--at: expected RFC 3339, e.g. 2026-12-01T12:00:00Z")
		}
		req.At = &t
	}
	n := 0
	for _, set := range []bool{req.CollectionID > 0, len(req.ItemIDs) > 0, req.VersionID > 0} {
		if set {
			n++
		}
	}
	if n != 1 || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("use exactly one of --collection, --items or --version")
	}
	a, err := setupDB(ctx, true)
	if err != nil {
		return err
	}
	defer a.close()
	eng := a.restorer(a.syncer())
	if *dryRun {
		p, err := eng.Plan(ctx, req)
		if err != nil {
			return err
		}
		printPlan(p)
		if p.Target.RestoreMode == "" {
			fmt.Println("warning: the target account has no restore credential; the restore cannot start")
		}
		return nil
	}
	id, p, err := eng.Create(ctx, actorCLI, req)
	if err != nil {
		return err
	}
	printPlan(p)
	fmt.Printf("restore job %d created\n", id)
	if !*wait {
		fmt.Println("queued: a running \"archiver serve\" executes it; see \"archiver restore status --job", id, "\"")
		return nil
	}
	if err := eng.RunJob(ctx, id); err != nil {
		return err
	}
	return printJob(ctx, a.st, id)
}

// accountRestoreCredential: archiver account restore-credential set|test|clear.
// The secret is read like every other secret (no-echo prompt, stdin or
// --secret-file), never from a flag value. All three actions are audited.
func accountRestoreCredential(ctx context.Context, args []string) error {
	action, args, err := sub(args, "set, test, clear")
	if err != nil {
		return err
	}
	desc := map[string]string{
		"set": "Store the account's restore (write) credential. Mode app_password reads the secret from a\n" +
			"no-echo prompt, stdin (first line) or --secret-file; service_account uses the server's service\n" +
			"account and impersonates --username (default: the account's e-mail).",
		"test":  "Check the restore credential: discovery and the privileges the server reports (creates nothing).",
		"clear": "Remove the restore credential.",
	}[action]
	if desc == "" {
		return errUsage
	}
	fs := newFlags("account restore-credential "+action+" --id N", desc)
	id := fs.Int64("id", 0, "account ID (required)")
	mode := fs.String("mode", "app_password", "app_password or service_account (set only)")
	username := fs.String("username", "", "login (app_password) or impersonated user (service_account); default: the account's e-mail")
	secretFile := fs.String("secret-file", "", "read the secret from this file instead of stdin (set, app_password)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *id <= 0 || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("--id is required")
	}
	if action == "set" && *mode != "app_password" && *mode != "service_account" {
		return errors.New("--mode must be app_password or service_account")
	}
	secret := ""
	if action == "set" && *mode == "app_password" {
		if secret, err = readSecret(*secretFile, "Restore secret"); err != nil {
			return err
		}
	}
	a, err := setupDB(ctx, action != "clear")
	if err != nil {
		return err
	}
	defer a.close()
	acc, err := a.st.GetAccount(ctx, *id)
	if err != nil {
		return err
	}
	switch action {
	case "clear":
		if err := a.st.SetRestoreCredential(ctx, actorCLI, a.box, *id, "", "", ""); err != nil {
			return err
		}
		fmt.Printf("restore credential of account %d removed\n", *id)
		return nil
	case "set":
		user := strings.TrimSpace(*username)
		if user == "" {
			user = acc.Email
		}
		if len(user) > 254 {
			return errors.New("--username too long")
		}
		err := a.st.SetRestoreCredential(ctx, actorCLI, a.box, *id, *mode, user, secret)
		if errors.Is(err, store.ErrInvalid) {
			return errors.New("invalid credential (service_account needs a service account stored on the server)")
		} else if err != nil {
			return err
		}
		fmt.Printf("restore credential of account %d stored (%s, %s)\n", *id, *mode, user)
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	homes, err := a.restorer(a.syncer()).TestWrite(tctx, *id)
	cancel()
	if aerr := store.Audit(ctx, a.st.Pool, actorCLI, "account.restore_test", "account", strconv.FormatInt(*id, 10),
		map[string]any{"ok": err == nil, "homes": len(homes)}); aerr != nil {
		return aerr
	}
	for _, h := range homes {
		fmt.Printf("%-11s %s  privileges: %s\n", h.Kind, h.Href, strings.Join(h.Privileges, ","))
	}
	if errors.Is(err, restore.ErrNoCred) {
		return errors.New("the account has no restore credential")
	}
	if err != nil {
		return err
	}
	fmt.Println("ok: the server reports write permission (not guaranteed: some servers, e.g. Stalwart, report it even without the right to create collections)")
	return nil
}

func printPlan(p *restore.Plan) {
	j := p.Job
	at := "version"
	if j.PointInTime != nil {
		at = j.PointInTime.UTC().Format(time.RFC3339)
	}
	fmt.Printf("source:   %s (%s, at %s)\ntarget:   %s on %s\nname:     %s\nitems:    %d (", j.SourceLabel, j.SourceKind, at,
		p.Target.Email, p.TargetServer, j.CollectionName, len(p.Items))
	first := true
	for k, n := range p.Kinds {
		if !first {
			fmt.Print(", ")
		}
		fmt.Printf("%s %d", k, n)
		first = false
	}
	fmt.Printf("), %d deleted, %d bytes\n", p.Deleted, p.Bytes)
	fmt.Printf("uids:     %d duplicates get a new UID; new UIDs for all: %v\nschedule: %d items with organizer/attendees; strip scheduling: %v\n",
		p.DupUIDs, j.NewUIDs, p.Scheduling, j.StripScheduling)
	if p.SourceCutoff != nil && j.PointInTime != nil && j.PointInTime.Before(*p.SourceCutoff) {
		fmt.Printf("warning:  before the retention cutoff %s: the archive state may be incomplete\n", p.SourceCutoff.UTC().Format(time.RFC3339))
	}
}

func restoreJobCmd(ctx context.Context, cmd string, args []string) error {
	fs := newFlags("restore "+cmd+" --job N", map[string]string{
		"status": "Show a restore job and its failed items.",
		"cancel": "Cancel a queued or running restore job (written items stay on the server).",
	}[cmd])
	job := fs.Int64("job", 0, "job ID (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *job <= 0 || fs.NArg() > 0 {
		fs.Usage()
		return errors.New("--job is required")
	}
	a, err := setupDB(ctx, cmd == "cancel")
	if err != nil {
		return err
	}
	defer a.close()
	if cmd == "cancel" {
		if err := a.restorer(a.syncer()).Cancel(ctx, actorCLI, *job); errors.Is(err, store.ErrInvalid) {
			return errors.New("the job has already finished")
		} else if err != nil {
			return err
		}
		fmt.Printf("cancellation of job %d requested\n", *job)
	}
	return printJob(ctx, a.st, *job)
}

func printJob(ctx context.Context, st *store.Store, id int64) error {
	j, err := st.RestoreJob(ctx, id)
	if err != nil {
		return err
	}
	fmt.Printf("job %d: %s  total %d, written %d, failed %d, skipped %d\n", j.ID, j.Status, j.Total, j.Written, j.Failed, j.Skipped)
	fmt.Printf("collection: %q %s\n", j.CollectionName, j.CollectionHref)
	for _, sp := range j.Splits {
		fmt.Printf("split:      %s items in %q %s (the server takes one component type per calendar)\n", sp.Component, sp.Name, sp.Href)
	}
	if j.Error != "" {
		fmt.Println("error: " + j.Error)
	}
	items, _, err := st.RestoreJobItems(ctx, id, true, 0, 100)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ITEM\tNAME\tSTATUS\tERROR")
		for _, it := range items {
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%d\t%s\n", it.ItemID, it.Name, it.HTTPStatus, it.Error)
		}
		_ = tw.Flush()
	}
	if j.Status == store.JobFailed || j.Status == store.JobPartial {
		return fmt.Errorf("restore job %d %s", j.ID, j.Status)
	}
	return nil
}
