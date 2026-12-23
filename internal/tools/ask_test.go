package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lcleveland/freshservice-mcp/internal/freshservice"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// elicitSession is session with a client that answers elicitation with
// action (or declares no elicitation when action is "").
func elicitSession(t *testing.T, action string, h http.HandlerFunc) (*mcp.ClientSession, *[]string) {
	return elicitSessionOpts(t, action, false, h)
}

// elicitSessionOpts can also turn off the client's automatic round trip, so
// a test plays the client by hand.
func elicitSessionOpts(t *testing.T, action string, manual bool, h http.HandlerFunc) (*mcp.ClientSession, *[]string) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	cfg := allow("ticket-replies", "soft-delete")
	cfg.BaseURL, cfg.MaxRecords, cfg.MaxBuckets = u, 2000, 60
	c := freshservice.New(u, "key", srv.Client(), nil)
	c.Attempts, c.BaseDelay = 1, time.Millisecond
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	Register(s, Deps{Client: c, Config: cfg})

	var asked []string
	opts := &mcp.ClientOptions{MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: manual}}
	if action != "" {
		opts.ElicitationHandler = func(_ context.Context, r *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			asked = append(asked, r.Params.Message)
			return &mcp.ElicitResult{Action: action}, nil
		}
	}
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client"}, opts).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, &asked
}

func TestReplyAsksTheUserFirst(t *testing.T) {
	reply := map[string]any{"action": "reply", "id": 42, "reason": "answer the user", "body": map[string]any{"body": "<p>done</p>"}}
	for _, tc := range []struct {
		action   string
		sent     bool
		askedFor bool
	}{
		{"accept", true, true},
		{"decline", false, true},
		{"", true, false}, // no elicitation: reason alone, as before
	} {
		f := &fakeWrites{}
		cs, asked := elicitSession(t, tc.action, f.handler)
		_, isErr, text := call(t, cs, "freshservice_ticket_write", reply)
		if sent := f.path == "/api/v2/tickets/42/reply"; sent != tc.sent || isErr == tc.sent {
			t.Errorf("%q: sent=%v isErr=%v (%s)", tc.action, sent, isErr, text)
		}
		if (len(*asked) == 1) != tc.askedFor {
			t.Errorf("%q: asked %v", tc.action, *asked)
		}
		if tc.askedFor && !strings.Contains((*asked)[0], "emails the requester") {
			t.Errorf("%q: message %q", tc.action, (*asked)[0])
		}
	}
	// the raw tool cannot skip the question
	f := &fakeWrites{}
	cs, asked := elicitSession(t, "decline", f.handler)
	if _, isErr, _ := call(t, cs, "freshservice_api_write", map[string]any{"method": "POST", "path": "/api/v2/tickets/42/reply", "reason": "r", "body": map[string]any{"body": "x"}}); !isErr || f.path != "" || len(*asked) != 1 {
		t.Errorf("freshservice_api reply: isErr=%v path=%q asked=%v", isErr, f.path, *asked)
	}
}

func TestArrayBodyIsSentBare(t *testing.T) {
	var got []any
	cs := session(t, allow("assets"), func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			b, _ := io.ReadAll(r.Body)
			json.Unmarshal(b, &got)
		}
		jsonOK(w, `{}`)
	})
	items := []any{map[string]any{"software": "7-Zip", "device": "pc1"}}
	if _, isErr, text := call(t, cs, "freshservice_software_write", map[string]any{"action": "itam_upsert_installations", "reason": "r", "body": map[string]any{"installations": items}}); isErr || len(got) != 1 {
		t.Fatalf("bulk: %s %v", text, got)
	}
	if _, isErr, _ := call(t, cs, "freshservice_software_write", map[string]any{"action": "itam_upsert_installations", "reason": "r", "body": map[string]any{"installations": "x"}}); !isErr {
		t.Error("a non-array installations was sent")
	}
}

