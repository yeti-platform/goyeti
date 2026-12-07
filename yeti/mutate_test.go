package yeti

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

var writes = map[string]route{
	"POST /api/v2/graph/match":                       {fixture: "match_before_add.json", then: []string{"match_after_add.json"}},
	"POST /api/v2/observables/import/text":           {fixture: "import_text.json"},
	"POST /api/v2/observables/bulk":                  {fixture: "bulk.json"},
	"POST /api/v2/observables/tag":                   {fixture: "tag.json"},
	"GET /api/v2/entities/?name=Emotet&type=malware": {fixture: "get_entity.json"},
	"POST /api/v2/entities/":                         {fixture: "new_entity.json"},
	"POST /api/v2/entities/tag":                      {fixture: "tag.json"},
	"POST /api/v2/indicators/":                       {fixture: "new_indicator.json"},
	"POST /api/v2/indicators/tag":                    {fixture: "tag.json"},
	"POST /api/v2/graph/add":                         {fixture: "graph_add.json"},
	"POST /api/v2/observables/22898861/context":      {fixture: "add_context.json"},
}

func actions(c *Changes) []string {
	var out []string
	for _, change := range c.Changes {
		out = append(out, change.Action)
	}
	return out
}

func TestAddObservables(t *testing.T) {
	client, fake := newTestClient(t, writes)
	result, meta, err := client.AddObservables(context.Background(),
		[]string{"203.0.113.7", "198.51.100[.]23", "not an observable"}, AddObservablesOptions{Tags: []string{"campaign-x"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(result); !reflect.DeepEqual(got, []string{ActionExists, ActionCreated, ActionFailed}) {
		t.Errorf("actions %v", got)
	}
	if created := result.Changes[1]; created.Item != "198.51.100[.]23" || created.Ref != "observables/22919642" || created.Type != "ipv4" {
		t.Errorf("created %+v", created)
	}
	if failure := result.Changes[2]; failure.Error == nil || failure.Error.Hint == "" {
		t.Errorf("failure %+v", failure)
	}
	if meta.Failed != 1 || len(meta.Warnings) != 1 {
		t.Errorf("meta %+v", meta)
	}
	sent := fake.bodies["POST /api/v2/observables/import/text"]
	if sent["text"] != "198.51.100.23\nnot an observable" || !reflect.DeepEqual(sent["tags"], []any{"campaign-x"}) {
		t.Errorf("import sent %v", sent)
	}
	// The existing value is tagged too.
	if tagged := fake.bodies["POST /api/v2/observables/tag"]; !reflect.DeepEqual(tagged["ids"], []any{"22898861"}) {
		t.Errorf("tag sent %v", tagged)
	}
}

func TestAddObservablesWithAType(t *testing.T) {
	client, fake := newTestClient(t, writes)
	if _, _, err := client.AddObservables(context.Background(), []string{"198.51.100.23"}, AddObservablesOptions{Type: "ipv4"}); err != nil {
		t.Fatal(err)
	}
	sent := fake.bodies["POST /api/v2/observables/bulk"]["observables"].([]any)
	if first := sent[0].(map[string]any); first["type"] != "ipv4" || first["value"] != "198.51.100.23" {
		t.Errorf("bulk sent %v", sent)
	}
	if _, imported := fake.bodies["POST /api/v2/observables/import/text"]; imported {
		t.Error("an explicit type must not go through import, which guesses types")
	}
}

func TestDryRunsWriteNothing(t *testing.T) {
	client, fake := newTestClient(t, writes)
	ctx := context.Background()
	steps := map[string]func() (*Changes, Meta, error){
		"add observables": func() (*Changes, Meta, error) {
			return client.AddObservables(ctx, []string{"203.0.113.7", "198.51.100.23"}, AddObservablesOptions{Tags: []string{"x"}, DryRun: true})
		},
		"add entity": func() (*Changes, Meta, error) {
			return client.AddEntity(ctx, "malware", "Qakbot", AddObjectOptions{DryRun: true})
		},
		"link": func() (*Changes, Meta, error) {
			return client.Link(ctx, "entities/22899051", "uses", "observables/22898861", "", true)
		},
		"tag": func() (*Changes, Meta, error) {
			return client.Tag(ctx, []string{"observables/22898861"}, []string{"new"}, true)
		},
		"add context": func() (*Changes, Meta, error) {
			return client.AddContext(ctx, "observables/22898861", map[string]any{"k": "v"}, true)
		},
	}
	for name, step := range steps {
		result, _, err := step()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !result.DryRun || len(result.Changes) == 0 {
			t.Errorf("%s: %+v", name, result)
		}
	}
	for request := range fake.bodies {
		if !strings.HasSuffix(request, "/graph/match") && !strings.HasSuffix(request, "/graph/search") {
			t.Errorf("a dry run sent %s", request)
		}
	}
}

func TestAddEntity(t *testing.T) {
	client, fake := newTestClient(t, writes)
	ctx := context.Background()

	existing, _, err := client.AddEntity(ctx, "malware", "Emotet", AddObjectOptions{Tags: []string{"loader"},
		Fields: map[string]any{"description": "would overwrite"}})
	if err != nil {
		t.Fatal(err)
	}
	if c := existing.Changes[0]; c.Action != ActionExists || c.Ref != "entities/22899024" {
		t.Errorf("existing entity: %+v", c)
	}
	if _, created := fake.bodies["POST /api/v2/entities/"]; created {
		t.Error("an existing entity must not be created again: Yeti would overwrite its fields")
	}
	if tagged := fake.bodies["POST /api/v2/entities/tag"]; !reflect.DeepEqual(tagged["ids"], []any{"22899024"}) {
		t.Errorf("tag sent %v", tagged)
	}

	created, _, err := client.AddEntity(ctx, "malware", "Qakbot", AddObjectOptions{Tags: []string{"qakbot"},
		Fields: map[string]any{"description": "Banking trojan."}})
	if err != nil {
		t.Fatal(err)
	}
	if c := created.Changes[0]; c.Action != ActionCreated || c.Ref != "entities/22919794" {
		t.Errorf("new entity: %+v", c)
	}
	sent := fake.bodies["POST /api/v2/entities/"]
	want := map[string]any{"type": "malware", "name": "Qakbot", "description": "Banking trojan."}
	if !reflect.DeepEqual(sent["entity"], want) || !reflect.DeepEqual(sent["tags"], []any{"qakbot"}) {
		t.Errorf("create sent %v", sent)
	}

	_, _, err = client.AddEntity(ctx, "malware", " ", AddObjectOptions{})
	wantCode(t, err, CodeUsage)
}

func TestAddIndicator(t *testing.T) {
	client, fake := newTestClient(t, writes)
	result, _, err := client.AddIndicator(context.Background(), "regex", "qakbot_paths", AddObjectOptions{
		Tags: []string{"qakbot"}, Fields: map[string]any{"pattern": `\\qbot\\`, "diamond": "capability", "location": "filesystem"}})
	if err != nil {
		t.Fatal(err)
	}
	if c := result.Changes[0]; c.Action != ActionCreated || !strings.HasPrefix(c.Ref, "indicators/") {
		t.Errorf("new indicator: %+v", c)
	}
	// Indicators are created without tags, then tagged.
	if _, ok := fake.bodies["POST /api/v2/indicators/"]["tags"]; ok {
		t.Error("the indicator request has no tags field")
	}
	if tagged := fake.bodies["POST /api/v2/indicators/tag"]; !reflect.DeepEqual(tagged["tags"], []any{"qakbot"}) {
		t.Errorf("tag sent %v", tagged)
	}

	invalid, _ := newTestClient(t, map[string]route{
		"POST /api/v2/indicators/": {status: 400, fixture: "new_indicator_invalid.json"},
	})
	_, _, err = invalid.AddIndicator(context.Background(), "yara", "broken", AddObjectOptions{})
	if e := wantCode(t, err, CodeInvalidRequest); !strings.Contains(e.Message, `"missing_dependencies":["nope"]`) {
		t.Errorf("error %+v", e)
	}
}

func TestLink(t *testing.T) {
	client, fake := newTestClient(t, writes)
	ctx := context.Background()
	existing, _, err := client.Link(ctx, "entities/22899051", "uses", "entities/22899024", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if c := existing.Changes[0]; c.Action != ActionExists || c.Ref != "links/22899112" {
		t.Errorf("existing link: %+v", c)
	}
	if _, linked := fake.bodies["POST /api/v2/graph/add"]; linked {
		t.Error("an existing link must not be added again: Yeti would count it twice")
	}
	sent := fake.bodies["POST /api/v2/graph/search"]
	if sent["direction"] != "outbound" || !reflect.DeepEqual(sent["link_types"], []any{"uses"}) {
		t.Errorf("search sent %v", sent)
	}

	created, _, err := client.Link(ctx, "entities/22899051", "uses", "entities/22919794", "since 2024", false)
	if err != nil {
		t.Fatal(err)
	}
	if c := created.Changes[0]; c.Action != ActionLinked || c.Ref != "links/22919864" {
		t.Errorf("new link: %+v", c)
	}
	if sent := fake.bodies["POST /api/v2/graph/add"]; sent["description"] != "since 2024" || sent["link_type"] != "uses" {
		t.Errorf("add sent %v", sent)
	}

	_, _, err = client.Link(ctx, "entities/1", "", "entities/2", "", false)
	wantCode(t, err, CodeUsage)
	_, _, err = client.Link(ctx, "Emotet", "uses", "entities/2", "", false)
	wantCode(t, err, CodeUsage)
}

func TestTagAndUntag(t *testing.T) {
	client, fake := newTestClient(t, writes)
	ctx := context.Background()

	tagged, _, err := client.Tag(ctx, []string{"observables/22898861"}, []string{"Emotet", "New Tag"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := tagged.Changes[0]; c.Action != ActionTagged || !reflect.DeepEqual(c.Tags, []string{"c2", "emotet", "new_tag"}) {
		t.Errorf("tag: %+v", c)
	}
	sent := fake.bodies["POST /api/v2/observables/tag"]
	if sent["strict"] != false || !reflect.DeepEqual(sent["tags"], []any{"emotet", "new_tag"}) {
		t.Errorf("tag sent %v", sent)
	}

	delete(fake.bodies, "POST /api/v2/observables/tag")
	unchanged, _, err := client.Tag(ctx, []string{"observables/22898861"}, []string{"c2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := unchanged.Changes[0]; c.Action != ActionUnchanged {
		t.Errorf("tag again: %+v", c)
	}
	if _, sent := fake.bodies["POST /api/v2/observables/tag"]; sent {
		t.Error("an object that already has the tags must not be tagged again")
	}

	untagged, _, err := client.Untag(ctx, []string{"observables/22898861"}, []string{"C2"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := untagged.Changes[0]; c.Action != ActionUntagged || !reflect.DeepEqual(c.Tags, []string{"emotet"}) {
		t.Errorf("untag: %+v", c)
	}
	// Removing replaces the tags with the ones the object keeps.
	if sent := fake.bodies["POST /api/v2/observables/tag"]; sent["strict"] != true || !reflect.DeepEqual(sent["tags"], []any{"emotet"}) {
		t.Errorf("untag sent %v", sent)
	}

	mixed, meta, err := client.Tag(ctx, []string{"dfiq/1", "observables/404"}, []string{"x"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := actions(mixed); !reflect.DeepEqual(got, []string{ActionFailed, ActionFailed}) || meta.Failed != 2 {
		t.Errorf("actions %v, meta %+v", got, meta)
	}
	if mixed.Changes[1].Error.Code != CodeNotFound {
		t.Errorf("missing object: %+v", mixed.Changes[1].Error)
	}

	_, _, err = client.Tag(ctx, []string{"observables/22898861"}, []string{" "}, false)
	wantCode(t, err, CodeUsage)
}

func TestAddContext(t *testing.T) {
	client, fake := newTestClient(t, writes)
	agent, err := New(Config{URL: "http://unused.invalid", APIKey: "key", AgentName: "triage-bot"})
	if err != nil {
		t.Fatal(err)
	}
	client.agent = agent.agent

	result, _, err := client.AddContext(context.Background(), "observables/22898861", map[string]any{"note": "seen in campaign X"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if c := result.Changes[0]; c.Action != ActionAdded || c.Ref != "observables/22898861" {
		t.Errorf("change %+v", c)
	}
	sent := fake.bodies["POST /api/v2/observables/22898861/context"]
	if sent["source"] != "agent:triage-bot" || !reflect.DeepEqual(sent["context"], map[string]any{"note": "seen in campaign X"}) {
		t.Errorf("sent %v", sent)
	}

	_, _, err = client.AddContext(context.Background(), "dfiq/1", map[string]any{"k": "v"}, false)
	wantCode(t, err, CodeUsage)
	_, _, err = client.AddContext(context.Background(), "observables/1", nil, false)
	wantCode(t, err, CodeUsage)
}

func TestAddDFIQ(t *testing.T) {
	var createdOrder []string
	var sentYAMLs []string
	var sentUpdateIndicators []bool
	var lastSearchBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v2/auth/api-token":
			w.Write([]byte(`{"access_token":"token"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/dfiq/search":
			json.NewDecoder(r.Body).Decode(&lastSearchBody)
			w.Write([]byte(`{"dfiq":[{"id":"10","root_type":"dfiq","type":"scenario","name":"Existing","dfiq_id":"S1001","uuid":"00000000-0000-4000-8000-0000000000ab"}],"total":1}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/dfiq/":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"detail":"Not found"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/dfiq/validate":
			var body struct {
				YAML string `json:"dfiq_yaml"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.YAML, "bad_version") {
				w.Write([]byte(`{"valid":false,"error":[{"model":"DFIQScenario","field":"dfiq_version","error":"Invalid DFIQ version","input":"bad"}],"error_type":"pydantic"}`))
				return
			}
			w.Write([]byte(`{"valid":true,"error":"","error_type":"message"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/dfiq/from_yaml":
			var body struct {
				YAML             string `json:"dfiq_yaml"`
				UpdateIndicators bool   `json:"update_indicators"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			h := parseDFIQYAMLHeader(body.YAML)
			createdOrder = append(createdOrder, h.dfiqID)
			sentYAMLs = append(sentYAMLs, body.YAML)
			sentUpdateIndicators = append(sentUpdateIndicators, body.UpdateIndicators)
			resp, _ := json.Marshal(map[string]any{
				"id": "99", "root_type": "dfiq", "type": h.typ, "name": h.name, "dfiq_id": h.dfiqID, "uuid": h.uuid,
			})
			w.Write(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	client, err := New(Config{URL: server.URL, APIKey: "key"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	scenarioYAML := "---\nname: \"New Scenario\"\ntype: scenario\ndescription: desc\nid: S1002\ndfiq_version: 1.1.0\n"
	facetYAML := "name: New Facet\ntype: facet\ndescription: desc\nid: F1002\nuuid:\ndfiq_version: 1.1.0\nparent_ids:\n  - S1002\n"
	questionYAML := "name: New Question\ntype: question\nid: Q1002\ndfiq_version: 1.1.0\nparent_ids:\n  - F1002\napproaches:\n  - name: Inner approach\n    steps:\n      - name: Inner step\n        type: osquery-query\n"
	existingYAML := "name: Existing\ntype: scenario\ndescription: desc\nid: S1001\ndfiq_version: 1.1.0\n"
	badYAML := "name: Broken\ntype: scenario\nid: S1099\ndfiq_version: bad_version\n"

	// Dry run validates without creating anything, and deduplicates duplicates
	// within the same batch.
	dry, meta, err := client.AddDFIQ(ctx, []string{existingYAML, scenarioYAML, scenarioYAML, badYAML}, AddDFIQOptions{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !dry.DryRun || len(createdOrder) != 0 || meta.Failed != 1 {
		t.Fatalf("dry run: %+v, meta=%+v, created=%v", dry, meta, createdOrder)
	}
	if got := actions(dry); !reflect.DeepEqual(got, []string{ActionExists, ActionCreated, ActionExists, ActionFailed}) {
		t.Errorf("dry run actions %v", got)
	}
	if !strings.Contains(dry.Changes[3].Error.Message, "dfiq_version: Invalid DFIQ version") {
		t.Errorf("pydantic validation error: %+v", dry.Changes[3].Error)
	}

	// Out-of-order inputs (question, facet, scenario, duplicate scenario) sort
	// parents-first, inject UUIDv4s, and dedupe within the batch.
	added, meta, err := client.AddDFIQ(ctx, []string{questionYAML, facetYAML, scenarioYAML, scenarioYAML, existingYAML},
		AddDFIQOptions{ExtractIndicators: true})
	if err != nil || meta.Failed != 0 {
		t.Fatalf("add dfiq: %+v, meta=%+v, err=%v", added, meta, err)
	}
	if !reflect.DeepEqual(createdOrder, []string{"S1002", "F1002", "Q1002"}) {
		t.Errorf("created order %v, want [S1002 F1002 Q1002]", createdOrder)
	}
	if got := actions(added); !reflect.DeepEqual(got, []string{ActionCreated, ActionExists, ActionExists, ActionCreated, ActionCreated}) {
		t.Errorf("actions %v", got)
	}
	for i, yml := range sentYAMLs {
		h := parseDFIQYAMLHeader(yml)
		if !dfiqUUIDPat.MatchString(h.uuid) {
			t.Errorf("item %d missing generated UUIDv4: %q\n%s", i, h.uuid, yml)
		}
		if !sentUpdateIndicators[i] {
			t.Errorf("item %d update_indicators was false", i)
		}
	}
	// Indented approach/step names and types must not overwrite top-level fields,
	// and escaped quotes inside quoted YAML scalars must unescape intact.
	if h := parseDFIQYAMLHeader(questionYAML); h.name != "New Question" || h.typ != "question" {
		t.Errorf("top-level header misparsed: %+v", h)
	}
	if h := parseDFIQYAMLHeader("name: 'What''s in cron?' # comment\ntype: question\n"); h.name != "What's in cron?" {
		t.Errorf("single-quoted scalar with escaped quote: %+v", h)
	}
	if h := parseDFIQYAMLHeader("name: \"Check \\\"run\\\" keys\" # comment\ntype: question\n"); h.name != `Check "run" keys` {
		t.Errorf("double-quoted scalar with escaped quotes: %+v", h)
	}
	// Uppercase UUID is lowercased in uuid__in and matches existing stored UUID.
	upperUUID := "name: Existing Renamed\ntype: scenario\ndescription: d\nid: S1099\nuuid: 00000000-0000-4000-8000-0000000000AB\ndfiq_version: 1.1.0\n"
	byUpper, _, err := client.AddDFIQ(ctx, []string{upperUUID}, AddDFIQOptions{DryRun: true})
	if err != nil || byUpper.Changes[0].Action != ActionExists {
		t.Errorf("uppercase UUID lookup: %+v, %v", byUpper, err)
	}
	if q, _ := lastSearchBody["query"].(map[string]any); !reflect.DeepEqual(q["uuid__in"], []any{"00000000-0000-4000-8000-0000000000ab"}) {
		t.Errorf("uuid__in query was not lowercased: %v", lastSearchBody)
	}

	_, _, err = client.AddDFIQ(ctx, []string{" ", ""}, AddDFIQOptions{})
	wantCode(t, err, CodeUsage)
}
