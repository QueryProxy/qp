package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/QueryProxy/qp/internal/api"
	"github.com/QueryProxy/qp/internal/client"
)

// defaultRunPollInterval is longer than the one of requests: every read of a
// run returns the scripts it covers.
const defaultRunPollInterval = 10 * time.Second

const migrateUsageText = `Usage:
  qp migrate status --project <id|name> --conn <id|name> [--json]
  qp migrate apply --project <id|name> --conn <id|name> [--to N] [--reason <text>] [--wait] [--timeout 30m]

status shows what is applied to a target, what is pending there and whether it
is locked. apply requests a run of the pending migrations; nothing runs until
a reviewer approves it. A locked target takes no run (exit 3). With nothing
pending, apply prints "nothing to apply" and exits 0. The token needs
migrations:read to tell either.

Run "qp migrate <command> -h" for the flags of a command.
`

func (a *App) migrate(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(a.Stderr, migrateUsageText)

		return &exitError{code: ExitError}
	}

	switch args[0] {
	case "status":
		return a.migrateStatus(ctx, args[1:])
	case "apply":
		return a.migrateApply(ctx, args[1:])
	case "help", "-h", "--help", "-help":
		fmt.Fprint(a.Stdout, migrateUsageText)

		return nil
	default:
		return usageError{fmt.Sprintf("unknown command %q", "migrate "+args[0])}
	}
}

// targetFlags name one target of a migration project.
type targetFlags struct {
	project string
	conn    string
}

func (t *targetFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&t.project, "project", "", "migration project id, or its exact name")
	fs.StringVar(&t.conn, "conn", "", "connection id of the target, or its exact name")
}

func (t *targetFlags) validate() error {
	switch {
	case strings.TrimSpace(t.project) == "":
		return usageError{"--project is required"}
	case strings.TrimSpace(t.conn) == "":
		return usageError{"--conn is required"}
	}

	return nil
}

// resolve turns --project and --conn into ids. Numbers are taken as ids, so a
// token that may only request runs works with them; names need migrations:read.
func (t *targetFlags) resolve(ctx context.Context, c *client.Client) (projectID, connID int, err error) {
	projectID, err = resolveRef(strings.TrimSpace(t.project), "migration project", func() ([]named, error) {
		projects, err := c.ListMigrationProjects(ctx)
		if err != nil {
			return nil, migrationError(err)
		}

		out := make([]named, 0, len(projects))
		for _, p := range projects {
			out = append(out, named{p.Id, p.Name})
		}

		return out, nil
	})
	if err != nil {
		return 0, 0, err
	}

	connID, err = resolveRef(strings.TrimSpace(t.conn), "target connection", func() ([]named, error) {
		project, err := c.GetMigrationProject(ctx, projectID)
		if err != nil {
			return nil, migrationError(err)
		}

		out := make([]named, 0, len(project.Targets))
		for _, tg := range project.Targets {
			out = append(out, named{tg.ConnectionId, tg.ConnectionName})
		}

		return out, nil
	})
	if err != nil {
		return 0, 0, err
	}

	return projectID, connID, nil
}

type named struct {
	id   int
	name string
}

// resolveRef matches a reference against the names list returns: exactly
// first, then ignoring case. A number needs no lookup.
func resolveRef(ref, kind string, list func() ([]named, error)) (int, error) {
	if id, err := strconv.Atoi(ref); err == nil {
		if id < 1 {
			return 0, usageError{fmt.Sprintf("%q is not a %s id", ref, kind)}
		}

		return id, nil
	}

	all, err := list()
	if err != nil {
		return 0, fmt.Errorf("cannot look up the %s %q: %w", kind, ref, err)
	}

	var matches []named

	for _, n := range all {
		if n.name == ref {
			matches = append(matches, n)
		}
	}

	if len(matches) == 0 {
		for _, n := range all {
			if strings.EqualFold(n.name, ref) {
				matches = append(matches, n)
			}
		}
	}

	switch len(matches) {
	case 1:
		return matches[0].id, nil
	case 0:
		return 0, fmt.Errorf("no %s named %q is visible to this token (available: %s)", kind, ref, describeNamed(all))
	default:
		return 0, fmt.Errorf("%d %ss are named %q; pass the id instead (%s)", len(matches), kind, ref, describeNamed(matches))
	}
}

func describeNamed(all []named) string {
	if len(all) == 0 {
		return "none"
	}

	const show = 20

	parts := make([]string, 0, show)

	for i, n := range all {
		if i == show {
			parts = append(parts, fmt.Sprintf("... %d more", len(all)-show))

			break
		}

		parts = append(parts, fmt.Sprintf("%s=%d", oneLine(n.name), n.id))
	}

	return strings.Join(parts, ", ")
}

