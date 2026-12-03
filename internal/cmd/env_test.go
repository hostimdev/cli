package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// runEnvGet runs `env get --app web` plus extra args against a fake API and
// returns what it printed to stdout.
func runEnvGet(t *testing.T, extra ...string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"name":"DB_PASSWORD","value":"s3cr3t"},{"name":"EMPTY","value":""}]`)
	}))
	defer srv.Close()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOSTIM_API_URL", srv.URL)
	t.Setenv("HOSTIM_TOKEN", "hst_test")
	t.Setenv("HOSTIM_PROJECT", "hpr-1")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()

	root := newRootCmd(&cli{}, "")
	root.SetArgs(append([]string{"env", "get", "--app", "web"}, extra...))
	runErr := root.Execute()
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if runErr != nil {
		t.Fatalf("env get: %v", runErr)
	}
	return string(out)
}

func TestEnvGetMasksValuesByDefault(t *testing.T) {
	for _, args := range [][]string{nil, {"-o", "json"}} {
		out := runEnvGet(t, args...)
		if strings.Contains(out, "s3cr3t") {
			t.Errorf("args %v: secret printed:\n%s", args, out)
		}
		if !strings.Contains(out, "DB_PASSWORD") || !strings.Contains(out, "********") {
			t.Errorf("args %v: want name and mask:\n%s", args, out)
		}
	}
}

func TestEnvGetShowValues(t *testing.T) {
	out := runEnvGet(t, "--show-values")
	if !strings.Contains(out, "s3cr3t") {
		t.Errorf("--show-values did not print the value:\n%s", out)
	}
}
