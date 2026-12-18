package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Input is shared by every first-class tool.
type Input struct {
	Action    string         `json:"action" jsonschema:"what to do"`
	ID        any            `json:"id,omitempty" jsonschema:"the object id the action needs"`
	Query     string         `json:"query,omitempty" jsonschema:"filter actions: a Freshservice query, e.g. status:2 AND priority:>3 AND created_at:>'2026-01-01'. Strings in single quotes; AND/OR with parentheses; :> and :< mean >= and <="`
	Params    map[string]any `json:"params,omitempty" jsonschema:"extra query params (and path values the action names), e.g. {\"updated_since\": \"2026-01-01T00:00:00Z\"}"`
	Fields    string         `json:"fields,omitempty" jsonschema:"comma-separated top-level fields to return instead of the default brief set"`
	Cursor    string         `json:"cursor,omitempty" jsonschema:"next_cursor from the previous call of the same action, to get the next page"`
	Limit     int            `json:"limit,omitempty" jsonschema:"list actions: max items"`
	Workspace any            `json:"workspace,omitempty" jsonschema:"workspace id, name (e.g. \"HR\") or \"all\"; default: the server's default workspace"`
	By        string         `json:"by,omitempty" jsonschema:"group_by and backlog: the field to group on, e.g. status, priority, group_id, agent_id, type"`
	Values    []any          `json:"values,omitempty" jsonschema:"group_by: the values to count, instead of every choice of the field"`
	From      string         `json:"from,omitempty" jsonschema:"trend: first day, YYYY-MM-DD"`
	To        string         `json:"to,omitempty" jsonschema:"trend: last day, YYYY-MM-DD"`
	Interval  string         `json:"interval,omitempty" jsonschema:"trend: day (default) or week"`
	Body      any            `json:"body,omitempty" jsonschema:"JSON body for actions that take one, in Freshservice's field names"`
	Reason    string         `json:"reason,omitempty" jsonschema:"required for writes: why, recorded in the audit log"`
	Confirm   string         `json:"confirm,omitempty" jsonschema:"actions that need it: the record's subject or name, exactly, to prove it is the one you mean"`
}

// views filters a tool's actions to those the operator enabled.
func (d Deps) views(t Tool) []View {
	var vs []View
	for _, v := range t.Views {
		if v.write() && !d.Config.Allow[v.Capability] {
			continue
		}
		vs = append(vs, v)
	}
	return vs
}

// registerTool enforces the capability flags three times: the action enum
// omits disabled actions, the description never mentions them, and the
// handler refuses them. Only the last is load-bearing; the first two stop the
// model trying.
func registerTool(s *mcp.Server, d Deps, t Tool) error {
	views := d.views(t)
	if len(views) == 0 {
		return nil
	}
	schema, err := jsonschema.For[Input](nil)
	if err != nil {
		return err
	}
	schema.Properties["id"].Types = []string{"integer", "string"}
	actions := make([]any, len(views))
	for i, v := range views {
		actions[i] = v.Action
	}
	schema.Properties["action"].Enum = actions
	schema.Required = []string{"action"}
	schema.Properties["limit"].Description = fmt.Sprintf("list actions: max items (default %d, max %d)", min(defaultLimit, d.Config.MaxRecords), d.Config.MaxRecords)
	if !slices.ContainsFunc(views, func(v View) bool { return v.Filter != "" }) {
		delete(schema.Properties, "query")
	}
	for field, summaries := range map[string][]string{"by": {"group_by", "backlog"}, "values": {"group_by"}, "from": {"trend"}, "to": {"trend"}, "interval": {"trend"}} {
		if !slices.ContainsFunc(views, func(v View) bool { return slices.Contains(summaries, v.Summary) }) {
			delete(schema.Properties, field)
		}
	}
	writes := slices.ContainsFunc(views, View.write)
	if !writes {
		delete(schema.Properties, "reason")
	}
	if !slices.ContainsFunc(views, func(v View) bool { return v.Body }) {
		delete(schema.Properties, "body")
	}
	if !slices.ContainsFunc(views, func(v View) bool { return v.Confirm != "" }) {
		delete(schema.Properties, "confirm")
	}
	if !slices.ContainsFunc(views, func(v View) bool { return v.WS != WSNone }) {
		delete(schema.Properties, "workspace")
	} else {
		schema.Properties["workspace"].Types = []string{"integer", "string"}
	}

	mcp.AddTool(s, &mcp.Tool{
		Name:        t.Name,
		Title:       t.Title,
		Description: t.Description + help(views),
		InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    !writes,
			DestructiveHint: new(slices.ContainsFunc(views, func(v View) bool { return v.Destructive })),
			OpenWorldHint:   new(true),
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, in Input) (*mcp.CallToolResult, any, error) {
		i := slices.IndexFunc(views, func(v View) bool { return v.Action == in.Action })
		if i < 0 {
			return nil, nil, fmt.Errorf("action %q is not available on %s (available: %s)", in.Action, t.Name, strings.Join(names(views), ", "))
		}
		if views[i].write() {
			if ask, err := d.askFirst(req, t.Name, views[i], in); ask != nil || err != nil {
				return ask, nil, err
			}
			out, err := d.write(ctx, t.Name, views[i], in)
			return nil, out, err
		}
		if views[i].Summary != "" {
			out, err := d.summary(ctx, t.Name, views[i], in)
			return nil, out, err
		}
		out, err := d.read(ctx, t.Name, views[i], in)
		return nil, out, err
	})
	return nil
}

func help(views []View) string {
	var b strings.Builder
	b.WriteString("\n\nActions:")
	for _, v := range views {
		b.WriteString("\n- " + v.Action + ": " + v.Help)
	}
	b.WriteString("\n\nLists return brief items plus custom_fields (pass fields for others) and next_cursor when there is more; pass it back as cursor.")
	if slices.ContainsFunc(views, View.write) {
		b.WriteString(" Writes require reason (audit-logged) and are never retried automatically. Creating a workspace-scoped record requires workspace.")
	}
	return b.String()
}

func names(vs []View) []string {
	s := make([]string, len(vs))
	for i, v := range vs {
		s[i] = v.Action
	}
	return s
}
