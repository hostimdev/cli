package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/hostimdev/cli/api"
	"github.com/hostimdev/cli/internal/config"
	"github.com/hostimdev/cli/internal/output"
)

// restoreServer serves create/get/list of restores for project hpr-1.
type restoreServer struct {
	*httptest.Server

	mu         sync.Mutex
	createBody api.RestoreRequest
	createCode int
	createMsg  string
	kind       api.RestoreKind
	phases     []api.Restore // answers of successive GETs; the last one repeats
	gets       int
	list       []api.Restore
}

func newRestoreServer(t *testing.T) *restoreServer {
	t.Helper()
	rs := &restoreServer{kind: api.RestoreKindPostgres}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/hpr-1/restores", func(w http.ResponseWriter, r *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &rs.createBody)
			if rs.createCode != 0 {
				writeJSON(t, w, rs.createCode, map[string]string{"message": rs.createMsg})
				return
			}
			writeJSON(t, w, http.StatusAccepted, api.Restore{
				Name: "restore-1", BackupId: rs.createBody.BackupId, Kind: rs.kind,
				SourceName: "main", TargetName: rs.createBody.Name, Phase: "Pending",
			})
			return
		}
		writeJSON(t, w, http.StatusOK, api.RestoreList{Items: rs.list})
	})
	mux.HandleFunc("/api/projects/hpr-1/restores/restore-1", func(w http.ResponseWriter, _ *http.Request) {
		rs.mu.Lock()
		defer rs.mu.Unlock()
		i := rs.gets
		if i >= len(rs.phases) {
			i = len(rs.phases) - 1
		}
		rs.gets++
		writeJSON(t, w, http.StatusOK, rs.phases[i])
	})
	rs.Server = httptest.NewServer(mux)
	t.Cleanup(rs.Close)
	return rs
}

func (rs *restoreServer) getCount() int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.gets
}

// restoreRun runs a backups subcommand against the server and returns stdout,
// stderr and the error.
func restoreRun(t *testing.T, ctx context.Context, rs *restoreServer, jsonOut bool, build func(*cli) *cobra.Command, args ...string) (string, string, error) {
	t.Helper()
	c := &cli{
		resolved: config.Resolved{Token: "t", APIURL: rs.URL, Project: "hpr-1"},
		printer:  output.Printer{Format: output.FormatTable},
	}
	if jsonOut {
		c.printer.Format = output.FormatJSON
	}
	cmd := build(c)
	var out, errW bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errW)
	cmd.SetArgs(args)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.ExecuteContext(ctx)
	return out.String(), errW.String(), err
}

func TestRestoreStartText(t *testing.T) {
	rs := newRestoreServer(t)
	out, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1", "--as", "main-copy")
	if err != nil {
		t.Fatal(err)
	}
	if rs.createBody.BackupId != "bk-1" || rs.createBody.Name != "main-copy" {
		t.Errorf("request body = %+v", rs.createBody)
	}
	want := "Restore restore-1 started. The new database main-copy is being created.\nCheck progress: hostim backups restores\n"
	if out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	if rs.getCount() != 0 {
		t.Errorf("polled %d times without --wait", rs.getCount())
	}
}

func TestRestoreStartVolumeWording(t *testing.T) {
	rs := newRestoreServer(t)
	rs.kind = api.RestoreKindVolume
	out, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1", "--as", "data-copy")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "The new volume data-copy is being created.") {
		t.Errorf("output = %q", out)
	}
}

func TestRestoreStartJSON(t *testing.T) {
	rs := newRestoreServer(t)
	out, _, err := restoreRun(t, context.Background(), rs, true, backupsRestoreCmd, "bk-1", "--as", "main-copy")
	if err != nil {
		t.Fatal(err)
	}
	var got api.Restore
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %q (%v)", out, err)
	}
	if got.Name != "restore-1" || got.TargetName != "main-copy" || got.Phase != "Pending" {
		t.Errorf("restore = %+v", got)
	}
}

func TestRestoreMissingAs(t *testing.T) {
	rs := newRestoreServer(t)
	_, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1")
	if err == nil || !strings.Contains(err.Error(), "--as") {
		t.Fatalf("err = %v, want a message about --as", err)
	}
	if rs.createBody.BackupId != "" {
		t.Error("the API was called without --as")
	}
}

