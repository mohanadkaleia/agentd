package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"agentd/internal/app"
	"agentd/internal/state/overview"
	"agentd/internal/tools"
)

func readJob(path string) (app.Spec, error) {
	info, err := os.Stat(path)
	if err != nil {
		return app.Spec{}, err
	}
	if info.Size() > app.MaxJobFile {
		return app.Spec{}, fmt.Errorf("%s is larger than %d KB", path, app.MaxJobFile>>10)
	}
	body, err := os.ReadFile(path) //nolint:gosec // the job file is one the owner named on the command line
	if err != nil {
		return app.Spec{}, err
	}
	spec, err := app.ParseJob(path, body)
	if err != nil {
		return spec, fmt.Errorf("%s: %w", path, err)
	}
	return spec, nil
}

func createFromFile(ctx context.Context, a *app.App, path string, dryRun bool) (string, error) {
	spec, err := readJob(path)
	if err != nil {
		return "", err
	}
	if !dryRun {
		return a.Create(ctx, spec)
	}
	if err := a.Check(spec); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	for _, w := range a.PolicyWarnings(spec.Policy) {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	normal, _ := json.MarshalIndent(spec, "", "  ")
	fmt.Println(string(normal))
	return "", nil
}

func export(ctx context.Context, a *app.App, id, format string) error {
	spec, err := a.Export(ctx, id)
	if err != nil {
		return err
	}
	switch format {
	case "json":
		out, _ := json.MarshalIndent(spec, "", "  ")
		fmt.Println(string(out))
	case "md":
		out, err := spec.Markdown()
		if err != nil {
			return err
		}
		fmt.Print(out)
	default:
		return fmt.Errorf("-format must be md or json")
	}
	return nil
}

func show(ctx context.Context, a *app.App, id string) error {
	if strings.HasPrefix(id, "tsk_") {
		return showTask(ctx, os.Stdout, a, id)
	}
	o, err := overview.Get(ctx, a.Runner, id)
	if err != nil {
		return err
	}
	return overview.Write(os.Stdout, o)
}

// showTask prints a task and what its agent wrote at each step about what it did and why.
func showTask(ctx context.Context, out io.Writer, a *app.App, id string) error {
	t, err := a.Tasks.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("show task %s: %w", id, err)
	}
	notes, err := a.Runner.StepNotes(ctx, id)
	if err != nil {
		return fmt.Errorf("show task %s: %w", id, err)
	}
	fmt.Fprintf(out, "%s  %s  (%s)\n", t.ID, cell(t.Title), t.Status)
	if len(notes) == 0 {
		fmt.Fprintln(out, "no step notes")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, n := range notes {
		fmt.Fprintf(w, "%s\tstep %d\t%s\t%s\n", n.At.Local().Format("01-02 15:04"), n.Step,
			cell(strings.Join(n.Tools, ",")), cell(n.Text))
	}
	return w.Flush()
}

func notifications(ctx context.Context, out io.Writer, a *app.App) error {
	rows, err := a.DB.QueryContext(ctx, `SELECT n.id, n.severity, a.name, n.title, n.body,
		CASE WHEN n.failed_at IS NOT NULL THEN 'delivery failed: ' || COALESCE(n.last_error, '')
		     WHEN n.attempts > 0 THEN 'retrying: ' || COALESCE(n.last_error, '')
		     ELSE 'waiting' END
		FROM notifications n
		JOIN assignments a ON a.id = n.assignment_id WHERE n.status = 'pending' ORDER BY n.created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer w.Flush()
	for rows.Next() {
		var id, severity, name, title, body, delivery string
		if err := rows.Scan(&id, &severity, &name, &title, &body, &delivery); err != nil {
			return err
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", id, severity, cell(name), cell(tools.Scrub(title)), cell(tools.Scrub(body)), cell(delivery))
	}
	return rows.Err()
}

// cell is stored text as printed in one cell of a line: no terminal escapes, no line breaks.
func cell(s string) string {
	return tools.Flat(sanitize(s))
}
