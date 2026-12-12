package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

// mgmt calls one management route of a running proxy and prints the body as the proxy sends it.
func (t *tool) mgmt(ctx context.Context, args []string) int {
	if len(args) < 3 || len(args) > 4 || !validName(args[0]) {
		return t.usageError("mgmt takes <proxy> <METHOD> <path> [JSON body]")
	}
	name, method, path := args[0], strings.ToUpper(args[1]), args[2]
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return t.usageError("unknown method " + args[1])
	}
	// The path check comes first: nothing is read from the Keychain for a route that is not management.
	if !strings.HasPrefix(path, "/v8/management/") && !strings.HasPrefix(path, "/v0/management/") {
		return t.usageError("path must start with /v8/management/ or /v0/management/")
	}
	body := ""
	if len(args) == 4 {
		body = args[3]
	}
	p, reason := t.loadProxy(name)
	if reason != "" {
		_, _ = fmt.Fprintf(t.errw, "fail: %s %s\n", name, reason)
		return 1
	}
	key, err := t.keyring(ctx, "cliproxy-"+name, "management-key")
	if err != nil {
		_, _ = fmt.Fprintf(t.errw, "fail: %s management key: %v\n", name, err)
		return 1
	}
	r, err := t.call(ctx, method, p.port, path, auth{key: key}, body)
	if err != nil {
		_, _ = fmt.Fprintf(t.errw, "fail: %s %s %s: %v\n", name, method, path, err)
		return 1
	}
	_, _ = t.out.Write(r.body)
	if len(r.body) > 0 && r.body[len(r.body)-1] != '\n' {
		_, _ = fmt.Fprintln(t.out)
	}
	if r.truncated {
		_, _ = fmt.Fprintf(t.errw, "mgmt: body truncated at %d MiB\n", maxBody>>20)
		return 1
	}
	if r.status/100 != 2 {
		_, _ = fmt.Fprintf(t.errw, "fail: %s %s %s: status %d\n", name, method, path, r.status)
		return 1
	}
	return 0
}
