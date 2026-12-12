// Package cli defines the tack command line. The same definition produces
// the help, the man pages and the skill document for AI agents.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/config"
	"github.com/takodotid/tack/internal/engine"
	"github.com/takodotid/tack/internal/kube"
	"github.com/takodotid/tack/internal/redact"
	"github.com/takodotid/tack/internal/version"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitError   = 1
	ExitUsage   = 2
	ExitStopped = 3
	ExitWaiting = 4
)

// Factory builds what a command needs. The binary supplies the real one;
// tests supply fakes.
type Factory interface {
	// Clients returns clients for the given site contexts.
	Clients(kubeconfig string, contexts map[string]string) kube.Clients
	// Env returns an Env for a workload, with its ledger at ledgerSite.
	// Close releases what it holds.
	Env(ctx context.Context, kubeconfig string, spec *failoverv1.WorkloadSpec, ledgerSite string, out io.Writer) (env *engine.Env, close func(), err error)
}

type options struct {
	factory    Factory
	kubeconfig string
	skill      bool
	now        func() time.Time
	stdin      io.Reader
	isTerminal func() bool
	// stderr takes warnings. The root command sets it before any command runs.
	stderr io.Writer
	// reachWaits are the pauses between the checks of a site in the search
	// for runs. Nil uses engine.DefaultReachWaits.
	reachWaits []time.Duration

	mu sync.Mutex
	// named holds the sites that a search for runs left out and that a
	// progress line named: each is named once ([RFC#0009] Requirement 16).
	named map[string]bool
}

const rootLong = `Tack switches a stateful workload's primary from one site to another: a
planned switchover, or a failover after a site is lost. It acts through the
workload's own API, keeps GitOps in step, and records every step in a
SiteFailover ledger in the new primary's cluster.

A run has four phases. Each step is recorded before it starts and after it ends:

  Hold             annotate only the objects the run changes with
                   kustomize.toolkit.fluxcd.io/reconcile: disabled, so Flux
                   stops applying them
  Failover         change the live objects through the workload's API, in
                   order, waiting for each condition
  PromoteToGitOps  commit to Git the values that are now live
  Release          check that Git equals live, remove the annotations, and
                   check that Flux changed nothing

Only the operator starts a run. Tack never decides to fail over by itself.

"tack hibernate" and "tack rehydrate" are runs at one site, with only the
Failover phase: they stop the workload there, or start it again.

Rules for AI agents:
  - An agent never starts "tack run", "tack resume", "tack hibernate" or
    "tack rehydrate" without an explicit instruction from a human for that
    run.
  - "tack plan" comes first. Show its output to the human before any run.
  - An agent never passes --yes, --fence, --accept-git-head, --accept-behind,
    --take-over or --force unless the human's instruction for that run names
    it.
  - "tack plan" and "tack status" only read; an agent may run them freely.
  - When a run stops, report its reason and message to the human and wait.

Exit codes:
  0  success
  1  error
  2  usage error
  3  the run stopped and waits for the operator (see tack status)
  4  the run waits for something outside it, such as Git (tack resume later)`

// Hooks that tests replace.
var (
	nowFunc              = time.Now
	stdin      io.Reader = os.Stdin
	isTerminal           = stdinIsTerminal
	reachWaits []time.Duration
)

// NewRoot returns the tack command.
func NewRoot(f Factory) *cobra.Command {
	o := &options{factory: f, now: nowFunc, stdin: stdin, isTerminal: isTerminal, stderr: os.Stderr, reachWaits: reachWaits}
	root := &cobra.Command{
		Use:           "tack",
		Short:         "Switch a stateful workload's primary between sites, with GitOps kept in step",
		Long:          rootLong,
		Version:       version.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			o.stderr = cmd.ErrOrStderr()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if o.skill {
				return writeSkill(cmd.OutOrStdout(), cmd)
			}
			return cmd.Help()
		},
	}
	root.PersistentFlags().StringVar(&o.kubeconfig, "kubeconfig", "", "kubeconfig file holding every site's context (default: the standard kubeconfig loading rules)")
	root.Flags().BoolVar(&o.skill, "skill", false, "print a guide for AI agents as a skill document and exit")
	root.AddCommand(newPlan(o), newRun(o), newResume(o), newStatus(o), newAbandon(o), newPrune(o),
		newOneSite(o, failoverv1.ModeHibernate), newOneSite(o, failoverv1.ModeRehydrate), newCompletion())
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	// tack completion is its own command, with tack's help ([RFC#0009] Requirement 33).
	root.CompletionOptions.DisableDefaultCmd = true
	complete(root)
	return root
}

// Execute runs the command line and returns the exit code.
func Execute(ctx context.Context, f Factory, args []string, stdout, stderr io.Writer) int {
	root := NewRoot(f)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.ExecuteContext(ctx)
	if err == nil {
		return ExitOK
	}
	fmt.Fprintf(stderr, "%s\n", lookOf(stderr).red("tack: "+redact.Text(err.Error())))
	var u usageError
	switch {
	case errors.As(err, &u):
		return ExitUsage
	case errors.Is(err, engine.ErrStopped):
		return ExitStopped
	case errors.Is(err, engine.ErrWaiting):
		return ExitWaiting
	}
	return ExitError
}

// loadWorkload reads the Workload file, and warns when its apiVersion is
// deprecated.
func (o *options) loadWorkload(file string) (*config.Workload, error) {
	w, err := config.Load(file)
	if err != nil {
		return nil, err
	}
	if w.APIVersion == config.DeprecatedAPIVersion {
		fmt.Fprintf(o.stderr, "tack: warning: %s: apiVersion %s is deprecated; use %s\n", file, w.APIVersion, failoverv1.GroupVersion)
	}
	return w, nil
}

type usageError struct{ error }

func usagef(format string, a ...any) error { return usageError{fmt.Errorf(format, a...)} }
