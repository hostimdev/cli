package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hostimdev/cli/api"
)

// --env must override --env-file, and both must merge onto the app's existing
// env rather than replace it.
func TestApplySourceEnv(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".env")
	if err := os.WriteFile(file, []byte("FROM_FILE=1\nOVERRIDDEN=file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	app := api.App{EnvVars: &[]api.EnvVar{{Name: "EXISTING", Value: "keep"}}}
	f := &deployFlags{envFile: file, env: []string{"OVERRIDDEN=flag", "NEW=2"}}

	changed, err := applySource(&app, f)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}

	got := map[string]string{}
	for _, v := range *app.EnvVars {
		got[v.Name] = v.Value
	}
	want := map[string]string{
		"EXISTING":   "keep",
		"FROM_FILE":  "1",
		"OVERRIDDEN": "flag",
		"NEW":        "2",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("got %d vars, want %d", len(got), len(want))
	}
}

// The three states of --health-check-path/--command: unset leaves the field
// alone, set writes it, set-to-empty clears it.
func TestApplySourceHealthCheckAndCommand(t *testing.T) {
	hcp, cmdOverride := "/old", "old-cmd"

	app := api.App{HealthCheckPath: &hcp, CommandOverride: &cmdOverride}
	if changed, err := applySource(&app, &deployFlags{}); err != nil || changed {
		t.Fatalf("unset flags: changed=%v err=%v", changed, err)
	}
	if str(app.HealthCheckPath) != "/old" || str(app.CommandOverride) != "old-cmd" {
		t.Errorf("unset flags modified the app: %q %q", str(app.HealthCheckPath), str(app.CommandOverride))
	}

	f := &deployFlags{healthCheckPath: "/new", healthCheckPathSet: true}
	if changed, err := applySource(&app, f); err != nil || !changed {
		t.Fatalf("set flag: changed=%v err=%v", changed, err)
	}
	if str(app.HealthCheckPath) != "/new" {
		t.Errorf("healthCheckPath = %q, want /new", str(app.HealthCheckPath))
	}
	if str(app.CommandOverride) != "old-cmd" {
		t.Errorf("commandOverride = %q, want it untouched", str(app.CommandOverride))
	}

	f = &deployFlags{healthCheckPathSet: true, commandSet: true}
	if changed, err := applySource(&app, f); err != nil || !changed {
		t.Fatalf("empty flag: changed=%v err=%v", changed, err)
	}
	if str(app.HealthCheckPath) != "" || str(app.CommandOverride) != "" {
		t.Errorf("expected both cleared, got %q %q", str(app.HealthCheckPath), str(app.CommandOverride))
	}
}

// HOS-694: --branch without --git must patch the branch of a git app and keep
// its URL, and must fail on a docker app instead of being dropped.
func TestApplySourceBranchOnly(t *testing.T) {
	var app api.App
	if err := json.Unmarshal([]byte(`{"deploymentSource":{"type":"git","git":{"url":"https://example.com/r.git","branch":"old","dockerfilepath":"Dockerfile"}}}`), &app); err != nil {
		t.Fatal(err)
	}
	if changed, err := applySource(&app, &deployFlags{branch: "main"}); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	src, err := loadSource(app.DeploymentSource)
	if err != nil {
		t.Fatal(err)
	}
	if src.Git.Url != "https://example.com/r.git" || str(src.Git.Branch) != "main" || str(src.Git.Dockerfilepath) != "Dockerfile" {
		t.Errorf("git source = %+v", *src.Git)
	}

	var dock api.App
	if err := json.Unmarshal([]byte(`{"deploymentSource":{"type":"docker","docker":{"image":"nginx"}}}`), &dock); err != nil {
		t.Fatal(err)
	}
	if _, err := applySource(&dock, &deployFlags{branch: "main"}); err == nil {
		t.Error("--branch on a docker app: want an error")
	}
}

// An upload source switches away from git/docker, keeps its dockerfilepath on
// a re-deploy, and is cleared when the app switches to another source.
func TestApplySourceUpload(t *testing.T) {
	var app api.App
	if err := json.Unmarshal([]byte(`{"deploymentSource":{"type":"git","git":{"url":"https://example.com/r.git","dockerfilepath":"Dockerfile"}}}`), &app); err != nil {
		t.Fatal(err)
	}
	f := &deployFlags{source: ".", uploadSha: "abc", dockerfile: "docker/Dockerfile"}
	if changed, err := applySource(&app, f); err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	src, err := loadSource(app.DeploymentSource)
	if err != nil {
		t.Fatal(err)
	}
	if src.Type != string(api.UploadSource) || src.Upload == nil || src.Upload.Sha256 != "abc" {
		t.Fatalf("upload source = %+v", src)
	}
	if src.Git != nil || src.Docker != nil {
		t.Errorf("other sources should be cleared: %+v", src)
	}
	if str(src.Upload.Dockerfilepath) != "docker/Dockerfile" {
		t.Errorf("dockerfilepath = %q", str(src.Upload.Dockerfilepath))
	}

	// A re-deploy without --dockerfile keeps the existing path.
	f = &deployFlags{source: ".", uploadSha: "def"}
	if _, err := applySource(&app, f); err != nil {
		t.Fatal(err)
	}
	src, _ = loadSource(app.DeploymentSource)
	if src.Upload.Sha256 != "def" || str(src.Upload.Dockerfilepath) != "docker/Dockerfile" {
		t.Errorf("re-deploy lost the dockerfilepath: %+v", src.Upload)
	}

	// Switching to git clears the upload block.
	if _, err := applySource(&app, &deployFlags{git: "https://example.com/r.git"}); err != nil {
		t.Fatal(err)
	}
	src, _ = loadSource(app.DeploymentSource)
	if src.Upload != nil || src.Git == nil {
		t.Errorf("git switch left upload behind: %+v", src)
	}
}

