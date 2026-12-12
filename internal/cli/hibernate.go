package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/engine"
	"github.com/takodotid/tack/internal/version"
)

func hibernateLong() string {
	return `Hibernate stops the workload at one site, so that Flux there keeps it
stopped: it hibernates the site's Cluster, pauses its Pooler, has Flux
reconcile, checks that both changes are still there, and waits until the
Cluster runs no Pod. Use it on the old primary's site before a site-loss
run, while its Kubernetes API still answers.

It is a run with its own SiteFailover ledger, at that site. It holds nothing
and writes nothing to Git. The plan refuses a field that Git sets: Flux would
undo it. "tack rehydrate" undoes it.

Hibernating does not fence: the Cluster still declares the primary it
declared. The site-loss run fences it once the site answers:
  ` + version.DocLink("docs/runbooks/site-loss.md") + `

An agent never starts "tack hibernate" without an explicit instruction from a
human for that run, and runs it with --dry-run first.`
}

func rehydrateLong() string {
	return `Rehydrate undoes "tack hibernate" at one site: it removes the Cluster's
hibernation, waits until CloudNativePG runs its Pods again, and resumes its
Pooler.

It is a run with its own SiteFailover ledger, at that site. The plan refuses
while the site's Cluster declares itself primary and another site answers as
primary: fence it first with "tack resume RUN --fence SITE". It also refuses
a field that another field manager set too.

An agent never starts "tack rehydrate" without an explicit instruction from a
human for that run, and runs it with --dry-run first.`
}

// newOneSite returns tack hibernate or tack rehydrate ([RFC#0010]).
func newOneSite(o *options, mode failoverv1.Mode) *cobra.Command {
	var p planFlags
	var yes, dryRun, force bool
	var takeOver []string
	p.oneSite = mode
	name, short, long := "hibernate", "Stop the workload at one site, so that Flux keeps it stopped", hibernateLong()
	if mode == failoverv1.ModeRehydrate {
		name, short, long = "rehydrate", "Start the workload again at a site that tack hibernate stopped", rehydrateLong()
	}
	cmd := &cobra.Command{
		Use:   name + " SITE -f WORKLOAD",
		Short: short,
		Long:  long,
		Example: fmt.Sprintf(`  # Print the plan, and change nothing
  tack %[1]s a -f workload.yaml --dry-run

  # Run it, after reviewing the plan
  tack %[1]s a -f workload.yaml`, name),
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case p.output != "text" && p.output != "yaml" && p.output != "json":
				return usagef("--output must be text, yaml or json")
			case p.output != "text" && !dryRun:
				return usagef("--output goes with --dry-run")
			case force && len(takeOver) == 0:
				return usagef("--force goes with --take-over: it takes over a run that a tack process may still run")
			}
			p.to = args[0]
			out := cmd.OutOrStdout()
			progress := o.progress(out)
			if dryRun {
				progress = o.progress(cmd.ErrOrStderr())
			}
			plan, env, cleanup, err := o.makePlan(cmd.Context(), &p, progress)
			if cleanup != nil {
				defer cleanup()
			}
			if err != nil {
				return err
			}
			if !dryRun {
				return o.start(cmd.Context(), out, plan, env, engine.Options{TakeOver: takeOver, Yes: yes, Force: force})
			}
			if p.output != "text" {
				return writeObject(out, p.output, redacted(plan.SiteFailover))
			}
			printPlan(out, plan, env.Clients)
			fmt.Fprintf(out, "\nNothing was changed. To run this plan: tack %s %s -f %s\n", name, p.to, p.file)
			return nil
		},
	}
	cmd.Flags().StringVarP(&p.file, "file", "f", "", "the Workload file (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the plan and change nothing")
	cmd.Flags().StringVarP(&p.output, "output", "o", "text", "with --dry-run: text, or yaml or json for the SiteFailover the run would create")
	cmd.Flags().BoolVar(&yes, "yes", false, "skip the confirmation; only when a human approved this run")
	cmd.Flags().StringSliceVar(&takeOver, "take-over", nil, "take over the holds of this earlier run, which can no longer finish; repeat it for each run")
	cmd.Flags().BoolVar(&force, "force", false, "with --take-over: "+forceHelp)
	return cmd
}
