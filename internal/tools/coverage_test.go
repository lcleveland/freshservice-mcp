package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lcleveland/freshservice-mcp/internal/config"
)

// excludedReads are documented reads deliberately left out, with why.
var excludedReads = map[string]string{
	"GET /api/v2/oncall/shift-events/export":                 "returns an .ical file",
	"POST /api/v2/audit_log/export":                          "starts an asynchronous export delivered out of band",
	"POST /api/v2/post-incident-reports/templates/{}/export": "renders a file export",
	"POST /api/v2/journeys/requests/view":                    "POST-bodied filter; journey requests list covers reads",
}

var placeholder = regexp.MustCompile(`\{[^}]*\}`)

// normalize turns a view path into the inventory's form.
func normalize(method, path string) []string {
	p := placeholder.ReplaceAllString(path, "{}")
	if strings.HasPrefix(path, "{assets}") {
		rest := placeholder.ReplaceAllString(strings.TrimPrefix(path, "{assets}"), "{}")
		return []string{method + " /api/v2/assets" + rest, method + " /api/v2/itam/assets" + rest}
	}
	return []string{method + " " + p}
}

func inventory(t *testing.T, file string) map[string]string {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ops := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		op, note, _ := strings.Cut(line, "  # ")
		ops[op] = note
	}
	return ops
}

func TestEveryDocumentedReadIsCovered(t *testing.T) {
	covered := map[string]bool{}
	for _, tl := range Tools() {
		for _, v := range tl.Views {
			for _, op := range normalize(v.method(), v.Path) {
				covered[op] = true
			}
		}
	}
	covered["GET /api/v2/workspaces"] = true // also freshservice_status
	for op, note := range inventory(t, "testdata/reads.txt") {
		if !covered[op] && excludedReads[op] == "" {
			t.Errorf("documented read not covered or excluded: %s (%s)", op, note)
		}
	}
	for op := range excludedReads {
		if covered[op] {
			t.Errorf("%s is both covered and excluded", op)
		}
	}
}

func TestToolGroups(t *testing.T) {
	groups := map[string]bool{}
	for _, tl := range Tools() {
		groups[tl.Group] = true
		if !strings.HasPrefix(tl.Name, "freshservice_") {
			t.Errorf("%s: bad name", tl.Name)
		}
	}
	if len(groups) != 8 {
		t.Errorf("groups = %v", groups)
	}
}

func TestToolGroupsFilterRegistration(t *testing.T) {
	cs := session(t, &config.Config{Groups: []string{"itil"}}, nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tl := range res.Tools {
		got[tl.Name] = true
	}
	if !got["freshservice_ticket"] || !got["freshservice_change"] || got["freshservice_asset"] || got["freshservice_statuspage"] {
		t.Errorf("tools = %v", got)
	}
}

func TestAssetToolFollowsDetectedAPI(t *testing.T) {
	for _, itam := range []bool{false, true} {
		var hit string
		cs := session(t, nil, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/workspaces":
				jsonOK(w, `{"workspaces":[{"id":2,"name":"IT","primary":true}]}`)
			case "/api/v2/assets":
				if itam {
					w.WriteHeader(404)
					jsonOK(w, `{"description":"not found"}`)
					return
				}
				hit = r.URL.Path
				jsonOK(w, `{"assets":[{"display_id":7}]}`)
			case "/api/v2/itam/assets", "/api/v2/itam/assets/7", "/api/v2/assets/7":
				hit = r.URL.Path
				jsonOK(w, `{"assets":[{"id":7}],"asset":{"id":7}}`)
			}
		})
		call(t, cs, "freshservice_asset", map[string]any{"action": "list"})
		want := map[bool]string{false: "/api/v2/assets", true: "/api/v2/itam/assets"}[itam]
		if hit != want {
			t.Errorf("itam=%v: list hit %s", itam, hit)
		}
		call(t, cs, "freshservice_asset", map[string]any{"action": "get", "id": 7})
		if hit != want+"/7" {
			t.Errorf("itam=%v: get hit %s", itam, hit)
		}
	}
}

func TestEveryDocumentedWriteIsMappedOrRefused(t *testing.T) {
	mapped := map[string][]string{}
	for _, tl := range Tools() {
		for _, v := range tl.Views {
			if !v.write() {
				continue
			}
			for _, op := range normalize(v.method(), v.Path) {
				mapped[op] = append(mapped[op], tl.Name+"."+v.Action+" ("+v.Capability+")")
			}
		}
	}
	for op, note := range inventory(t, "testdata/writes.txt") {
		_, never := neverExposed(op, note)
		switch {
		case len(mapped[op]) == 0 && !never:
			t.Errorf("documented write neither mapped nor refused: %s (%s)", op, note)
		case len(mapped[op]) > 0 && never:
			t.Errorf("%s is refused but mapped to %v", op, mapped[op])
		}
		if reversibleDeletes[op] && (len(mapped[op]) != 1 || !strings.HasSuffix(mapped[op][0], "(soft-delete)")) {
			t.Errorf("%s must be mapped once, under soft-delete: %v", op, mapped[op])
		}
	}
}

