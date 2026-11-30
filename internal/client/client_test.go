package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hostimdev/cli/api"
	"github.com/hostimdev/cli/internal/config"
)

func TestCheck(t *testing.T) {
	if err := Check(200, nil); err != nil {
		t.Errorf("200 should be nil, got %v", err)
	}
	if err := Check(204, []byte("")); err != nil {
		t.Errorf("204 should be nil, got %v", err)
	}

	err := Check(404, []byte(`{"error":"not_found","message":"app not found"}`))
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if apiErr.Status != 404 || apiErr.Code != "not_found" {
		t.Errorf("got %+v", apiErr)
	}
	if apiErr.Error() != "app not found (not_found)" {
		t.Errorf("message = %q", apiErr.Error())
	}

	// Non-JSON body falls back to a status-based message, plus the hint for
	// statuses whose fix is always the same.
	err = Check(500, []byte("boom"))
	if err == nil || err.Error() != "request failed with status 500; the API failed, not your request; retry in a moment" {
		t.Errorf("fallback message = %v", err)
	}

	// An auth failure names the command that fixes it, whatever the API said.
	err = Check(401, []byte(`{"error":"unauthorized","message":"invalid token"}`))
	if err == nil || !strings.Contains(err.Error(), "hostim login") {
		t.Errorf("401 message = %v, want a `hostim login` hint", err)
	}

	// A limited token's 403 points at the console, not at `hostim login`.
	err = Check(403, []byte(`{"error":"this API token lacks the create permission"}`))
	if err == nil || !strings.Contains(err.Error(), "console.hostim.dev/api-tokens") ||
		strings.Contains(err.Error(), "hostim login") {
		t.Errorf("scoped 403 message = %v, want a console hint", err)
	}

	// Any other 403 explains itself.
	err = Check(403, []byte(`{"error":"the project owner cannot be removed"}`))
	if err == nil || err.Error() != "the project owner cannot be removed" {
		t.Errorf("403 message = %v, want no hint", err)
	}

	// Statuses the user caused are left alone.
	err = Check(404, []byte(`{"message":"app not found"}`))
	if err == nil || err.Error() != "app not found" {
		t.Errorf("404 message = %v, want no hint", err)
	}
}

func TestNewRequiresToken(t *testing.T) {
	if _, err := New(config.Resolved{APIURL: "https://x"}); err != config.ErrNoToken {
		t.Errorf("err = %v, want ErrNoToken", err)
	}
}

func TestBearerHeaderInjected(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c, err := New(config.Resolved{Token: "sekret", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetProjectsWithResponse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer sekret" {
		t.Errorf("Authorization = %q, want Bearer sekret", gotAuth)
	}
}

func TestRetryOn429RespectsRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Retry-After", "0") // don't slow the test
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.GetProjectsWithResponse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != 200 {
		t.Errorf("final status = %d, want 200 after retry", resp.StatusCode())
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("server calls = %d, want 2 (one 429 + one success)", got)
	}
}

func TestRetryGivesUpAfterMax(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
	}))
	defer srv.Close()

	c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.GetProjectsWithResponse(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode() != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 after exhausting retries", resp.StatusCode())
	}
	// initial + 4 retries = 5 attempts
	if got := atomic.LoadInt32(&calls); got != 5 {
		t.Errorf("calls = %d, want 5", got)
	}
}