// migrationError explains a 404, which the migration paths also answer while
// the feature is off.
func migrationError(err error) error {
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w (also the answer when migration management is off on the server)", err)
	}

	return err
}

func (a *App) migrateStatus(ctx context.Context, args []string) error {
	var (
		conn   connFlags
		target targetFlags
		asJSON bool
	)

	fs := a.newFlagSet("migrate status", "migrate status --project <id|name> --conn <id|name> [--json]")
	conn.register(fs)
	target.register(fs)
	fs.BoolVar(&asJSON, "json", false, "print the target as JSON")

	pos, err := parse(fs, args)
	if err != nil {
		return a.helpOr(fs, err)
	}

	if len(pos) > 0 {
		return usageError{fmt.Sprintf("unexpected argument %q", pos[0])}
	}

	if err := target.validate(); err != nil {
		return err
	}

	c, err := a.newClient(&conn)
	if err != nil {
		return err
	}

	projectID, connID, err := target.resolve(ctx, c)
	if err != nil {
		return err
	}

	status, err := c.GetMigrationTarget(ctx, projectID, connID)
	if err != nil {
		return migrationError(err)
	}

	if asJSON {
		enc := json.NewEncoder(a.Stdout)
		enc.SetIndent("", "  ")

		if err := enc.Encode(status); err != nil {
			return err
		}
	} else {
		a.printTarget(status)
	}

	// A locked target takes no run, so a pipeline must not carry on.
	if status.State == api.MigrationTargetStatusStateLocked {
		return &exitError{code: ExitFailed}
	}

	return nil
}

func (a *App) printTarget(t *api.MigrationTargetStatus) {
	tw := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	row := func(k, v string) { fmt.Fprintf(tw, "%s:\t%s\n", k, v) }

	row("Project", "#"+strconv.Itoa(t.ProjectId))
	row("Connection", fmt.Sprintf("%s (#%d, %s)", oneLine(t.ConnectionName), t.ConnectionId, t.Driver))

	state := string(t.State)
	if t.LockedReason != nil {
		state += " (" + string(*t.LockedReason) + ")"
	}

	if t.LockedAt != nil {
		state += " since " + t.LockedAt.Format(time.RFC3339)
	}

	row("State", state)

	if t.ActiveRunId != nil {
		row("Open run", "#"+strconv.Itoa(*t.ActiveRunId))
	}

	if s := t.LockedStep; s != nil {
		cause := fmt.Sprintf("migration %d of run #%d is %s", s.Sequence, s.RunId, s.Status)
		if s.ErrorMessage != nil && *s.ErrorMessage != "" {
			cause += ": " + oneLine(*s.ErrorMessage)
		}

		row("Locked by", cause)
	}

	row("Applied", strconv.Itoa(len(t.Applied)))
	row("Pending", strconv.Itoa(len(t.Pending)))
	_ = tw.Flush()

	if len(t.Applied) > 0 {
		fmt.Fprintln(a.Stdout, "\nApplied migrations")
		fmt.Fprintln(tw, "SEQ\tTITLE\tSTATUS\tRUN\tAPPLIED AT")

		for _, m := range t.Applied {
			at := "-"
			if m.AppliedAt != nil {
				at = m.AppliedAt.Format(time.RFC3339)
			}

			fmt.Fprintf(tw, "%d\t%s\t%s\t#%d\t%s\n", m.Sequence, oneLine(m.Title), m.Status, m.RunId, at)
		}

		_ = tw.Flush()
	}

	if len(t.Pending) > 0 {
		fmt.Fprintln(a.Stdout, "\nPending migrations")
		fmt.Fprintln(tw, "SEQ\tTITLE\tTRANSACTION MODE")

		for _, m := range t.Pending {
			mode := "-"
			if m.TxMode != nil {
				mode = string(*m.TxMode)
			}

			fmt.Fprintf(tw, "%d\t%s\t%s\n", m.Sequence, oneLine(m.Title), mode)
		}

		_ = tw.Flush()
	}
}

type applyOptions struct {
	through  int
	reason   string
	wait     bool
	timeout  time.Duration
	interval time.Duration
}

