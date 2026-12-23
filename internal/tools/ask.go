package tools

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// goAhead is the input request id of the person's confirmation.
const goAhead = "go_ahead"

// askTTL is how long an answer stays valid.
const askTTL = 10 * time.Minute

// askKey signs request states; it lives as long as the process, so a
// restart only means asking again.
var askKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}()

// spent holds request states already answered, until they expire, so one
// answer authorizes one call.
var spent = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// askFirst puts a requester-emailing reply or a soft delete in front of the
// person, through elicitation, before it is sent. It returns the
// input-required result to send back, nil to go on, or an error when they
// said no or the answer does not belong to this call. A client without
// elicitation gets the previous behaviour: reason and confirm alone. The SDK
// carries the round trip on both protocol versions (MRTR on 2026-07-28, a
// server-sent elicitation before it).
//
// The answer is bound to the call: the request state is an HMAC over the
// tool name and the call's canonical arguments (action, id, body, params,
// reason, ...), a nonce and a time, so a retry with any other arguments, a
// replay or an answer without the state is refused.
func (d Deps) askFirst(req *mcp.CallToolRequest, tool string, v View, in Input) (*mcp.CallToolResult, error) {
	if v.Capability != "ticket-replies" && v.Capability != "soft-delete" {
		return nil, nil
	}
	if req == nil || req.Params == nil {
		return nil, nil
	}
	if r, ok := req.Params.InputResponses[goAhead].(*mcp.ElicitResult); ok {
		if err := verifyState(req, time.Now()); err != nil {
			return nil, err
		}
		if r.Action == "accept" {
			if r.Content["batch"] == true {
				grantBatch(req, time.Now())
			}
			return nil, nil
		}
		return nil, fmt.Errorf("not sent: the user answered %q to %s %s", r.Action, tool, v.Action)
	}
	if req.Session == nil {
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
	if batched(req, time.Now()) {
		return nil, nil
	}
	state, err := newState(req, time.Now())
	if err != nil {
		return nil, err
	}
	what := "Send this, which emails the requester"
	if v.Capability == "soft-delete" {
		what = "Delete this (reversible: restore or reactivate)"
	}
	msg := fmt.Sprintf("%s? %s %s on id %v. Reason: %s", what, tool, v.Action, in.ID, strings.TrimSpace(in.Reason))
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{goAhead: &mcp.ElicitParams{
			Message: msg,
			RequestedSchema: &jsonschema.Schema{Type: "object", Properties: map[string]*jsonschema.Schema{
				"batch": {Type: "boolean", Default: json.RawMessage("false"), Title: "Apply to the rest of this batch",
					Description: "For 10 minutes, the same action, reason and settings on other records run without asking"},
			}},
		}},
		RequestState: state,
	}, nil
}

// callDigest is the tool name plus the arguments re-encoded with sorted keys,
// so the same call hashes the same however the client ordered its JSON.
func callDigest(req *mcp.CallToolRequest) (string, error) {
	var args any
	if len(req.Params.Arguments) > 0 {
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return "", err
		}
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return req.Params.Name + "\x00" + string(b), nil
}

// batches holds the calls approved "for the rest of this batch", keyed by
// tool and arguments without the target (id, confirm), until they expire.
var batches = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

func batchKey(req *mcp.CallToolRequest) (string, bool) {
	var args map[string]any
	if json.Unmarshal(req.Params.Arguments, &args) != nil {
		return "", false
	}
	delete(args, "id")
	delete(args, "confirm")
	b, err := json.Marshal(args)
	return req.Params.Name + "\x00" + string(b), err == nil
}

func grantBatch(req *mcp.CallToolRequest, now time.Time) {
	if k, ok := batchKey(req); ok {
		batches.Lock()
		batches.m[k] = now.Add(askTTL)
		batches.Unlock()
	}
}

func batched(req *mcp.CallToolRequest, now time.Time) bool {
	k, ok := batchKey(req)
	batches.Lock()
	defer batches.Unlock()
	return ok && now.Before(batches.m[k])
}

func sign(nonce, at, digest string) string {
	m := hmac.New(sha256.New, askKey)
	m.Write([]byte(nonce + "\x00" + at + "\x00" + digest))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// newState is nonce.unixtime.mac for this call.
func newState(req *mcp.CallToolRequest, now time.Time) (string, error) {
	digest, err := callDigest(req)
	if err != nil {
		return "", err
	}
	n := make([]byte, 16)
	if _, err := rand.Read(n); err != nil {
		return "", err
	}
	nonce, at := base64.RawURLEncoding.EncodeToString(n), strconv.FormatInt(now.Unix(), 10)
	return nonce + "." + at + "." + sign(nonce, at, digest), nil
}

var errUnbound = errors.New("not sent: the confirmation does not match this call (changed arguments, replayed, expired or missing); call again to be asked")

// verifyState checks the echoed state belongs to this exact call, is fresh
// and unused, and spends it.
func verifyState(req *mcp.CallToolRequest, now time.Time) error {
	parts := strings.Split(req.Params.RequestState, ".")
	if len(parts) != 3 {
		return errUnbound
	}
	digest, err := callDigest(req)
	if err != nil {
		return errUnbound
	}
	if !hmac.Equal([]byte(parts[2]), []byte(sign(parts[0], parts[1], digest))) {
		return errUnbound
	}
	at, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Sub(time.Unix(at, 0)) > askTTL {
		return errUnbound
	}
	spent.Lock()
	defer spent.Unlock()
	for k, exp := range spent.m {
		if now.After(exp) {
			delete(spent.m, k)
		}
	}
	if _, used := spent.m[parts[0]]; used {
		return errUnbound
	}
	spent.m[parts[0]] = time.Unix(at, 0).Add(askTTL)
	return nil
}