func TestPollBuild(t *testing.T) {
	tests := []struct {
		name     string
		statuses []api.AppStatusBuildStatus
		wantErr  error
		wantEnd  api.AppStatusBuildStatus
	}{
		{"succeeds after running", []api.AppStatusBuildStatus{
			api.AppStatusBuildStatusRunning, api.AppStatusBuildStatusSucceeded,
		}, nil, api.AppStatusBuildStatusSucceeded},
		{"fails", []api.AppStatusBuildStatus{
			api.AppStatusBuildStatusRunning, api.AppStatusBuildStatusFailed,
		}, ErrBuildFailed, api.AppStatusBuildStatusFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var idx int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := atomic.AddInt32(&idx, 1) - 1
				if int(i) >= len(tc.statuses) {
					i = int32(len(tc.statuses) - 1)
				}
				bs := tc.statuses[i]
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"buildStatus":"` + string(bs) + `","runtimeStatus":"running"}`))
			}))
			defer srv.Close()

			c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			res, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, true, nil, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if res.BuildStatus != tc.wantEnd {
				t.Errorf("end build status = %q, want %q", res.BuildStatus, tc.wantEnd)
			}
		})
	}
}

// TestPollBuildDocker covers a build-less (docker image) deploy: buildStatus
// stays empty and the poll terminates on runtimeStatus instead.
func TestPollBuildDocker(t *testing.T) {
	tests := []struct {
		name     string
		statuses []api.AppStatusRuntimeStatus
		wantErr  error
		wantEnd  api.AppStatusRuntimeStatus
	}{
		{"running", []api.AppStatusRuntimeStatus{
			api.AppStatusRuntimeStatusPending, api.AppStatusRuntimeStatusRunning,
		}, nil, api.AppStatusRuntimeStatusRunning},
		{"imagePullBackoff", []api.AppStatusRuntimeStatus{
			api.AppStatusRuntimeStatusPending, api.AppStatusRuntimeStatusImagePullBackoff,
		}, ErrDeployFailed, api.AppStatusRuntimeStatusImagePullBackoff},
		{"crashing x3 fails", []api.AppStatusRuntimeStatus{
			api.AppStatusRuntimeStatusPending,
			api.AppStatusRuntimeStatusCrashing,
			api.AppStatusRuntimeStatusCrashing,
			api.AppStatusRuntimeStatusCrashing,
		}, ErrDeployFailed, api.AppStatusRuntimeStatusCrashing},
		{"crash then recovers", []api.AppStatusRuntimeStatus{
			api.AppStatusRuntimeStatusPending,
			api.AppStatusRuntimeStatusCrashing,
			api.AppStatusRuntimeStatusPending,
			api.AppStatusRuntimeStatusRunning,
		}, nil, api.AppStatusRuntimeStatusRunning},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var idx int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := atomic.AddInt32(&idx, 1) - 1
				if int(i) >= len(tc.statuses) {
					i = int32(len(tc.statuses) - 1)
				}
				rs := tc.statuses[i]
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"buildStatus":"","runtimeStatus":"` + string(rs) + `"}`))
			}))
			defer srv.Close()

			c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			res, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, false, nil, nil)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if res.RuntimeStatus != tc.wantEnd {
				t.Errorf("end runtime status = %q, want %q", res.RuntimeStatus, tc.wantEnd)
			}
		})
	}
}

