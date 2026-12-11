package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"github.com/hostimdev/cli/api"
	"github.com/hostimdev/cli/internal/client"
)

func backupsRestoreCmd(c *cli) *cobra.Command {
	var as string
	var wait bool
	cmd := &cobra.Command{
		Use:   "restore <backup-id> --as <new-name>",
		Short: "Restore a backup into a new database or volume",
		Long: "Restore a backup into a NEW database or volume. The new resource has the same plan\n" +
			"as the source and is billed like any other. The source is not changed.\n" +
			"Find the backup ID with: hostim backups ls <resource>",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if as == "" {
				return userErr("--as <new-name> is required: the name of the new database or volume.")
			}
			cl, project, err := c.clientAndProject(cmd.Context())
			if err != nil {
				return err
			}
			rst, err := startRestore(cmd.Context(), cl, project, args[0], as)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if !wait {
				if c.jsonOut() {
					p := c.printer
					p.Out = out
					return p.JSON(rst)
				}
				fmt.Fprintf(out, "Restore %s started. The new %s %s is being created.\n", rst.Name, restoreNoun(rst.Kind), rst.TargetName)
				fmt.Fprintln(out, "Check progress: hostim backups restores")
				return nil
			}

			// Ctrl-C stops the wait without killing the process; the restore
			// continues on the server.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()

			final, err := awaitRestore(ctx, cl, project, rst.Name, cmd.ErrOrStderr())
			if errors.Is(err, errRestoreWaitInterrupted) {
				fmt.Fprintln(cmd.ErrOrStderr(), err.Error())
				return nil
			}
			if err != nil {
				return err
			}
			if c.jsonOut() {
				p := c.printer
				p.Out = out
				if err := p.JSON(final); err != nil {
					return err
				}
			}
			if final.Phase == "Failed" {
				return restoreFailedErr(final)
			}
			if !c.jsonOut() {
				fmt.Fprintf(out, "The new %s %s was created.\n", restoreNoun(final.Kind), final.TargetName)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&as, "as", "", "name of the new database or volume (required)")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the restore to finish")
	return cmd
}

func backupsRestoresCmd(c *cli) *cobra.Command {
	return &cobra.Command{
		Use:   "restores",
		Short: "List the project's restores",
		Long:  "List the project's restores, newest first. Finished restores are kept for 7 days.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, project, err := c.clientAndProject(cmd.Context())
			if err != nil {
				return err
			}
			resp, err := cl.ListRestoresWithResponse(cmd.Context(), project, &api.ListRestoresParams{})
			if err != nil {
				return err
			}
			if err := checkResp(resp.StatusCode(), resp.Body); err != nil {
				return err
			}
			items := []api.Restore{}
			if resp.JSON200 != nil {
				items = append(items, resp.JSON200.Items...)
			}
			sort.SliceStable(items, func(i, j int) bool {
				return items[i].CreatedAt.After(items[j].CreatedAt)
			})
			rows := make([][]string, 0, len(items))
			for _, r := range items {
				rows = append(rows, []string{r.Name, string(r.Kind), r.SourceName, r.TargetName, r.Phase, backupTime(&r.CreatedAt)})
			}
			if len(rows) == 0 && !c.jsonOut() {
				fmt.Fprintln(cmd.OutOrStdout(), "No restores.")
				return nil
			}
			p := c.printer
			p.Out = cmd.OutOrStdout()
			return p.Render(items, []string{"NAME", "KIND", "FROM", "NEW", "PHASE", "STARTED (" + localZone() + ")"}, rows)
		},
	}
}

// restoreNoun names what a restore creates: a volume, or a database for the
// two database kinds.
func restoreNoun(k api.RestoreKind) string {
	if k == api.RestoreKindVolume {
		return "volume"
	}
	return "database"
}

// restoreRmCommand is the command that deletes the resource a failed restore
// left behind.
func restoreRmCommand(r *api.Restore) string {
	switch r.Kind {
	case api.RestoreKindVolume:
		return "hostim volumes rm " + r.TargetName
	case api.RestoreKindMysql:
		return "hostim db mysql rm " + r.TargetName
	default:
		return "hostim db postgres rm " + r.TargetName
	}
}

// restoreFailedErr builds the error for a failed restore. The new resource was
// created before the load started, so it still exists and may be incomplete.
func restoreFailedErr(r *api.Restore) error {
	reason := str(r.Error)
	if reason == "" {
		reason = "the restore failed"
	}
	return userErr("The restore failed: %s\nThe new %s %s exists but may be empty or incomplete. Delete it with: %s\nThen run the restore again with a new name.",
		reason, restoreNoun(r.Kind), r.TargetName, restoreRmCommand(r))
}

// startRestore asks the server to restore a backup into a new resource and
// returns the new restore.
func startRestore(ctx context.Context, cl *api.ClientWithResponses, project, backupID, name string) (*api.Restore, error) {
	resp, err := cl.CreateRestoreWithResponse(ctx, project, api.CreateRestoreJSONRequestBody{BackupId: backupID, Name: name})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode() == http.StatusNotFound {
		return nil, userErr("No backup %s. List them with: hostim backups ls <resource>", backupID)
	}
	if err := checkResp(resp.StatusCode(), resp.Body); err != nil {
		return nil, err
	}
	if resp.JSON202 == nil {
		return nil, client.ErrEmptyResponse
	}
	return resp.JSON202, nil
}

// awaitRestore polls the restore until it reaches a terminal phase. One
// progress line goes to stderr, as in awaitBackup. A Pending restore shows the
// reason the server gives for waiting.
func awaitRestore(ctx context.Context, cl *api.ClientWithResponses, project, name string, errW io.Writer) (*api.Restore, error) {
	term := isTerminalWriter(errW)
	start := time.Now()
	var last time.Time
	for {
		resp, err := cl.GetRestoreWithResponse(ctx, project, name)
		if err != nil {
			if ctx.Err() != nil {
				if term {
					fmt.Fprintln(errW)
				}
				return nil, errRestoreWaitInterrupted
			}
			return nil, err
		}
		if resp.StatusCode() == http.StatusNotFound {
			return nil, userErr("Restore %s is no longer listed. Check: hostim backups restores", name)
		}
		if err := checkResp(resp.StatusCode(), resp.Body); err != nil {
			return nil, err
		}
		if resp.JSON200 == nil {
			return nil, client.ErrEmptyResponse
		}
		r := resp.JSON200
		switch r.Phase {
		case "Succeeded", "Failed":
			if term {
				fmt.Fprintln(errW)
			}
			return r, nil
		}

		line := fmt.Sprintf("Restoring %s… (%s)", r.TargetName, time.Since(start).Truncate(time.Second))
		if r.Phase == "Pending" {
			if m := str(r.Message); m != "" {
				line = fmt.Sprintf("Waiting to restore %s: %s (%s)", r.TargetName, m, time.Since(start).Truncate(time.Second))
			}
		}
		if term {
			fmt.Fprintf(errW, "\r\033[K%s", line)
		} else if last.IsZero() || time.Since(last) >= downloadProgressInterval {
			fmt.Fprintln(errW, line)
			last = time.Now()
		}

		select {
		case <-ctx.Done():
			if term {
				fmt.Fprintln(errW)
			}
			return nil, errRestoreWaitInterrupted
		case <-time.After(backupPollInterval):
		}
	}
}