func TestPrepareUploadNeedsDockerfile(t *testing.T) {
	dir := t.TempDir()
	if _, err := prepareUpload(context.Background(), nil, "p", &deployFlags{source: dir}, deploymentSource{}, nil); err == nil {
		t.Fatal("expected an error for a directory without a Dockerfile")
	} else if !strings.Contains(err.Error(), "Dockerfile") || !strings.Contains(err.Error(), "--dockerfile") {
		t.Errorf("err = %v, want a Dockerfile hint", err)
	}
}

func TestValidateSourceFlags(t *testing.T) {
	if err := validateSourceFlags(&deployFlags{source: ".", git: "https://x"}); err == nil {
		t.Error("--source with --git should fail")
	}
	if err := validateSourceFlags(&deployFlags{source: ".", dockerImage: "nginx"}); err == nil {
		t.Error("--source with --docker-image should fail")
	}
	if err := validateSourceFlags(&deployFlags{source: "."}); err != nil {
		t.Errorf("--source alone: %v", err)
	}
	if err := validateSourceFlags(&deployFlags{static: true}); err == nil {
		t.Error("--static without --source should fail")
	}
	if err := validateSourceFlags(&deployFlags{source: ".", static: true, dockerfile: "Dockerfile"}); err == nil {
		t.Error("--static with --dockerfile should fail")
	}
}

// A built site (index.html, no Dockerfile) is created without --port and
// gets port 80 and the root Dockerfile.
func TestStaticSiteCreate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &deployFlags{source: dir, plan: "sa-1-1", public: true}
	resolveStatic(f, f.dockerfile)
	if !f.static || f.dockerfile != "Dockerfile" {
		t.Fatalf("static = %v, dockerfile = %q", f.static, f.dockerfile)
	}
	if err := checkNewAppFlags("web", f); err != nil {
		t.Fatalf("checkNewAppFlags: %v", err)
	}
	f.uploadSha = strings.Repeat("a", 64)
	app, err := buildNewApp("web", f)
	if err != nil {
		t.Fatal(err)
	}
	if app.HttpPort == nil || *app.HttpPort != 80 {
		t.Errorf("port = %v, want 80", app.HttpPort)
	}
}

// A built site that also holds a Dockerfile (Jekyll copies one into _site)
// is not auto-detected, so the missing --port error points at --static.
func TestMissingPortHintsStatic(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"index.html", "Dockerfile"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err := checkNewAppFlags("web", &deployFlags{source: dir, plan: "sa-1-1", public: true})
	if err == nil || !strings.Contains(err.Error(), "--static") {
		t.Errorf("err = %v, want a --static hint", err)
	}
}

// Redeploying an existing docker image app updates the image only: the API
// refuses a rebuild for docker apps (HOS-772).
func TestDeployDockerAppSkipsRebuild(t *testing.T) {
	var rebuilt, updated bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/rebuild"):
			rebuilt = true
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"Rebuild is only for apps built from git or an upload."}`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			_, _ = io.WriteString(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/apps/web") && r.Method == http.MethodPut:
			updated = true
			_, _ = io.WriteString(w, `{"name":"web","domains":[],"volumeMounts":[],"deploymentSource":{"type":"docker","docker":{"image":"nginx:2"}}}`)
		case strings.HasSuffix(r.URL.Path, "/apps/web"):
			_, _ = io.WriteString(w, `{"name":"web","domains":[],"volumeMounts":[],"deploymentSource":{"type":"docker","docker":{"image":"nginx:1"}}}`)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	defer srv.Close()

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOSTIM_API_URL", srv.URL)
	t.Setenv("HOSTIM_TOKEN", "hst_test")
	t.Setenv("HOSTIM_PROJECT", "hpr-1")

	root := newRootCmd(&cli{}, "")
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"deploy", "web", "--docker-image", "docker.io/nginx:2", "--wait=false"})
	if err := root.Execute(); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if !updated {
		t.Error("the new image was not sent")
	}
	if rebuilt {
		t.Error("deploy called rebuild on a docker app")
	}
}