// reversibleDeletes are the only deletes offered, all under soft-delete
// (docs/adr/0002-capability-map.md): each has a restore or reactivate.
var reversibleDeletes = map[string]bool{
	"DELETE /api/v2/tickets/{}":    true,
	"DELETE /api/v2/requesters/{}": true,
	"DELETE /api/v2/agents/{}":     true,
}

// neverExposed says whether a documented write is deliberately not offered,
// and why. Every other delete is refused (docs/adr/0002-capability-map.md).
func neverExposed(op, note string) (string, bool) {
	if strings.Contains(note, ": delete") && !reversibleDeletes[op] {
		return "deletes are never exposed", true
	}
	why, ok := refusedWrites[op]
	return why, ok
}

var refusedWrites = map[string]string{
	"POST /api/v2/tickets/{}/approvals":                                             "legacy request approval, retired for approval groups (2027-02-05); use create_approval_groups",
	"POST /api/v2/workspace":                                                        "workspace writes are admin (and MSP-only)",
	"PUT /api/v2/workspaces/{}":                                                     "workspace writes are admin (and MSP-only)",
	"POST /api/v2/ticket_fields/sources":                                            "ticket form configuration is admin",
	"POST /api/v2/service-catalog/items":                                            "catalog item administration",
	"PUT /api/v2/service-catalog/items/{}":                                          "catalog item administration",
	"POST /api/v2/service-catalog/shared-fields":                                    "catalog item administration",
	"PUT /api/v2/service-catalog/shared-fields/{}":                                  "catalog item administration",
	"POST /api/v2/service-catalog/shared-fields/{}/archive":                         "catalog item administration",
	"POST /api/v2/service-catalog/shared-fields/{}/unarchive":                       "catalog item administration",
	"POST /api/v2/itam/software_installations":                                      "takes a form-encoded body; freshservice_software_write.itam_upsert_installations sends the same records as JSON to /bulk",
	"PUT /api/v2/itam/custom_fields/assets":                                         "custom field definitions are admin",
	"PUT /api/v2/itam/custom_fields/cloudinfrastructures":                           "custom field definitions are admin",
	"PUT /api/v2/itam/custom_fields/devices":                                        "custom field definitions are admin",
	"PUT /api/v2/itam/custom_fields/resources":                                      "custom field definitions are admin",
	"PUT /api/v2/oncall/ws/{}/schedules/{}/shifts/{}/rosters/override":              "also deletes overrides, and nothing is deleted through this server",
	"POST /api/v2/maintenance-windows/{}/status/pages/{}/maintenances":              "status page publishing needs confirm, and a maintenance window has no readable record to confirm against; publish from the change",
	"POST /api/v2/maintenance-windows/{}/status/pages/{}/maintenances/{}/updates":   "status page publishing needs confirm, and a maintenance window has no readable record to confirm against; publish from the change",
	"PUT /api/v2/maintenance-windows/{}/status/pages/{}/maintenances/{}":            "status page publishing needs confirm, and a maintenance window has no readable record to confirm against; publish from the change",
	"PUT /api/v2/maintenance-windows/{}/status/pages/{}/maintenances/{}/updates/{}": "status page publishing needs confirm, and a maintenance window has no readable record to confirm against; publish from the change",
}

// TestWritesOnlyInWriteTools pins the contract a client permission rule
// relies on (allow the read tools by name, prompt on mcp__freshservice__*_write):
// with every capability on, a tool not named *_write is read-only and offers
// no write action, and every write action is on a *_write tool.
func TestWritesOnlyInWriteTools(t *testing.T) {
	cs := session(t, allow(config.Capabilities...), nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	isWrite := map[string]bool{} // tool.action
	for _, tl := range Tools() {
		for _, v := range tl.Views {
			isWrite[tl.Name+"."+v.Action] = v.write()
		}
	}
	offered := map[string]bool{}
	var reads []string
	for _, tl := range res.Tools {
		w := strings.HasSuffix(tl.Name, "_write")
		if !w {
			reads = append(reads, tl.Name)
		}
		if tl.Annotations == nil || tl.Annotations.ReadOnlyHint == w {
			t.Errorf("%s: ReadOnlyHint must be %v", tl.Name, !w)
		}
		b, _ := json.Marshal(tl.InputSchema)
		var s struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		json.Unmarshal(b, &s)
		base := strings.TrimSuffix(tl.Name, "_write")
		for _, a := range s.Properties["action"].Enum {
			offered[base+"."+a] = true
			if isWrite[base+"."+a] != w {
				t.Errorf("%s offers %s (write=%v)", tl.Name, a, isWrite[base+"."+a])
			}
		}
		if base == "freshservice_api" {
			if m := s.Properties["method"].Enum; slices.Contains(m, "GET") == w {
				t.Errorf("%s methods %v", tl.Name, m)
			}
		}
	}
	for k, w := range isWrite {
		if w && !offered[k] {
			t.Errorf("write %s is on no registered tool", k)
		}
	}
	checkReadTools(t, reads)
}
