package tools

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/lcleveland/freshservice-mcp/internal/config"
)

// fakeTickets serves n tickets 100 per page with a Link header, and the
// workspace probe. It records every query it saw.
func fakeTickets(n int, seen *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/workspaces":
			jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true},{"id":3,"name":"HR"}]}`)
			return
		case "/api/v2/assets":
			jsonOK(w, `{"assets":[]}`)
			return
		}
		*seen = append(*seen, r.URL.RawQuery)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		var items []string
		for i := (page-1)*per + 1; i <= min(page*per, n); i++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"subject":"t%d","description":"long","custom_fields":{"cf":1}}`, i, i))
		}
		if page*per < n {
			w.Header().Set("Link", fmt.Sprintf(`<http://x/api/v2/tickets?page=%d>; rel="next"`, page+1))
		}
		jsonOK(w, `{"tickets":[`+strings.Join(items, ",")+`]}`)
	}
}

func TestListPagesAndCursor(t *testing.T) {
	var seen []string
	cs := session(t, nil, fakeTickets(250, &seen))
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 150})
	if isErr {
		t.Fatal(text)
	}
	res := out["results"].([]any)
	if len(res) != 150 || out["next_cursor"] == nil {
		t.Fatalf("got %d, next %v", len(res), out["next_cursor"])
	}
	first := res[0].(map[string]any)
	if first["description"] != nil || first["custom_fields"] == nil || first["subject"] != "t1" {
		t.Errorf("brief = %v", first)
	}
	if !strings.Contains(seen[0], "updated_since=2000-01-01") || !strings.Contains(seen[0], "workspace_id=2") {
		t.Errorf("query = %s", seen[0])
	}

	out, _, _ = call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 500, "cursor": out["next_cursor"]})
	res = out["results"].([]any)
	if len(res) != 100 || res[0].(map[string]any)["id"] != float64(151) || out["next_cursor"] != nil {
		t.Fatalf("second call: %d items from %v, next %v", len(res), res[0], out["next_cursor"])
	}

	out, _, _ = call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 200, "fields": "id,description"})
	if r := out["results"].([]any); len(r) != 200 || r[0].(map[string]any)["description"] != "long" || out["next_cursor"] == nil {
		t.Errorf("fields/boundary: %d %v %v", len(r), r[0], out["next_cursor"])
	}

	if _, isErr, _ := call(t, cs, "freshservice_requester", map[string]any{"action": "list", "cursor": out["next_cursor"]}); !isErr {
		t.Error("a ticket cursor was accepted by another action")
	}
}

func TestMaxRecordsCaps(t *testing.T) {
	var seen []string
	cs := session(t, &config.Config{MaxRecords: 120}, fakeTickets(300, &seen))
	out, _, _ := call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 1000})
	if r := out["results"].([]any); len(r) != 120 || out["next_cursor"] == nil {
		t.Fatalf("got %d", len(r))
	}
}

