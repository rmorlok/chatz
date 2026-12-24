package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/id"
)

type accountStore interface {
	Invite(context.Context, string, time.Duration) (database.Invitation, string, error)
	ListUsers(context.Context) ([]database.User, error)
	RevokeUser(context.Context, id.ID) error
	RevokeInvitation(context.Context, id.ID) error
}

type openAccounts func(context.Context, config.Database) (accountStore, io.Closer, error)

func openOperator(ctx context.Context, cfg config.Database) (accountStore, io.Closer, error) {
	pool, err := database.OpenOperator(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	return database.NewAccounts(pool, time.Now), pool, nil
}

func usersCommand(open openAccounts) *cobra.Command {
	var path string
	var ttl time.Duration
	users := &cobra.Command{Use: "users", Short: "Manage access using the operator database role"}
	users.PersistentFlags().StringVar(&path, "config", "", "Path to the operator's YAML configuration")
	// Cobra's default flag errors can echo raw values.
	users.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New("invalid users flag, check --help")
	})

	invite := &cobra.Command{
		Use: "invite <email>", Args: cobra.ExactArgs(1),
		Short: "Create an invitation and print its private link once",
	}
	invite.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "Lifetime of the invitation")
	list := &cobra.Command{
		Use: "list", Args: cobra.ExactArgs(0),
		Short: "List users and their access status",
	}
	revoke := &cobra.Command{
		Use: "revoke <user-id|invitation-id>", Args: cobra.ExactArgs(1),
		Short: "Disable a user or invalidate an unused invitation",
	}

	run := func(cmd *cobra.Command, args []string) error {
		var target id.ID
		if cmd == revoke {
			target = id.ID(args[0])
			if target.ValidatePrefix(id.PrefixUser) != nil && target.ValidatePrefix(id.PrefixInvitation) != nil {
				return errors.New("expected a user (usr_) or invitation (inv_) ID")
			}
		}
		if cmd == invite && ttl <= 0 {
			return errors.New("--ttl must be positive")
		}
		cfg, err := config.Load(path, config.Operator)
		if err != nil {
			return err
		}
		if cmd == invite && cfg.PublicOrigin == "" {
			return errors.New("publicOrigin is required to create invitations")
		}

		ctx := cmd.Context()
		store, closer, err := open(ctx, *cfg.Database)
		if err != nil {
			return errors.New("cannot open the operator database, check configuration and permissions")
		}
		defer closer.Close()

		out := cmd.OutOrStdout()
		switch cmd {
		case invite:
			inv, secret, err := store.Invite(ctx, args[0], ttl)
			if err != nil {
				return operatorError(err)
			}
			if inv.ID.ValidatePrefix(id.PrefixInvitation) != nil || secret == "" {
				return errors.New("invalid invitation result")
			}
			origin, _ := url.Parse(string(cfg.PublicOrigin)) // validated during configuration loading
			origin.Path = "/"
			link := origin.String() + "#invite=" + url.QueryEscape(secret)
			_, err = fmt.Fprintf(out, "Invitation\t%s\nExpires\t%s\n%s\n", inv.ID, inv.ExpiresAt.UTC().Format(time.RFC3339Nano), link)
			if err != nil {
				return fmt.Errorf("cannot print the new invitation, revoke %s before retrying", inv.ID)
			}
		case list:
			records, err := store.ListUsers(ctx)
			if err != nil {
				return operatorError(err)
			}
			return printUsers(out, records)
		case revoke:
			if target.ValidatePrefix(id.PrefixUser) == nil {
				err = store.RevokeUser(ctx, target)
			} else {
				err = store.RevokeInvitation(ctx, target)
			}
			if err != nil {
				return operatorError(err)
			}
			if _, err := fmt.Fprintf(out, "Revoked\t%s\n", target); err != nil {
				return errors.New("cannot print revocation result")
			}
		}
		return nil
	}
	invite.RunE, list.RunE, revoke.RunE = run, run, run
	users.AddCommand(invite, list, revoke)
	return users
}

func printUsers(out io.Writer, users []database.User) error {
	failure := errors.New("cannot print user list")
	if _, err := fmt.Fprintln(out, "ID\tEMAIL\tDISABLED"); err != nil {
		return failure
	}
	for _, user := range users {
		if user.ID.ValidatePrefix(id.PrefixUser) != nil {
			return failure
		}
		// An identity provider can supply terminal control characters or extra rows.
		email := strings.Map(func(r rune) rune {
			if !unicode.IsPrint(r) {
				return '�'
			}
			return r
		}, user.Email)
		if _, err := fmt.Fprintf(out, "%s\t%s\t%t\n", user.ID, email, user.DisabledAt != nil); err != nil {
			return failure
		}
	}
	return nil
}

func operatorError(err error) error {
	switch {
	case errors.Is(err, database.ErrInvalidInvite):
		return errors.New("invalid invitation email or lifetime")
	case errors.Is(err, database.ErrNotFound):
		return errors.New("user or invitation not found")
	case errors.Is(err, database.ErrInviteConsumed):
		return errors.New("invitation already redeemed")
	case errors.Is(err, database.ErrAccessDenied):
		return errors.New("access denied")
	default:
		return errors.New("account operation failed")
	}
}