func TestRestoreErrorMapping(t *testing.T) {
	cases := []struct {
		code int
		msg  string
		want string
	}{
		{http.StatusNotFound, "not found", "No backup bk-1. List them with: hostim backups ls <resource>"},
		{http.StatusConflict, "a database named main-copy already exists", "a database named main-copy already exists"},
		{http.StatusBadRequest, "name must be a DNS label", "name must be a DNS label"},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			rs := newRestoreServer(t)
			rs.createCode, rs.createMsg = tc.code, tc.msg
			_, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1", "--as", "main-copy")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestRestoreWaitSucceeded(t *testing.T) {
	downloadFast(t)
	rs := newRestoreServer(t)
	msg := "waiting for the backup storage"
	rs.phases = []api.Restore{
		{Name: "restore-1", Kind: api.RestoreKindPostgres, TargetName: "main-copy", Phase: "Pending", Message: &msg},
		{Name: "restore-1", Kind: api.RestoreKindPostgres, TargetName: "main-copy", Phase: "Running"},
		{Name: "restore-1", Kind: api.RestoreKindPostgres, TargetName: "main-copy", Phase: "Succeeded"},
	}
	out, errOut, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1", "--as", "main-copy", "--wait")
	if err != nil {
		t.Fatal(err)
	}
	if out != "The new database main-copy was created.\n" {
		t.Errorf("stdout = %q", out)
	}
	if rs.getCount() != 3 {
		t.Errorf("polls = %d, want 3", rs.getCount())
	}
	// The Pending message reaches the user, on stderr.
	if !strings.Contains(errOut, msg) {
		t.Errorf("stderr = %q, want the Pending message %q", errOut, msg)
	}
}

func TestRestoreWaitSucceededJSON(t *testing.T) {
	downloadFast(t)
	rs := newRestoreServer(t)
	rs.kind = api.RestoreKindVolume
	rs.phases = []api.Restore{{Name: "restore-1", Kind: api.RestoreKindVolume, TargetName: "data-copy", Phase: "Succeeded"}}
	out, _, err := restoreRun(t, context.Background(), rs, true, backupsRestoreCmd, "bk-1", "--as", "data-copy", "--wait")
	if err != nil {
		t.Fatal(err)
	}
	var got api.Restore
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Phase != "Succeeded" {
		t.Errorf("output = %q (%v)", out, err)
	}
}

func TestRestoreWaitFailed(t *testing.T) {
	downloadFast(t)
	cases := []struct {
		kind api.RestoreKind
		rm   string
		noun string
	}{
		{api.RestoreKindPostgres, "hostim db postgres rm main-copy", "database"},
		{api.RestoreKindMysql, "hostim db mysql rm main-copy", "database"},
		{api.RestoreKindVolume, "hostim volumes rm main-copy", "volume"},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			rs := newRestoreServer(t)
			rs.kind = tc.kind
			reason := "restic: snapshot not found"
			rs.phases = []api.Restore{
				{Name: "restore-1", Kind: tc.kind, TargetName: "main-copy", Phase: "Running"},
				{Name: "restore-1", Kind: tc.kind, TargetName: "main-copy", Phase: "Failed", Error: &reason},
			}
			out, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoreCmd, "bk-1", "--as", "main-copy", "--wait")
			if err == nil {
				t.Fatal("a failed restore must return an error (non-zero exit)")
			}
			for _, want := range []string{reason, "The new " + tc.noun + " main-copy exists but may be empty or incomplete", tc.rm, "new name"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want containing %q", err, want)
				}
			}
			if strings.Contains(out, "was created") {
				t.Errorf("stdout claims success: %q", out)
			}
		})
	}
}

func TestRestoreWaitInterrupted(t *testing.T) {
	downloadFast(t)
	rs := newRestoreServer(t)
	rs.phases = []api.Restore{{Name: "restore-1", Kind: api.RestoreKindPostgres, TargetName: "main-copy", Phase: "Running"}}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	out, errOut, err := restoreRun(t, ctx, rs, false, backupsRestoreCmd, "bk-1", "--as", "main-copy", "--wait")
	if err != nil {
		t.Fatalf("an interrupted wait is not an error, got %v", err)
	}
	if !strings.Contains(errOut, "stopped waiting; the restore keeps running") {
		t.Errorf("stderr = %q", errOut)
	}
	if strings.Contains(out, "was created") {
		t.Errorf("stdout claims success: %q", out)
	}
}

func TestAwaitRestoreGone(t *testing.T) {
	downloadFast(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, http.StatusNotFound, map[string]string{"message": "not found"})
	}))
	defer srv.Close()
	_, err := awaitRestore(context.Background(), backupClient(t, srv.URL), "hpr-1", "restore-1", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no longer listed") {
		t.Fatalf("err = %v", err)
	}
}

func TestRestoresList(t *testing.T) {
	rs := newRestoreServer(t)
	older := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	rs.list = []api.Restore{
		{Name: "restore-old", Kind: api.RestoreKindVolume, SourceName: "data", TargetName: "data-old", Phase: "Succeeded", CreatedAt: older},
		{Name: "restore-new", Kind: api.RestoreKindPostgres, SourceName: "main", TargetName: "main-copy", Phase: "Running", CreatedAt: older.Add(48 * time.Hour)},
	}

	out, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoresCmd)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"NAME", "KIND", "FROM", "NEW", "PHASE", "STARTED", "restore-new", "postgres", "main-copy", "Running", "volume", "data-old", "Succeeded"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "restore-new") > strings.Index(out, "restore-old") {
		t.Errorf("newest restore must come first:\n%s", out)
	}

	out, _, err = restoreRun(t, context.Background(), rs, true, backupsRestoresCmd)
	if err != nil {
		t.Fatal(err)
	}
	var got []api.Restore
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got) != 2 {
		t.Fatalf("JSON output = %q (%v)", out, err)
	}
}

func TestRestoresListEmpty(t *testing.T) {
	rs := newRestoreServer(t)
	out, _, err := restoreRun(t, context.Background(), rs, false, backupsRestoresCmd)
	if err != nil {
		t.Fatal(err)
	}
	if out != "No restores.\n" {
		t.Errorf("output = %q", out)
	}
	out, _, err = restoreRun(t, context.Background(), rs, true, backupsRestoresCmd)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("JSON output = %q, want []", out)
	}
}

func TestBackupsHasRestoreCommands(t *testing.T) {
	root := newRootCmd(&cli{}, "")
	for _, name := range []string{"restore", "restores"} {
		cmd, _, err := root.Find([]string{"backups", name})
		if err != nil || cmd.Name() != name {
			t.Errorf("hostim backups %s is not registered (%v)", name, err)
		}
	}
}