func TestByteCapTruncates(t *testing.T) {
	big := strings.Repeat("x", 2000)
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/workspaces" {
			jsonOK(w, `{"workspaces":[]}`)
			return
		}
		var items []string
		for i := 1; i <= 100; i++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"subject":"%s"}`, i, big))
		}
		jsonOK(w, `{"tickets":[`+strings.Join(items, ",")+`]}`)
	})
	out, _, _ := call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 100})
	res := out["results"].([]any)
	if out["_truncation"] == nil || len(res) >= 100 || out["next_cursor"] == nil {
		t.Fatalf("not truncated: %d items, %v", len(res), out["_truncation"])
	}
	if sizeOf(out) > maxBytes+1024 {
		t.Errorf("result is %d bytes", sizeOf(out))
	}
	out2, _, _ := call(t, cs, "freshservice_ticket", map[string]any{"action": "list", "limit": 1, "cursor": out["next_cursor"]})
	want := float64(len(res) + 1)
	if got := out2["results"].([]any)[0].(map[string]any)["id"]; got != want {
		t.Errorf("resumed at %v, want %v", got, want)
	}
}

func TestFilterQuery(t *testing.T) {
	var q, path string
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/workspaces" {
			jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true}]}`)
			return
		}
		if r.URL.Path != "/api/v2/tickets/filter" {
			jsonOK(w, `{}`)
			return
		}
		path, q = r.URL.Path, r.URL.Query().Get("query")
		if r.URL.Query().Get("per_page") != "100" {
			t.Error("ticket filter not asked for 100 per page")
		}
		jsonOK(w, `{"tickets":[{"id":1}],"total":1}`)
	})
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "filter", "query": "status:2 AND tag:'it''s'"})
	if isErr || path != "/api/v2/tickets/filter" || q != `"status:2 AND tag:'it''s'"` || out["total"] != float64(1) {
		t.Fatalf("filter: %v %s %q %v %s", isErr, path, q, out, text)
	}
	if _, isErr, _ := call(t, cs, "freshservice_ticket", map[string]any{"action": "filter"}); !isErr {
		t.Error("empty query accepted")
	}
	if _, isErr, _ := call(t, cs, "freshservice_ticket", map[string]any{"action": "filter", "query": strings.Repeat("a", 513)}); !isErr {
		t.Error("over-long query accepted")
	}
}

func TestAssetSearchQuery(t *testing.T) {
	var q string
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/workspaces" {
			jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true}]}`)
			return
		}
		if r.URL.Query().Has("search") {
			q = r.URL.RawQuery
		}
		jsonOK(w, `{"assets":[]}`)
	})
	if _, isErr, text := call(t, cs, "freshservice_asset", map[string]any{"action": "search", "params": map[string]any{"search": "name:'pc1'"}}); isErr {
		t.Fatal(text)
	}
	if v, _ := url.ParseQuery(q); v.Get("search") != "name:'pc1'" || v.Has("per_page") || v.Get("page") != "1" {
		t.Errorf("asset search query = %s", q)
	}
}

func TestGetUnwrapsAndLinks(t *testing.T) {
	var path string
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path + "?" + r.URL.RawQuery
		jsonOK(w, `{"ticket":{"id":42,"subject":"printer"}}`)
	})
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "get", "id": 42})
	if isErr || out["subject"] != "printer" || !strings.HasSuffix(out["url"].(string), "/helpdesk/tickets/42") {
		t.Fatalf("get: %v %s", out, text)
	}
	if strings.Contains(path, "workspace_id") {
		t.Errorf("get sent a workspace: %s", path)
	}
	call(t, cs, "freshservice_ticket", map[string]any{"action": "task", "id": 42, "params": map[string]any{"task_id": 7}})
	if path != "/api/v2/tickets/42/tasks/7?" {
		t.Errorf("task path = %s", path)
	}
}

func TestFieldsProjectsArrayResponse(t *testing.T) {
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, `{"ticket_fields":[{"name":"status","label":"Status","choices":[1,2]}]}`)
	})
	_, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "fields", "fields": "name,label"})
	if isErr || text != `{"ticket_fields":[{"label":"Status","name":"status"}]}` {
		t.Fatalf("fields projection: %s", text)
	}
}

func TestTicketFilterWindow(t *testing.T) {
	calls := 0
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/workspaces" {
			jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true}]}`)
			return
		}
		if r.URL.Path == "/api/v2/tickets/filter" {
			calls++
		}
		jsonOK(w, `{"tickets":[],"total":0}`)
	})
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "filter", "query": "status:2",
		"cursor": encodeCursor("freshservice_ticket.filter", pos{page: 101})})
	if isErr || calls != 0 || out["_truncation"] == nil {
		t.Fatalf("past the window: calls %d, %v %s", calls, out, text)
	}
}

