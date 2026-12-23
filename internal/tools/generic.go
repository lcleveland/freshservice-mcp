package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// APIInput is freshservice_api's input.
type APIInput struct {
	Method    string         `json:"method" jsonschema:"GET, POST, PUT or PATCH"`
	Path      string         `json:"path" jsonschema:"an /api/v2/ path, e.g. /api/v2/tickets/42/activities; query params go in params"`
	Params    map[string]any `json:"params,omitempty" jsonschema:"query params"`
	Body      any            `json:"body,omitempty" jsonschema:"JSON body for writes"`
	Workspace any            `json:"workspace,omitempty" jsonschema:"creates of workspace-scoped records: the workspace id or name, unless body has workspace_id"`
	Reason    string         `json:"reason,omitempty" jsonschema:"required for writes: why, recorded in the audit log"`
	Confirm   string         `json:"confirm,omitempty" jsonschema:"writes that need it: the record's subject or name, exactly"`
}

// registerGeneric adds the escape hatch for anything the curated tools miss:
// freshservice_api for GET, freshservice_api_write for POST, PUT and PATCH.
// It cannot get round the capability gates: a write must match a write view
// (method + path template) whose capability is on, and then runs through the
// same write path, so reason, confirm and audit apply. Unknown write routes
// and deletes are refused. It returns how many tools it added.
func registerGeneric(s *mcp.Server, d Deps, write bool) (int, error) {
	schema, err := jsonschema.For[APIInput](nil)
	if err != nil {
		return 0, err
	}
	name, title, methods := "freshservice_api", "Freshservice API", []any{"GET"}
	desc := "Call any documented Freshservice API v2 read (GET) route the curated freshservice_* tools do not cover. Prefer the curated tools: they page, trim and resolve workspaces for you."
	on := d.Config.Enabled()
	if write {
		if len(on) == 0 {
			return 0, nil
		}
		name, title, methods = "freshservice_api_write", "Freshservice API (writes)", []any{"POST", "PUT", "PATCH"}
		schema.Properties["method"].Description = "POST, PUT or PATCH"
		schema.Properties["workspace"].Types = []string{"integer", "string"}
		desc = "Call a documented Freshservice API v2 write route the curated freshservice_*_write tools do not cover. Prefer the curated tools.\n\n" +
			"Allowed only on documented write routes whose capability is enabled (" + strings.Join(on, ", ") + "); needs reason; never retried. DELETE is refused here."
	} else {
		schema.Properties["method"].Description = "GET"
		for _, f := range []string{"body", "reason", "confirm", "workspace"} {
			delete(schema.Properties, f)
		}
	}
	schema.Properties["method"].Enum = methods
	mcp.AddTool(s, &mcp.Tool{
		Name:        name,
		Title:       title,
		Description: desc,
		InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: !write, DestructiveHint: new(false), OpenWorldHint: new(true)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in APIInput) (*mcp.CallToolResult, any, error) {
		if m := strings.ToUpper(strings.TrimSpace(in.Method)); (m == http.MethodGet) == write {
			return nil, nil, fmt.Errorf("%s does not take %s; use %s", name, m, map[bool]string{true: "freshservice_api", false: "freshservice_api_write"}[write])
		}
		return d.generic(ctx, req, in)
	})
	return 1, nil
}

func (d Deps) generic(ctx context.Context, req *mcp.CallToolRequest, in APIInput) (*mcp.CallToolResult, any, error) {
	out, ask, err := d.genericCall(ctx, req, in)
	return ask, out, err
}

func (d Deps) genericCall(ctx context.Context, req *mcp.CallToolRequest, in APIInput) (any, *mcp.CallToolResult, error) {
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	path := strings.TrimRight(strings.TrimSpace(in.Path), "/")
	if !strings.HasPrefix(path, "/api/v2/") || strings.Contains(path, "..") || strings.ContainsAny(path, "?#") {
		return nil, nil, errors.New("path must be an /api/v2/ path without a query string (put query params in params)")
	}
	q, err := toValues(in.Params)
	if err != nil {
		return nil, nil, err
	}
	if method == http.MethodGet {
		routes := d.routes()
		i := slices.IndexFunc(routes, func(v View) bool { return v.method() == "GET" && matches(v.Path, path) })
		if i < 0 {
			return nil, nil, fmt.Errorf("GET %s is not a documented read route", path)
		}
		resp, err := d.Client.Do(ctx, method, path, q, nil)
		if err != nil {
			return nil, nil, err
		}
		if routes[i].Binary {
			return file(resp), nil, nil
		}
		out, err := resp.Decode()
		if err != nil {
			return nil, nil, err
		}
		return capBytes(unwrap(out)), nil, nil
	}
	if method == http.MethodDelete {
		return nil, nil, errors.New("DELETE is refused by freshservice_api_write; ticket trash and user deactivation are actions on the curated tools, under the soft-delete capability")
	}
	for _, v := range d.routes() {
		if !v.write() || v.method() != method || !matches(v.Path, path) || !fixedParams(v, q) {
			continue
		}
		if !d.Config.Allow[v.Capability] {
			return nil, nil, fmt.Errorf("%s %s needs the %s capability, which is disabled by the operator", method, path, v.Capability)
		}
		in2 := Input{Body: in.Body, Reason: in.Reason, Confirm: in.Confirm, Workspace: in.Workspace, ID: path}
		if ask, err := d.askFirst(req, "freshservice_api_write", v, in2); ask != nil || err != nil {
			return nil, ask, err
		}
		in2.ID = nil
		out, err := d.writeAt(ctx, "freshservice_api_write", v, in2, path, q, matchVars(v.Path, path))
		return out, nil, err
	}
	return nil, nil, fmt.Errorf("%s %s is not a documented write route this server allows; it may be admin-only or a delete", method, path)
}

// routes is every view with its asset path expanded both ways, so the raw
// tool and the curated tools share one table and cannot drift apart.
func (d Deps) routes() []View {
	var vs []View
	for _, t := range Tools() {
		for _, v := range t.Views {
			if strings.HasPrefix(v.Path, "{assets}") {
				for _, base := range []string{"/api/v2/assets", "/api/v2/itam/assets"} {
					w := v
					w.Path = base + strings.TrimPrefix(v.Path, "{assets}")
					vs = append(vs, w)
				}
				continue
			}
			vs = append(vs, v)
		}
	}
	// Contract approve/reject share PUT /contracts/{id} with update: most
	// specific (fixed params) first.
	slices.SortStableFunc(vs, func(a, b View) int { return len(b.Defaults) - len(a.Defaults) })
	return vs
}

// matches compares a template (/api/v2/tickets/{id}/notes) with a concrete
// path segment by segment; {x} matches any one segment.
func matches(pattern, path string) bool {
	ps, xs := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(ps) != len(xs) {
		return false
	}
	for i := range ps {
		if !(strings.HasPrefix(ps[i], "{") || ps[i] == xs[i]) {
			return false
		}
	}
	return true
}

// fixedParams: a view with fixed params (contract approve and reject share
// PUT /contracts/{id} with update) matches only when the call sends them.
func fixedParams(v View, q url.Values) bool {
	for k, x := range v.Defaults {
		if q.Get(k) != x {
			return false
		}
	}
	return true
}

func matchVars(pattern, path string) map[string]string {
	vars := map[string]string{}
	ps, xs := strings.Split(pattern, "/"), strings.Split(path, "/")
	for i := range ps {
		if strings.HasPrefix(ps[i], "{") {
			vars[strings.Trim(ps[i], "{}")] = xs[i]
		}
	}
	return vars
}
