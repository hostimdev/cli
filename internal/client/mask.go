package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"

	"github.com/hostimdev/cli/api"
)

// Masked replaces env var values in output, so secrets do not land in a
// terminal scrollback or an agent's context by default (HOS-774).
const Masked = "********"

// MaskEnv replaces every non-empty value in vars with Masked, in place.
// Empty values stay empty, so "not set" is still visible.
func MaskEnv(vars []api.EnvVar) {
	for i := range vars {
		if vars[i].Value != "" {
			vars[i].Value = Masked
		}
	}
}

// MaskAppEnv masks the env var values of every app in apps, in place.
func MaskAppEnv(apps ...*api.App) {
	for _, a := range apps {
		if a != nil && a.EnvVars != nil {
			MaskEnv(*a.EnvVars)
		}
	}
}

// maskedVarRe matches an env var whose value is the Masked placeholder, as
// encoding/json writes api.EnvVar (name before value).
var maskedVarRe = regexp.MustCompile(`"name":"([^"]*)","value":"\*{8}"`)

// refuseMasked is a request editor that stops any request that would write the
// Masked placeholder as an env var value. An agent that copies values out of
// `apps get -o json` would otherwise overwrite real secrets with asterisks.
// Every write path (env set/push, deploy, templates, MCP) goes through it.
func refuseMasked(_ context.Context, req *http.Request) error {
	if req.GetBody == nil || req.Header.Get("Content-Type") != "application/json" {
		return nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return nil
	}
	if m := maskedVarRe.FindSubmatch(b); m != nil {
		return fmt.Errorf("env var %s has the value %s, which is the mask CLI output shows, not the real value; read the real values with `hostim env get --show-values`", m[1], Masked)
	}
	return nil
}
