package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hostimdev/cli/api"
	"github.com/hostimdev/cli/internal/config"
)

func TestMaskedValueIsNeverSent(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"message":"ok"}`))
	}))
	defer srv.Close()
	cl, err := New(config.Resolved{Token: "hst_test", APIURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}

	_, err = cl.SetAppEnvWithResponse(context.Background(), "hpr-1", "web",
		[]api.EnvVar{{Name: "A", Value: "real"}, {Name: "DB_PASSWORD", Value: Masked}})
	if err == nil || !strings.Contains(err.Error(), "DB_PASSWORD") {
		t.Fatalf("masked value: err = %v, want a refusal naming DB_PASSWORD", err)
	}
	if calls != 0 {
		t.Fatalf("masked value reached the API")
	}

	if _, err := cl.SetAppEnvWithResponse(context.Background(), "hpr-1", "web",
		[]api.EnvVar{{Name: "DB_PASSWORD", Value: "s3cr3t"}}); err != nil {
		t.Fatalf("real value: %v", err)
	}
	if calls != 1 {
		t.Fatalf("real value was not sent")
	}
}
