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
	opts := &mcp.ClientOptions{}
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
		_, isErr, text := call(t, cs, "freshservice_ticket", reply)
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
	if _, isErr, _ := call(t, cs, "freshservice_api", map[string]any{"method": "POST", "path": "/api/v2/tickets/42/reply", "reason": "r", "body": map[string]any{"body": "x"}}); !isErr || f.path != "" || len(*asked) != 1 {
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
	if _, isErr, text := call(t, cs, "freshservice_software", map[string]any{"action": "itam_upsert_installations", "reason": "r", "body": map[string]any{"installations": items}}); isErr || len(got) != 1 {
		t.Fatalf("bulk: %s %v", text, got)
	}
	if _, isErr, _ := call(t, cs, "freshservice_software", map[string]any{"action": "itam_upsert_installations", "reason": "r", "body": map[string]any{"installations": "x"}}); !isErr {
		t.Error("a non-array installations was sent")
	}
}
