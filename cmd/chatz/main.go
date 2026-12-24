package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/spf13/cobra"

	"github.com/rmorlok/chatz/internal/config"
	"github.com/rmorlok/chatz/internal/database"
	"github.com/rmorlok/chatz/internal/service"
)

func main() {
	gin.SetMode(gin.ReleaseMode)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := command().ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "chatz:", err)
		os.Exit(1)
	}
}

func command() *cobra.Command {
	root := &cobra.Command{Use: "chatz", Short: "Chatz services", SilenceUsage: true, SilenceErrors: true}
	serve := &cobra.Command{Use: "serve", Short: "Run the API, worker or both"}
	var path string
	serve.PersistentFlags().StringVar(&path, "config", "", "Path to the YAML configuration")
	for role, help := range map[config.Role]string{
		config.API:    "Run the browser API",
		config.Worker: "Run the background worker",
		config.All:    "Run both roles for local development",
	} {
		serve.AddCommand(&cobra.Command{
			Use: string(role), Short: help,
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				cfg, err := config.Load(path, role)
				if err != nil {
					return err
				}
				return service.Run(cmd.Context(), cfg, service.NewLogger(cmd.ErrOrStderr()), time.Now)
			},
		})
	}
	migrate := &cobra.Command{
		Use: "migrate", Short: "Apply pending PostgreSQL migrations", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(path, config.Migrate)
			if err != nil {
				return err
			}
			return database.Migrate(cmd.Context(), *cfg.Database)
		},
	}
	migrate.Flags().StringVar(&path, "config", "", "Path to the schema owner's YAML configuration")
	root.AddCommand(serve, migrate, usersCommand(openOperator), &cobra.Command{
		Use: "schema", Short: "Write the configuration JSON Schema to stdout", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			schema, err := config.Schema()
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(schema))
			return err
		},
	})
	return root
}
