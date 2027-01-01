package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/senet/gar-cleanup/internal/engine"
	"github.com/senet/gar-cleanup/internal/k8s"
	"github.com/senet/gar-cleanup/internal/policy"
	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// Cloud Run sends SIGTERM when a job runs out of time.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		os.Exit(1)
	}
}

// newRootCmd builds the command tree. Tests pass engine options to replace the
// connection to Google Cloud.
func newRootCmd(opts ...engine.Option) *cobra.Command {
	var (
		policyFile string
		live       bool
		clusters   k8s.Config
		noK8sGuard bool
		project    string
		location   string
	)

	root := &cobra.Command{
		Use:   "gar-cleanup",
		Short: "Google Artifact Registry image lifecycle manager",
		Long: `gar-cleanup removes stale container images from Google Artifact Registry
according to a YAML policy. Dry-run is the default. To delete, pass --live and
set dry_run: false in the policy.`,
	}

	run := &cobra.Command{
		Use:   "run",
		Short: "Execute a cleanup run (dry-run by default)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true // the arguments are fine from here on

			pol, err := policy.LoadFile(policyFile)
			if err != nil {
				return fmt.Errorf("loading policy: %w", err)
			}

			cfg := engine.Config{
				Project:         project,
				Location:        location,
				DryRun:          !live,
				PolicyFile:      policyFile,
				WithoutK8sGuard: noK8sGuard,
			}

			opts := slices.Clone(opts)
			if clusters.Enabled() {
				guard, err := k8s.NewClusterGuard(clusters)
				if err != nil {
					return fmt.Errorf("setting up the Kubernetes guard: %w", err)
				}
				opts = append(opts, engine.WithGuard(guard))
			}

			eng, err := engine.New(cfg, pol, opts...)
			if errors.Is(err, engine.ErrNoK8sGuard) {
				return fmt.Errorf("%w; pass --k8s-context for every cluster that uses them, or --no-k8s-guard to delete without this protection", err)
			}
			if err != nil {
				return fmt.Errorf("creating engine: %w", err)
			}

			return eng.Run(cmd.Context())
		},
	}

	run.Flags().StringVar(&policyFile, "policy", "policy.yaml", "Path to YAML policy file")
	run.Flags().BoolVar(&live, "live", false, "Execute live deletions; the policy must also set dry_run: false")
	run.Flags().StringArrayVar(&clusters.Contexts, "k8s-context", nil, "Keep the images that the cluster of this kubeconfig context uses; repeat it for every cluster")
	run.Flags().StringVar(&clusters.Kubeconfig, "kubeconfig", "", "Kubeconfig file (default $KUBECONFIG or ~/.kube/config); without --k8s-context, its current context is used")
	run.Flags().BoolVar(&clusters.InCluster, "k8s-in-cluster", false, "Keep the images that the cluster gar-cleanup runs in uses")
	run.Flags().BoolVar(&noK8sGuard, "no-k8s-guard", false, "Allow --live without checking which images Kubernetes workloads use")
	run.Flags().StringVar(&project, "project", os.Getenv("GOOGLE_CLOUD_PROJECT"), "GCP project ID")
	run.Flags().StringVar(&location, "location", "us-central1", "GAR location")

	for _, flag := range []string{"k8s-context", "kubeconfig", "k8s-in-cluster"} {
		run.MarkFlagsMutuallyExclusive("no-k8s-guard", flag)
	}

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("gar-cleanup %s (%s) built %s\n", version, commit, date)
		},
	}

	root.AddCommand(run, versionCmd)
	return root
}