// TestPollBuildDockerWaitsForRollout covers the update case HOS-669: the first
// polls still show the previous pod's imagePullBackoff. With rolloutAfter set,
// that status must be ignored until lastDeployedAt advances, then the new
// rollout's outcome decides.
func TestPollBuildDockerWaitsForRollout(t *testing.T) {
	prev := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	statuses := []struct {
		runtime  string
		deployed string
	}{
		{"imagePullBackoff", "2026-10-02T12:00:00Z"}, // previous rollout, still showing
		{"imagePullBackoff", "2026-10-02T12:00:00Z"},
		{"pending", "2026-10-02T12:00:20Z"}, // new ReplicaSet observed
		{"running", "2026-10-02T12:00:20Z"},
	}
	var idx int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := atomic.AddInt32(&idx, 1) - 1
		if int(i) >= len(statuses) {
			i = int32(len(statuses) - 1)
		}
		s := statuses[i]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"buildStatus":"","runtimeStatus":"` + s.runtime + `","lastDeployedAt":"` + s.deployed + `"}`))
	}))
	defer srv.Close()

	c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	res, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, false, &Baseline{LastDeployedAt: &prev}, nil)
	if err != nil {
		t.Fatalf("err = %v, want nil (the previous rollout's failure must be ignored)", err)
	}
	if res.RuntimeStatus != api.AppStatusRuntimeStatusRunning {
		t.Errorf("end runtime status = %q, want running", res.RuntimeStatus)
	}
}

// statusServer serves the given app statuses in order (repeating the last) and
// the given events.
func statusServer(t *testing.T, statuses []string, events string) *api.ClientWithResponses {
	t.Helper()
	var idx int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		if strings.HasSuffix(r.URL.Path, "/events") {
			_, _ = w.Write([]byte(events))
			return
		}
		i := atomic.AddInt32(&idx, 1) - 1
		if int(i) >= len(statuses) {
			i = int32(len(statuses) - 1)
		}
		_, _ = w.Write([]byte(statuses[i]))
	}))
	t.Cleanup(srv.Close)
	c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestPollBuildGitUpdate covers HOS-694: right after a rebuild request the
// status still shows the previous build and rollout. The poll must not end on
// them, and must wait for the new rollout after the new build.
func TestPollBuildGitUpdate(t *testing.T) {
	built := time.Date(2026, 10, 10, 15, 0, 0, 0, time.UTC)
	deployed := built
	const old = `"lastBuiltAt":"2026-10-10T15:00:00Z","lastDeployedAt":"2026-10-10T15:00:00Z"`
	const fresh = `"lastBuiltAt":"2026-10-10T15:02:00Z","lastDeployedAt":"2026-10-10T15:02:00Z"`

	t.Run("stale success is ignored", func(t *testing.T) {
		c := statusServer(t, []string{
			`{"buildStatus":"succeeded","runtimeStatus":"running",` + old + `}`,
			`{"buildStatus":"running","runtimeStatus":"running",` + old + `}`,
			`{"buildStatus":"succeeded","runtimeStatus":"running","lastBuiltAt":"2026-10-10T15:02:00Z","lastDeployedAt":"2026-10-10T15:00:00Z"}`,
			`{"buildStatus":"succeeded","runtimeStatus":"pending",` + fresh + `}`,
			`{"buildStatus":"succeeded","runtimeStatus":"running",` + fresh + `}`,
		}, `[]`)
		var ticks []string
		res, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, true,
			&Baseline{BuildStatus: "succeeded", LastBuiltAt: &built, LastDeployedAt: &deployed},
			func(st *api.AppStatus) {
				b, r := "-", "-"
				if st.BuildStatus != nil {
					b = string(*st.BuildStatus)
				}
				if st.RuntimeStatus != nil {
					r = string(*st.RuntimeStatus)
				}
				ticks = append(ticks, b+"/"+r)
			})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if !res.Status.LastDeployedAt.After(deployed) {
			t.Errorf("ended on the old rollout: %v", res.Status.LastDeployedAt)
		}
		want := []string{"-/-", "running/-", "succeeded/-", "succeeded/pending", "succeeded/running"}
		if strings.Join(ticks, " ") != strings.Join(want, " ") {
			t.Errorf("ticks = %v, want %v", ticks, want)
		}
	})

	t.Run("stale failure is ignored", func(t *testing.T) {
		c := statusServer(t, []string{
			`{"buildStatus":"failed","runtimeStatus":"running",` + old + `}`,
			`{"buildStatus":"running","runtimeStatus":"running",` + old + `}`,
			`{"buildStatus":"succeeded","runtimeStatus":"running",` + fresh + `}`,
		}, `[{"reason":"BuildFailed","message":"Build failed","timestamp":"2026-10-10T14:00:00Z","project":"p","source":"infra"}]`)
		b, err := NewBaseline(context.Background(), c, "proj", "app")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, true, b, nil); err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
	})

	t.Run("failing again is caught by the new event", func(t *testing.T) {
		var calls int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(200)
			if strings.HasSuffix(r.URL.Path, "/events") {
				ev := `{"reason":"BuildFailed","message":"Build failed","timestamp":"2026-10-10T14:00:00Z","project":"p","source":"infra"}`
				if atomic.AddInt32(&calls, 1) > 2 {
					ev += `,{"reason":"BuildFailed","message":"Build failed: branch \"x\" not found","timestamp":"2026-10-10T15:01:00Z","project":"p","source":"infra"}`
				}
				_, _ = w.Write([]byte("[" + ev + "]"))
				return
			}
			_, _ = w.Write([]byte(`{"buildStatus":"failed","runtimeStatus":"running",` + old + `}`))
		}))
		defer srv.Close()
		c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		b, err := NewBaseline(context.Background(), c, "proj", "app")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PollBuild(context.Background(), c, "proj", "app", time.Millisecond, true, b, nil); !errors.Is(err, ErrBuildFailed) {
			t.Fatalf("err = %v, want ErrBuildFailed", err)
		}
	})
}

func TestPollBuildCancels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"buildStatus":"running"}`))
	}))
	defer srv.Close()

	c, err := New(config.Resolved{Token: "t", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := PollBuild(ctx, c, "proj", "app", 5*time.Millisecond, true, nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
}