// Freshservice made folder_id required on the article list (changelog Oct 2026).
func TestArticlesNeedFolder(t *testing.T) {
	var path string
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path + "?" + r.URL.RawQuery
		jsonOK(w, `{"articles":[]}`)
	})
	if _, isErr, text := call(t, cs, "freshservice_solution", map[string]any{"action": "articles"}); !isErr || !strings.Contains(text, "params needs folder_id") || path != "" {
		t.Fatalf("no folder_id: %v %s %s", isErr, text, path)
	}
	if _, isErr, text := call(t, cs, "freshservice_solution", map[string]any{"action": "articles", "params": map[string]any{"folder_id": 9}}); isErr || !strings.Contains(path, "folder_id=9") {
		t.Fatalf("with folder_id: %s %s", text, path)
	}
}

func TestAuditLogPostsBody(t *testing.T) {
	var got string
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
		jsonOK(w, `{"data":[{"what_changed":"Agent"}],"next_page_token":"t2"}`)
	})
	if _, isErr, text := call(t, cs, "freshservice_agent", map[string]any{"action": "audit_log", "body": map[string]any{"since": "2026-10-01T00:00:00Z"}}); !isErr || !strings.Contains(text, "body needs since, before") || got != "" {
		t.Fatalf("missing before: %v %s %s", isErr, text, got)
	}
	out, isErr, text := call(t, cs, "freshservice_agent", map[string]any{"action": "audit_log",
		"body": map[string]any{"since": "2026-10-01T00:00:00Z", "before": "2026-10-20T00:00:00Z", "next_page_token": "t1"}})
	if isErr || out["next_page_token"] != "t2" || !strings.HasPrefix(got, "POST /api/v2/audit_logs {") || !strings.Contains(got, `"next_page_token":"t1"`) {
		t.Fatalf("audit_log: %s %v %s", text, out, got)
	}
	// limit cuts the fixed-size page and drops the token, which would skip the cut items.
	out, isErr, text = call(t, cs, "freshservice_agent", map[string]any{"action": "audit_log", "limit": 0,
		"body": map[string]any{"since": "2026-10-01T00:00:00Z", "before": "2026-10-20T00:00:00Z"}})
	if isErr || out["next_page_token"] != "t2" {
		t.Fatalf("no limit: %s %v", text, out)
	}
	cs = session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		jsonOK(w, `{"data":[{"n":1},{"n":2},{"n":3}],"next_page_token":"t2"}`)
	})
	out, isErr, text = call(t, cs, "freshservice_agent", map[string]any{"action": "audit_log", "limit": 2,
		"body": map[string]any{"since": "2026-10-01T00:00:00Z", "before": "2026-10-20T00:00:00Z"}})
	if d, _ := out["data"].([]any); isErr || len(d) != 2 || out["next_page_token"] != nil || out["_truncation"] == nil {
		t.Fatalf("limit 2: %s %v", text, out)
	}
	// fields picks per entry and keeps the page token.
	out, isErr, text = call(t, cs, "freshservice_agent", map[string]any{"action": "audit_log", "fields": "n",
		"body": map[string]any{"since": "2026-10-01T00:00:00Z", "before": "2026-10-20T00:00:00Z"}})
	if d, _ := out["data"].([]any); isErr || len(d) != 3 || out["next_page_token"] != "t2" || d[0].(map[string]any)["n"] != 1.0 {
		t.Fatalf("fields: %s %v", text, out)
	}
}

func TestAttachmentDownload(t *testing.T) {
	big := strings.Repeat("x", maxFile+1)
	cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		if r.URL.Path == "/api/v2/attachments/2" {
			w.Write([]byte(big))
			return
		}
		w.Write([]byte("hello"))
	})
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "attachment", "id": 1})
	if isErr || out["base64"] != "aGVsbG8=" || out["content_type"] != "text/plain" || out["size"] != float64(5) {
		t.Fatalf("small: %s %v", text, out)
	}
	out, _, _ = call(t, cs, "freshservice_ticket", map[string]any{"action": "attachment", "id": 2})
	if out["base64"] != nil || out["note"] == nil {
		t.Errorf("over the cap: %v", out)
	}
	out, isErr, text = call(t, cs, "freshservice_api", map[string]any{"method": "GET", "path": "/api/v2/itil_attachments/3"})
	if isErr || out["base64"] != "aGVsbG8=" {
		t.Errorf("generic: %s %v", text, out)
	}
}

