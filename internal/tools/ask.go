package tools

import (
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// goAhead is the input request id of the person's confirmation.
const goAhead = "go_ahead"

// askFirst puts a requester-emailing reply or a soft delete in front of the
// person, through elicitation, before it is sent. It returns the
// input-required result to send back, nil to go on, or an error when they
// said no. A client without elicitation gets the previous behaviour: reason
// and confirm alone. The SDK carries the round trip on both protocol
// versions (MRTR on 2026-07-28, a server-sent elicitation before it).
func (d Deps) askFirst(req *mcp.CallToolRequest, tool string, v View, in Input) (*mcp.CallToolResult, error) {
	if v.Capability != "ticket-replies" && v.Capability != "soft-delete" {
		return nil, nil
	}
	if req != nil && req.Params != nil {
		if r, ok := req.Params.InputResponses[goAhead].(*mcp.ElicitResult); ok {
			if r.Action == "accept" {
				return nil, nil
			}
			return nil, fmt.Errorf("not sent: the user answered %q to %s %s", r.Action, tool, v.Action)
		}
	}
	if req == nil || req.Session == nil {
		return nil, nil
	}
	if caps := req.ClientCapabilities(); caps == nil || caps.Elicitation == nil {
		return nil, nil
	}
	// Refusals that need no API call come first, so nobody approves a write
	// that is then refused.
	if !d.Config.Allow[v.Capability] || strings.TrimSpace(in.Reason) == "" {
		return nil, nil
	}
	what := "Send this, which emails the requester"
	if v.Capability == "soft-delete" {
		what = "Delete this (reversible: restore or reactivate)"
	}
	msg := fmt.Sprintf("%s? %s %s on id %v. Reason: %s", what, tool, v.Action, in.ID, strings.TrimSpace(in.Reason))
	return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{goAhead: &mcp.ElicitParams{
		Message:         msg,
		RequestedSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{}},
	}}}, nil
}