func (o applyOptions) validate(set map[string]bool) error {
	switch {
	case set["to"] && o.through < 1:
		return usageError{"--to must be the number of a pending migration (1 or higher)"}
	case utf8.RuneCountInString(o.reason) > maxReasonChars:
		return usageError{fmt.Sprintf("--reason is longer than %d characters", maxReasonChars)}
	case o.timeout < 0:
		return usageError{"--timeout must not be negative"}
	case o.interval <= 0:
		return usageError{"--poll-interval must be positive"}
	}

	if !o.wait {
		for _, name := range []string{"timeout", "poll-interval"} {
			if set[name] {
				return usageError{fmt.Sprintf("--%s only makes sense with --wait", name)}
			}
		}
	}

	return nil
}

func (a *App) migrateApply(ctx context.Context, args []string) error {
	var (
		conn   connFlags
		target targetFlags
		opts   applyOptions
	)

	fs := a.newFlagSet("migrate apply", "migrate apply --project <id|name> --conn <id|name> [--to N] [--reason <text>] [--wait] [--timeout 30m]")
	conn.register(fs)
	target.register(fs)
	fs.IntVar(&opts.through, "to", 0, "number of the last pending migration to apply (default: every pending one)")
	fs.StringVar(&opts.reason, "reason", "", "why the run is needed (shown to the approver)")
	fs.BoolVar(&opts.wait, "wait", false, "wait for the approval and the run")
	fs.DurationVar(&opts.timeout, "timeout", 30*time.Minute, "with --wait: give up after this long (0 waits forever)")
	fs.DurationVar(&opts.interval, "poll-interval", defaultRunPollInterval, "with --wait: how often to ask the server")

	pos, err := parse(fs, args)
	if err != nil {
		return a.helpOr(fs, err)
	}

	if len(pos) > 0 {
		return usageError{fmt.Sprintf("unexpected argument %q", pos[0])}
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if err := target.validate(); err != nil {
		return err
	}

	if err := opts.validate(set); err != nil {
		return err
	}

	c, err := a.newClient(&conn)
	if err != nil {
		return err
	}

	projectID, connID, err := target.resolve(ctx, c)
	if err != nil {
		return err
	}

	// Waiting reads the run, so find out that the token cannot before a run is
	// filed: an unfollowed run would hold the target.
	if opts.wait {
		if _, err := c.GetMigrationTarget(ctx, projectID, connID); err != nil {
			return fmt.Errorf("cannot read the target, which --wait needs (the token needs migrations:read); no run was requested: %w", migrationError(err))
		}
	}

	body := api.CreateMigrationRun{Kind: api.CreateMigrationRunKindApply}
	if set["to"] {
		body.ThroughSequence = &opts.through
	}

	if strings.TrimSpace(opts.reason) != "" {
		body.Reason = &opts.reason
	}

	run, err := c.CreateMigrationRun(ctx, projectID, connID, body)
	if err != nil {
		if ctx.Err() != nil {
			a.logf("qp: interrupted while requesting the run; the server may have received it - check the project in the web UI")

			return err
		}

		return a.refusedRun(ctx, c, projectID, connID, body.ThroughSequence, err)
	}

	a.logf("run #%d filed: apply of migrations %d-%d on connection %d (%s)", run.Id, run.FromSequence, run.ToSequence, run.ConnectionId, run.Status)
	a.logf("web: %s", run.WebUrl)

	follow := fmt.Sprintf("qp migrate status --project %d --conn %d", projectID, connID)

	if !opts.wait {
		// stdout carries just the id, like `qp submit`.
		fmt.Fprintln(a.Stdout, run.Id)
		a.logf("follow it with: %s", follow)

		return nil
	}

	final, err := a.waitRun(ctx, c, run.Id, follow, opts.timeout, opts.interval)
	if err != nil {
		return err
	}

	return a.finishRun(ctx, c, final, projectID, connID)
}

// refusedRun handles a run the server did not open. A locked target is a failure
// of the pipeline (ExitFailed) and comes first; having nothing to apply is what
// every deploy without a migration looks like, so it is a success; every other
// refusal is a plain error. The server answers 422 for all of them, and the
// target is read to tell them apart: without that read, the refusal stands.
func (a *App) refusedRun(ctx context.Context, c *client.Client, projectID, connID int, through *int, err error) error {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity {
		return migrationError(err)
	}

	// errors.migration is the field the server refuses an empty range under.
	emptyRange := len(apiErr.Fields["migration"]) > 0

	target, readErr := c.GetMigrationTarget(ctx, projectID, connID)

	switch {
	case readErr != nil:
		if ctx.Err() != nil {
			return readErr
		}

		if emptyRange {
			a.logf("qp: could not read the target to check whether anything is pending (that needs migrations:read): %v", readErr)
		}
	case target.State == api.MigrationTargetStatusStateLocked:
		a.printError(err)

		return fail(ExitFailed, "the target is locked and takes no run; a dba resolves it in the web UI (details: qp migrate status --project %d --conn %d)", projectID, connID)
	case emptyRange && nothingToApply(target, through):
		a.logf("nothing to apply: no migration is pending on this target")

		return nil
	}

	return err
}

// nothingToApply reports whether the target is free and has everything asked
// for. A --to that names no applied migration is a mistake, not a success.
func nothingToApply(t *api.MigrationTargetStatus, through *int) bool {
	if t.State != api.MigrationTargetStatusStateReady || t.ActiveRunId != nil || len(t.Pending) > 0 {
		return false
	}

	if through == nil {
		return true
	}

	for _, m := range t.Applied {
		if m.Sequence == *through {
			return true
		}
	}

	return false
}

// runDone reports whether waiting is over: the run reached a final status, or
// a step is in doubt, which no later read can change for this run.
func runDone(r *api.MigrationRun) bool {
	switch r.Status {
	case api.MigrationRunStatusSucceeded, api.MigrationRunStatusFailed, api.MigrationRunStatusStopped,
		api.MigrationRunStatusRejected, api.MigrationRunStatusCancelled:
		return true
	}

	for _, s := range r.Steps {
		if s.Status == api.MigrationRunStepsStatusUnknown {
			return true
		}
	}

	return false
}

func (a *App) waitRun(ctx context.Context, c *client.Client, id int, follow string, timeout, interval time.Duration) (*api.MigrationRun, error) {
	var final *api.MigrationRun

	w := waiting{subject: fmt.Sprintf("run #%d", id), follow: follow}

	err := a.poll(ctx, w, timeout, interval, func(ctx context.Context) (string, bool, error) {
		run, err := c.GetMigrationRun(ctx, id)
		if err != nil {
			return "", false, err
		}

		final = run

		return string(run.Status), runDone(run), nil
	})
	if err != nil {
		return nil, err
	}

	return final, nil
}

// finishRun reports a run that is over and picks the exit code.
func (a *App) finishRun(ctx context.Context, c *client.Client, r *api.MigrationRun, projectID, connID int) error {
	var (
		problems []string
		unknown  bool
	)

	for _, s := range r.Steps {
		switch s.Status {
		case api.MigrationRunStepsStatusNotApplied, api.MigrationRunStepsStatusPartial, api.MigrationRunStepsStatusUnknown:
		default:
			continue
		}

		unknown = unknown || s.Status == api.MigrationRunStepsStatusUnknown

		problem := fmt.Sprintf("migration %d is %s", s.Sequence, s.Status)
		if s.ErrorMessage != nil && *s.ErrorMessage != "" {
			problem += ": " + oneLine(*s.ErrorMessage)
		}

		problems = append(problems, problem)
	}

	switch {
	case r.Status == api.MigrationRunStatusRejected:
		reason := "no reason given"
		if r.RejectionReason != nil && *r.RejectionReason != "" {
			reason = *r.RejectionReason
		}

		return fail(ExitRejected, "run #%d was rejected: %s", r.Id, reason)
	case r.Status == api.MigrationRunStatusCancelled:
		return fail(ExitFailed, "run #%d cancelled", r.Id)
	case r.Status == api.MigrationRunStatusSucceeded && !unknown:
		a.logf("run #%d succeeded: migrations %d-%d applied", r.Id, r.FromSequence, r.ToSequence)

		return nil
	}

	msg := fmt.Sprintf("run #%d %s", r.Id, r.Status)
	if unknown {
		msg = fmt.Sprintf("run #%d has a migration with an unknown outcome", r.Id)
	}

	if len(problems) > 0 {
		msg += "\n  - " + strings.Join(problems, "\n  - ")
	}

	return fail(ExitFailed, "%s%s", msg, lockNote(ctx, c, r, projectID, connID))
}

// lockNote says whether the run left its target locked. The steps do not tell:
// a clean stop leaves a not_applied step on a ready target, and a worker that
// died after the commit leaves an applied one on a locked target.
func lockNote(ctx context.Context, c *client.Client, r *api.MigrationRun, projectID, connID int) string {
	target, err := c.GetMigrationTarget(ctx, projectID, connID)
	if err != nil {
		return fmt.Sprintf("\n  could not read whether the target is locked; check with: qp migrate status --project %d --conn %d", projectID, connID)
	}

	if target.State != api.MigrationTargetStatusStateLocked {
		return ""
	}

	reason := ""
	if target.LockedReason != nil {
		reason = " (" + string(*target.LockedReason) + ")"
	}

	return fmt.Sprintf("\n  the target is locked%s until a dba resolves it in the web UI: %s", reason, r.WebUrl)
}