// bigFormFields serves ticket form fields whose choices together pass
// maxBytes, with category (and its nested choices) last. It records queries.
func bigFormFields(seen *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/workspaces" {
			jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true}]}`)
			return
		}
		*seen = append(*seen, r.URL.RawQuery)
		big := strings.Repeat("x", 4000)
		var items []string
		for i := 1; i <= 30; i++ {
			items = append(items, fmt.Sprintf(`{"id":%d,"name":"cf_%d","label":"L","choices":[{"value":"%s"}]}`, i, i, big))
		}
		items = append(items, `{"id":99,"name":"category","label":"Category","choices":[{"value":"Hardware","nested_options":[{"value":"Laptop"}]}]}`)
		jsonOK(w, `{"ticket_fields":[`+strings.Join(items, ",")+`]}`)
	}
}

func TestFormFieldsByName(t *testing.T) {
	var seen []string
	cs := session(t, nil, bigFormFields(&seen))

	// Too big for one reply: the leading fields that fit, and the rest named.
	out, isErr, text := call(t, cs, "freshservice_ticket", map[string]any{"action": "fields", "fields": "name,choices"})
	tr, _ := out["_truncation"].(map[string]any)
	got, _ := out["ticket_fields"].([]any)
	if isErr || tr == nil || len(got) == 0 || len(got) >= 31 || tr["of"] != float64(31) || sizeOf(out) > maxBytes {
		t.Fatalf("fallback: %d items, %v %s", len(got), tr, text)
	}
	if om, _ := tr["omitted"].([]any); len(om) != 31-len(got) || om[len(om)-1] != "category" {
		t.Errorf("omitted = %v", tr["omitted"])
	}

	// params.name picks the field locally and is not sent to Freshservice.
	seen = nil
	_, isErr, text = call(t, cs, "freshservice_ticket", map[string]any{"action": "fields", "fields": "name,choices", "params": map[string]any{"name": "category"}})
	want := `{"ticket_fields":[{"choices":[{"nested_options":[{"value":"Laptop"}],"value":"Hardware"}],"name":"category"}]}`
	if isErr || text != want {
		t.Fatalf("by name: %s", text)
	}
	if len(seen) != 1 || strings.Contains(seen[0], "name") {
		t.Errorf("upstream query = %v", seen)
	}
}

func TestGenericCapsWrappedArray(t *testing.T) {
	var seen []string
	cs := session(t, nil, bigFormFields(&seen))
	out, isErr, text := call(t, cs, "freshservice_api", map[string]any{"method": "GET", "path": "/api/v2/ticket_form_fields"})
	tr, _ := out["_truncation"].(map[string]any)
	if got, _ := out["ticket_fields"].([]any); isErr || tr == nil || len(got) == 0 || tr["returned"] != float64(len(got)) {
		t.Fatalf("generic: %d items, %v %s", len(got), tr, text)
	}
}

func TestCapItemsFirstTooBig(t *testing.T) {
	big := map[string]any{"name": "category", "choices": strings.Repeat("x", maxBytes)}
	out := capBytes(map[string]any{"ticket_fields": []any{big, map[string]any{"name": "b"}}}).(map[string]any)
	tr, _ := out["_truncation"].(map[string]any)
	if got, _ := out["ticket_fields"].([]any); len(got) != 0 || tr["returned"] != 0 || tr["omitted"] != nil ||
		fmt.Sprint(out["fields"]) != "[choices name]" || !strings.Contains(tr["note"].(string), "first item alone") {
		t.Errorf("got %v", out)
	}
}
