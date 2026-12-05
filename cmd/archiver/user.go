// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/virtualben89/caldav-carddav-archiver/internal/auth"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// cmdUser manages web users from the CLI: bootstrap of the first admin and
// recovery (password, 2FA, lockout). Every change is audited with actor "cli".
func cmdUser(ctx context.Context, args []string) error {
	name, args, err := sub(args, "create-admin, list, reset-password, reset-2fa, disable, enable")
	if err != nil {
		return err
	}
	switch name {
	case "create-admin":
		fs := newFlags("user create-admin --username U [--email E] < password",
			"Create an administrator. The password is read from stdin (first line) or a\n"+
				"no-echo prompt; it is never accepted as a flag. 2FA is set up at first login.")
		username := fs.String("username", "", "login name (required)")
		email := fs.String("email", "", "e-mail address")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if !store.ValidUsername(*username) {
			return errors.New("--username: 1-64 characters of A-Z a-z 0-9 . _ @ -")
		}
		hash, err := readNewPassword()
		if err != nil {
			return err
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		id, err := a.st.CreateUser(ctx, actorCLI, store.User{Username: *username, Email: strings.TrimSpace(*email),
			Role: store.RoleAdmin, PasswordHash: hash})
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("user %q already exists", *username)
		}
		if err != nil {
			return err
		}
		fmt.Printf("admin %d created; set up 2FA at the first login\n", id)
		return nil
	case "list":
		fs := newFlags("user list", "List web users.")
		if err := fs.Parse(args); err != nil {
			return err
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		users, err := a.st.ListUsers(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ID\tUSERNAME\tROLE\t2FA\tDISABLED\tLOCKED\tLAST LOGIN")
		for _, u := range users {
			last, locked := "never", "no"
			if u.LastLoginAt != nil {
				last = u.LastLoginAt.Local().Format(time.DateTime)
			}
			if u.LockedUntil != nil && time.Now().Before(*u.LockedUntil) {
				locked = "until " + u.LockedUntil.Local().Format(time.TimeOnly)
			}
			_, _ = fmt.Fprintf(tw, "%d\t%s\t%s\t%v\t%v\t%s\t%s\n", u.ID, u.Username, u.Role, u.TOTPEnabled, u.Disabled, locked, last)
		}
		return tw.Flush()
	case "reset-password", "reset-2fa", "disable", "enable":
		desc := map[string]string{ //nolint:gosec // G101 false positive: help texts, not credentials
			"reset-password": "Set a new password (stdin or no-echo prompt); ends all sessions of the user.",
			"reset-2fa":      "Remove TOTP and recovery codes; ends all sessions. Admins re-enroll at the next login.",
			"disable":        "Disable the user and end all sessions (not the last active admin).",
			"enable":         "Enable the user and clear a login lockout.",
		}[name]
		fs := newFlags("user "+name+" --username U", desc)
		username := fs.String("username", "", "login name (required)")
		if err := fs.Parse(args); err != nil {
			return err
		}
		var hash string
		if name == "reset-password" {
			var err error
			if hash, err = readNewPassword(); err != nil {
				return err
			}
		}
		a, err := setupDB(ctx, false)
		if err != nil {
			return err
		}
		defer a.close()
		u, err := a.st.GetUserByUsername(ctx, *username)
		if err != nil {
			return fmt.Errorf("user %q: %w", *username, err)
		}
		switch name {
		case "reset-password":
			err = a.st.SetPassword(ctx, actorCLI, "user.password_reset", u.ID, hash, false, nil)
		case "reset-2fa":
			if err = a.st.DisableTOTP(ctx, actorCLI, "user.2fa_reset", u.ID); err == nil {
				err = a.st.RevokeSessions(ctx, u.ID, nil)
			}
		default:
			err = a.st.SetUserDisabled(ctx, actorCLI, u.ID, name == "disable")
		}
		if err != nil {
			return err
		}
		fmt.Printf("user %s: %s done\n", u.Username, name)
		return nil
	}
	return errUsage
}

// readNewPassword reads a password (twice when interactive), checks the
// length policy and returns its Argon2id hash.
func readNewPassword() (string, error) {
	pw, err := readSecret("", "Password")
	if err != nil {
		return "", err
	}
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) { //nolint:gosec // fd fits int
		again, err := readSecret("", "Repeat password")
		if err != nil {
			return "", err
		}
		if again != pw {
			return "", errors.New("passwords do not match")
		}
	}
	if err := auth.ValidatePassword(pw); err != nil {
		return "", err
	}
	return auth.HashPassword(pw)
}