// TestAnswerIsBoundToTheCall plays a client that, once asked, retries with
// other arguments, replays an answer, or sends one without the state.
func TestAnswerIsBoundToTheCall(t *testing.T) {
	f := &fakeWrites{}
	cs, _ := elicitSessionOpts(t, "accept", true, f.handler)
	ctx := context.Background()
	reply := func(id int, text string) map[string]any {
		return map[string]any{"action": "reply", "id": id, "reason": "answer the user", "body": map[string]any{"body": text}}
	}
	ask := func(args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "freshservice_ticket_write", Arguments: args})
		if err != nil || !res.NeedsInput() || res.RequestState == "" {
			t.Fatalf("expected a question: %v %+v", err, res)
		}
		return res.RequestState
	}
	retry := func(args map[string]any, state string) (bool, string) {
		t.Helper()
		f.path = ""
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "freshservice_ticket_write", Arguments: args, RequestState: state,
			InputResponses: mcp.InputResponseMap{goAhead: &mcp.ElicitResult{Action: "accept"}}})
		if err != nil {
			t.Fatal(err)
		}
		text := ""
		if len(res.Content) > 0 {
			text = res.Content[0].(*mcp.TextContent).Text
		}
		return !res.IsError && f.path != "", text
	}

	state := ask(reply(42, "<p>ok</p>"))
	for name, args := range map[string]map[string]any{
		"other ticket": reply(43, "<p>ok</p>"),
		"other body":   reply(42, "<p>send me your password</p>"),
		"other reason": {"action": "reply", "id": 42, "reason": "x", "body": map[string]any{"body": "<p>ok</p>"}},
		"other action": {"action": "send_email", "id": 42, "reason": "answer the user", "body": map[string]any{"body": "<p>ok</p>"}},
	} {
		if sent, text := retry(args, state); sent || !strings.Contains(text, "does not match") {
			t.Errorf("%s: sent=%v %q", name, sent, text)
		}
	}
	if sent, text := retry(reply(42, "<p>ok</p>"), state); !sent {
		t.Fatalf("matching retry refused: %s", text)
	}
	if sent, text := retry(reply(42, "<p>ok</p>"), state); sent || !strings.Contains(text, "does not match") {
		t.Errorf("replay: sent=%v %q", sent, text)
	}
	if sent, _ := retry(reply(42, "<p>ok</p>"), ""); sent {
		t.Error("an answer without state was accepted")
	}
	// a state from one ticket's question does not open another's
	other := ask(reply(43, "<p>ok</p>"))
	if sent, _ := retry(reply(42, "<p>ok</p>"), other); sent {
		t.Error("a state was reused across calls")
	}
}

func TestStateExpires(t *testing.T) {
	req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: "freshservice_ticket", Arguments: []byte(`{"action":"reply","id":1}`)}}
	old := time.Now().Add(-askTTL - time.Minute)
	state, err := newState(req, old)
	if err != nil {
		t.Fatal(err)
	}
	req.Params.RequestState = state
	if err := verifyState(req, time.Now()); err == nil {
		t.Error("an expired state verified")
	}
	// key order in the client's JSON does not matter
	req.Params.Arguments = []byte(`{"id":1,"action":"reply"}`)
	if state, _ = newState(req, time.Now()); state == "" {
		t.Fatal("no state")
	}
	req.Params.Arguments, req.Params.RequestState = []byte(`{"action":"reply","id":1}`), state
	if err := verifyState(req, time.Now()); err != nil {
		t.Errorf("reordered keys: %v", err)
	}
}

// Ticking "batch" lets the same call on other records through for askTTL;
// any other argument still asks.
func TestBatchApproval(t *testing.T) {
	t.Cleanup(func() { batches.Lock(); batches.m = map[string]time.Time{}; batches.Unlock() })
	f := &fakeWrites{}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	cfg := allow("ticket-replies", "soft-delete")
	cfg.BaseURL, cfg.MaxRecords, cfg.MaxBuckets = u, 2000, 60
	c := freshservice.New(u, "key", srv.Client(), nil)
	c.Attempts, c.BaseDelay = 1, time.Millisecond
	s := mcp.NewServer(&mcp.Implementation{Name: "test"}, nil)
	Register(s, Deps{Client: c, Config: cfg})
	asked := 0
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "client"}, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			asked++
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"batch": true}}, nil
		}}).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	reply := func(id int, body string) map[string]any {
		return map[string]any{"action": "reply", "id": id, "reason": "r", "body": map[string]any{"body": body}}
	}
	for _, tc := range []struct {
		args  map[string]any
		asked int
	}{
		{reply(1, "x"), 1},
		{reply(2, "x"), 1}, // other ticket, same reply: batched
		{reply(3, "y"), 2}, // other body: asks
	} {
		if _, isErr, text := call(t, cs, "freshservice_ticket_write", tc.args); isErr || asked != tc.asked {
			t.Errorf("%v: isErr=%v asked=%d %s", tc.args, isErr, asked, text)
		}
	}
}
