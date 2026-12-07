package yeti

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// route is a recorded response for one request.
type route struct {
	status  int
	fixture string
	// then are the fixtures for the following calls, the last one repeating.
	then []string
}

// fakeYeti serves recorded Yeti responses, and keeps the request bodies.
type fakeYeti struct {
	routes map[string]route // "METHOD /path" -> response
	bodies map[string]map[string]any
	calls  map[string]int
}

func (f *fakeYeti) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/v2/auth/api-token" {
		if r.Header.Get("x-yeti-apikey") != "key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"access_token":"token"}`))
		return
	}
	key := r.Method + " " + r.URL.Path
	if body, _ := io.ReadAll(r.Body); len(body) > 0 {
		var decoded map[string]any
		json.Unmarshal(body, &decoded)
		f.bodies[key] = decoded
	}
	rt, ok := f.routes[key]
	if withQuery, found := f.routes[key+"?"+r.URL.RawQuery]; found && r.URL.RawQuery != "" {
		rt, ok = withQuery, true
	}
	if f.calls[key]++; f.calls[key] > 1 && len(rt.then) > 0 {
		rt.fixture = rt.then[min(f.calls[key]-2, len(rt.then)-1)]
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"detail":"Not Found"}`))
		return
	}
	if rt.status != 0 {
		w.WriteHeader(rt.status)
	}
	if rt.fixture != "" {
		data, err := os.ReadFile("../internal/api/testdata/" + rt.fixture)
		if err != nil {
			panic(err)
		}
		w.Write(data)
	}
}

var recorded = map[string]route{
	"POST /api/v2/graph/match":            {fixture: "match.json"},
	"POST /api/v2/search/":                {fixture: "search.json"},
	"POST /api/v2/search/semantic":        {fixture: "semantic_results.json"},
	"GET /api/v2/observables/22898861":    {fixture: "get_observable.json"},
	"GET /api/v2/observables/404":         {status: 404, fixture: "get_missing.json"},
	"GET /api/v2/dfiq/25530203":           {fixture: "get_dfiq_scenario.json"},
	"GET /api/v2/dfiq/25530259":           {fixture: "get_dfiq_question.json"},
	"POST /api/v2/dfiq/search":            {fixture: "dfiq_search.json"},
	"POST /api/v2/graph/search":           {fixture: "graph_search.json"},
	"POST /api/v2/indicators/yara/bundle": {fixture: "yara_bundle.json"},
	"GET /api/v2/system/types":            {fixture: "types.json"},
}

func newTestClient(t *testing.T, overrides map[string]route) (*Client, *fakeYeti) {
	t.Helper()
	routes := map[string]route{}
	for k, v := range recorded {
		routes[k] = v
	}
	for k, v := range overrides {
		routes[k] = v
	}
	fake := &fakeYeti{routes: routes, bodies: map[string]map[string]any{}, calls: map[string]int{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	client, err := New(Config{URL: server.URL, APIKey: "key"})
	if err != nil {
		t.Fatal(err)
	}
	return client, fake
}

func wantCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	var yetiErr *Error
	if !errors.As(err, &yetiErr) || yetiErr.Code != code {
		t.Fatalf("got error %v, want code %q", err, code)
	}
	return yetiErr
}

func TestLookup(t *testing.T) {
	client, fake := newTestClient(t, nil)
	results, _, err := client.Lookup(context.Background(), []string{
		"203.0.113.7", " evil[.]example[.]com ", "sub.evil.example.com", "nothing.example.org", "203.0.113.7",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4 (duplicates dropped)", len(results))
	}

	ip := results[0]
	if !ip.Known || ip.Ref != "observables/22898861" || ip.Type != "ipv4" {
		t.Errorf("ip: %+v", ip)
	}
	if !reflect.DeepEqual(ip.Tags, []string{"c2", "emotet"}) || !reflect.DeepEqual(ip.ContextSources, []string{"FeedA"}) {
		t.Errorf("ip tags %v, context sources %v", ip.Tags, ip.ContextSources)
	}
	if len(ip.Entities) != 1 || ip.Entities[0].Name != "Emotet" || ip.Entities[0].Link != "c2" || ip.Entities[0].Direction != "out" {
		t.Errorf("ip entities: %+v", ip.Entities)
	}

	host := results[1]
	if host.Value != "evil[.]example[.]com" || host.Normalized != "evil.example.com" || !host.Known {
		t.Errorf("defanged host: %+v", host)
	}
	if len(host.Observables) != 1 || host.Observables[0].Link != "hosted-on" || host.Observables[0].Direction != "in" {
		t.Errorf("host observables: %+v", host.Observables)
	}
	if len(host.Indicators) != 1 || host.Indicators[0].Name != "evil_subdomains" {
		t.Errorf("host indicators: %+v", host.Indicators)
	}

	if sub := results[2]; sub.Known || len(sub.Indicators) != 1 {
		t.Errorf("unknown value matching an indicator: %+v", sub)
	}
	if none := results[3]; none.Known || none.Indicators != nil || none.Entities != nil {
		t.Errorf("unknown value: %+v", none)
	}

	sent := fake.bodies["POST /api/v2/graph/match"]
	if sent["add_unknown"] != false {
		t.Errorf("lookup must never add unknown values, sent %v", sent)
	}
	if got := sent["observables"].([]any); len(got) != 4 || got[1] != "evil.example.com" {
		t.Errorf("sent values %v", got)
	}
}

func TestLookupNeedsValues(t *testing.T) {
	client, _ := newTestClient(t, nil)
	_, _, err := client.Lookup(context.Background(), []string{" ", ""}, 0)
	wantCode(t, err, CodeUsage)
}

func TestCapListCountsOmitted(t *testing.T) {
	r := &LookupResult{}
	kept := capList(r, "entities", []Linked{{}, {}, {}}, 2)
	if len(kept) != 2 || r.Omitted["entities"] != 1 {
		t.Errorf("kept %d, omitted %v", len(kept), r.Omitted)
	}
}

func TestSearchMergesSemanticAndKeyword(t *testing.T) {
	client, _ := newTestClient(t, nil)
	result, meta, err := client.Search(context.Background(), "emotet", 0)
	if err != nil {
		t.Fatal(err)
	}
	first := result.Hits[0]
	if first.Name != "Emotet" || first.Score != 0.82 || !reflect.DeepEqual(first.FoundBy, []string{"semantic", "keyword"}) {
		t.Errorf("first hit: %+v", first)
	}
	if result.Hits[1].Name != "TA542" {
		t.Errorf("second hit should be the next best semantic match: %+v", result.Hits[1])
	}
	if meta.Truncated != nil || meta.Warnings != nil {
		t.Errorf("meta: %+v", meta)
	}
}

func TestSearchTruncates(t *testing.T) {
	client, _ := newTestClient(t, nil)
	result, meta, err := client.Search(context.Background(), "emotet", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Hits) != 2 || meta.Truncated == nil || meta.Truncated.Omitted == 0 {
		t.Errorf("got %d hits, truncated %+v", len(result.Hits), meta.Truncated)
	}
}

func TestSearchWithoutSemantic(t *testing.T) {
	client, _ := newTestClient(t, map[string]route{"POST /api/v2/search/semantic": {status: 503}})
	result, meta, err := client.Search(context.Background(), "emotet", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.Warnings) != 1 || len(result.Hits) == 0 {
		t.Errorf("got %d hits, warnings %v", len(result.Hits), meta.Warnings)
	}
	for _, hit := range result.Hits {
		if !reflect.DeepEqual(hit.FoundBy, []string{"keyword"}) {
			t.Errorf("hit %s found by %v", hit.Ref, hit.FoundBy)
		}
	}
}

func TestGet(t *testing.T) {
	client, _ := newTestClient(t, nil)
	obj, _, err := client.Get(context.Background(), "observables/22898861")
	if err != nil {
		t.Fatal(err)
	}
	if obj["ref"] != "observables/22898861" || obj["value"] != "203.0.113.7" {
		t.Errorf("got %v", obj)
	}
	if _, ok := obj["acls"]; ok {
		t.Error("acls should be left out")
	}

	_, _, err = client.Get(context.Background(), "observables/404")
	if e := wantCode(t, err, CodeNotFound); e.Hint == "" || e.Retryable {
		t.Errorf("not found: %+v", e)
	}
	for _, bad := range []string{"203.0.113.7", "observable/1", "observables/", "observables/1/2"} {
		_, _, err = client.Get(context.Background(), bad)
		wantCode(t, err, CodeUsage)
	}
}

func TestNeighbors(t *testing.T) {
	client, fake := newTestClient(t, nil)
	result, meta, err := client.Neighbors(context.Background(), "entities/22899024", NeighborsOptions{Direction: "in"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Neighbors) != 3 || meta.Truncated != nil {
		t.Fatalf("got %+v, %+v", result.Neighbors, meta)
	}
	for _, n := range result.Neighbors {
		if n.Direction != "in" || n.Via != nil {
			t.Errorf("neighbor %+v", n)
		}
	}
	if n := result.Neighbors[len(result.Neighbors)-1]; n.Name != "TA542" || n.Link != "uses" {
		t.Errorf("neighbors are sorted by link type: last is %+v", n)
	}
	sent := fake.bodies["POST /api/v2/graph/search"]
	if sent["direction"] != "inbound" || sent["max_hops"] != float64(1) || sent["include_original"] != false {
		t.Errorf("sent %v", sent)
	}

	_, _, err = client.Neighbors(context.Background(), "entities/1", NeighborsOptions{Direction: "sideways"})
	wantCode(t, err, CodeUsage)
	_, _, err = client.Neighbors(context.Background(), "entities/1", NeighborsOptions{Hops: 4})
	wantCode(t, err, CodeUsage)
}

func TestYaraBundle(t *testing.T) {
	client, fake := newTestClient(t, nil)
	bundle, meta, err := client.YaraBundle(context.Background(), []string{"indicators/22899145"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Rules != 2 || meta.Warnings != nil {
		t.Errorf("got %d rules, warnings %v", bundle.Rules, meta.Warnings)
	}
	if ids := fake.bodies["POST /api/v2/indicators/yara/bundle"]["ids"].([]any); len(ids) != 1 || ids[0] != "22899145" {
		t.Errorf("sent ids %v", ids)
	}

	_, _, err = client.YaraBundle(context.Background(), []string{"observables/1"}, nil, nil)
	wantCode(t, err, CodeUsage)
	_, _, err = client.YaraBundle(context.Background(), nil, nil, nil)
	wantCode(t, err, CodeUsage)
}

func TestTypes(t *testing.T) {
	client, _ := newTestClient(t, nil)
	types, _, err := client.Types(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(types["observables"]) != 33 || types["observables"][0] != "asn" {
		t.Errorf("got %v", types)
	}
}

func TestDFIQ(t *testing.T) {
	client, _ := newTestClient(t, map[string]route{
		"POST /api/v2/graph/search": {fixture: "dfiq_graph_search.json"},
	})
	ctx := context.Background()

	// Listing ranks scenarios before facets and questions, filters tags
	// ignoring case, and reports truncation.
	listed, meta, err := client.DFIQ(ctx, DFIQOptions{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].DFIQID != "S1091" || listed[1].DFIQID != "F1091" {
		t.Fatalf("listed %+v", listed)
	}
	if meta.Truncated == nil || meta.Truncated.Omitted != 2 {
		t.Errorf("truncated %+v, want 2 omitted", meta.Truncated)
	}

	tagged, _, err := client.DFIQ(ctx, DFIQOptions{Tags: []string{"cron"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(tagged) != 1 || tagged[0].DFIQID != "Q1091" || tagged[0].ApproachCount != 2 || tagged[0].Approaches != nil {
		t.Errorf("case-insensitive tag filter: %+v", tagged)
	}

	// Fetching by ref, DFIQ ID, UUID and bare key omits duplicate YAML by
	// default, and includes it with YAML: true.
	fetched, _, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{
		"dfiq/25530203", "q1091", "00000000-0000-4000-8000-000000003092", "25530203",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched) != 3 || fetched[0].DFIQID != "S1091" || fetched[0].YAML != "" || fetched[0].Facets != nil {
		t.Fatalf("fetched scenario (deduped bare key): %+v", fetched)
	}
	if fetched[1].DFIQID != "Q1091" || len(fetched[1].Approaches) != 2 || fetched[1].YAML != "" {
		t.Fatalf("fetched question: %+v", fetched[1])
	}
	if fetched[2].DFIQID != "Q1092" {
		t.Fatalf("fetched by UUID: %+v", fetched[2])
	}
	withYAML, _, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"dfiq/25530259"}, YAML: true})
	if err != nil || withYAML[0].YAML == "" {
		t.Errorf("with YAML: %+v, %v", withYAML, err)
	}

	// Facet and question roots expand cleanly under --tree and --full-tree.
	facetTree, _, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"F1091"}, FullTree: true})
	if err != nil || len(facetTree[0].Questions) != 2 || len(facetTree[0].Questions[0].Indicators) != 2 {
		t.Errorf("facet full tree: %+v, %v", facetTree, err)
	}
	qTree, _, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"Q1091"}, FullTree: true})
	if err != nil || len(qTree[0].Approaches) != 2 || len(qTree[0].Indicators) != 2 {
		t.Errorf("question full tree: %+v, %v", qTree, err)
	}

	// --tree walks scenario -> facet -> question as compact summaries.
	tree, meta, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"dfiq/25530203"}, Tree: true})
	if err != nil || meta.Truncated != nil {
		t.Fatalf("tree: %v, %+v", err, meta)
	}
	if len(tree[0].Facets) != 1 || tree[0].Facets[0].DFIQID != "F1091" || len(tree[0].Facets[0].Questions) != 2 {
		t.Fatalf("tree shape: %+v", tree[0])
	}
	if q := tree[0].Facets[0].Questions[0]; q.DFIQID != "Q1091" || q.ApproachCount != 2 || q.Approaches != nil || q.Indicators != nil {
		t.Errorf("outline question should not expand approaches or indicators: %+v", q)
	}

	// --full-tree expands approaches, steps and linked indicators, bounded by Limit.
	full, meta, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"dfiq/25530203"}, FullTree: true})
	if err != nil || meta.Truncated != nil {
		t.Fatalf("full tree: %v, %+v", err, meta)
	}
	q1 := full[0].Facets[0].Questions[0]
	if len(q1.Approaches) != 2 || len(q1.Approaches[0].Steps) != 1 || len(q1.Indicators) != 2 {
		t.Errorf("expanded Q1091: %+v", q1)
	}

	capped, meta, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"dfiq/25530203"}, FullTree: true, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(capped[0].Facets[0].Questions) != 1 || meta.Truncated == nil || meta.Truncated.Omitted != 1 {
		t.Errorf("capped full tree: questions=%d, truncated=%+v", len(capped[0].Facets[0].Questions), meta.Truncated)
	}

	// Usage and not-found checks.
	for _, bad := range []DFIQOptions{
		{Type: "playbook"},
		{Tree: true},
		{YAML: true},
		{IDs: []string{"S1091"}, Type: "scenario"},
		{IDs: []string{"S1091"}, Tree: true, YAML: true},
		{IDs: []string{"entities/45"}},
	} {
		_, _, err = client.DFIQ(ctx, bad)
		wantCode(t, err, CodeUsage)
	}
	_, _, err = client.DFIQ(ctx, DFIQOptions{IDs: []string{"Q9999"}})
	if e := wantCode(t, err, CodeNotFound); !strings.Contains(e.Hint, "--query") {
		t.Errorf("not-found hint should mention --query: %+v", e)
	}
}

func TestDFIQWarningsAndSearchApproach(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/api-token":
			w.Write([]byte(`{"access_token":"token"}`))
		case "/api/v2/search/":
			w.Write([]byte(`{"sections":[{"type":"dfiq","total":1,"results":[{"id":"9","root_type":"dfiq","type":"question","name":"Suspicious cron","dfiq_id":"Q1091","dfiq_tags":["Linux","Cron"],"description":"Check crontabs"}]}]}`))
		case "/api/v2/search/semantic":
			w.Write([]byte(`{"sections":[{"type":"dfiq","total":1,"results":[{"score":0.91,"matched":{"kind":"approach","approach":{"name":"Inspect cron tables with osquery"}},"object_summary":{"id":"9","root_type":"dfiq","type":"question","name":"Suspicious cron","description":"Check crontabs","tags":["Linux"]}}]}]}`))
		case "/api/v2/dfiq/1":
			w.Write([]byte(`{"id":"1","root_type":"dfiq","type":"scenario","name":"Huge","dfiq_id":"S1001"}`))
		case "/api/v2/graph/search":
			w.Write([]byte(`{"vertices":{},"paths":[],"total":600}`))
		case "/api/v2/dfiq/search":
			w.Write([]byte(`{"dfiq":[{"id":"9","root_type":"dfiq","type":"question","name":"Suspicious cron","dfiq_id":"Q1091","dfiq_tags":["Linux"]}],"total":1200}`))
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

	// Semantic approach name and keyword dfiq_id merge cleanly.
	found, _, err := client.Search(ctx, "cron", 0)
	if err != nil || len(found.Hits) != 1 {
		t.Fatalf("search: %+v, %v", found, err)
	}
	hit := found.Hits[0]
	if hit.Approach != "Inspect cron tables with osquery" || hit.DFIQID != "Q1091" || !reflect.DeepEqual(hit.FoundBy, []string{"semantic", "keyword"}) {
		t.Errorf("merged DFIQ hit: %+v", hit)
	}

	// Graph path cap under --tree emits a warning, not a misleading Truncated hint.
	_, meta, err := client.DFIQ(ctx, DFIQOptions{IDs: []string{"dfiq/1"}, Tree: true})
	if err != nil || meta.Truncated != nil || len(meta.Warnings) != 1 || !strings.Contains(meta.Warnings[0], "path cap") {
		t.Errorf("tree path cap meta: %+v, %v", meta, err)
	}

	// Tag filtering warns when the server holds more objects than the fetch slice.
	_, meta, err = client.DFIQ(ctx, DFIQOptions{Tags: []string{"linux"}})
	if err != nil || len(meta.Warnings) != 1 || !strings.Contains(meta.Warnings[0], "1200") {
		t.Errorf("tag fetch cap meta: %+v, %v", meta, err)
	}
}

func TestErrors(t *testing.T) {
	_, err := New(Config{APIKey: "key"})
	wantCode(t, err, CodeConfig)
	_, err = New(Config{URL: "yeti.example.com", APIKey: "key"})
	wantCode(t, err, CodeConfig)
	_, err = New(Config{URL: "https://yeti.example.com"})
	wantCode(t, err, CodeConfig)
	if _, err := New(Config{URL: "https://yeti.example.com", HTTPClient: &http.Client{}}); err != nil {
		t.Errorf("New with HTTPClient and no APIKey failed: %v", err)
	}

	wrong, err := New(Config{URL: "http://127.0.0.1:1", APIKey: "key"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = wrong.Types(context.Background())
	if e := wantCode(t, err, CodeUnreachable); !e.Retryable {
		t.Errorf("unreachable should be retryable: %+v", e)
	}

	server := httptest.NewServer(&fakeYeti{routes: recorded, bodies: map[string]map[string]any{}, calls: map[string]int{}})
	defer server.Close()
	badKey, _ := New(Config{URL: server.URL, APIKey: "wrong"})
	_, _, err = badKey.Types(context.Background())
	wantCode(t, err, CodeUnauthorized)

	failing, _ := newTestClient(t, map[string]route{"GET /api/v2/system/types": {status: 500}})
	_, _, err = failing.Types(context.Background())
	if e := wantCode(t, err, CodeServerError); !e.Retryable {
		t.Errorf("5xx should be retryable: %+v", e)
	}

	transportErr := &Error{Code: CodeUnauthorized, Message: "SSO ticket expired.", Hint: "Run gcert."}
	customErrClient, err := New(Config{
		URL:        server.URL,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, transportErr })},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = customErrClient.Types(context.Background())
	if got := wantCode(t, err, CodeUnauthorized); got != transportErr || err.Error() != transportErr.Error() {
		t.Errorf("got %#v (%q), want %#v passed through untouched", got, err.Error(), transportErr)
	}

	statusServer := func(status int) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte(`{"detail":"denied"}`))
		}))
		t.Cleanup(s.Close)
		return s
	}
	unauthServer := statusServer(http.StatusUnauthorized)
	noKey401, _ := New(Config{URL: unauthServer.URL, HTTPClient: unauthServer.Client()})
	_, _, err = noKey401.Types(context.Background())
	if e := wantCode(t, err, CodeUnauthorized); e.Message != "Yeti refused the request's credentials." || e.Hint != "" {
		t.Errorf("401 without APIKey or AuthHint: %+v", e)
	}
	hinted401, _ := New(Config{URL: unauthServer.URL, HTTPClient: unauthServer.Client(), AuthHint: "Run gcert."})
	_, _, err = hinted401.Types(context.Background())
	if e := wantCode(t, err, CodeUnauthorized); e.Hint != "Run gcert." {
		t.Errorf("401 with AuthHint: %+v", e)
	}

	forbidServer := statusServer(http.StatusForbidden)
	noKey403, _ := New(Config{URL: forbidServer.URL, HTTPClient: forbidServer.Client()})
	_, _, err = noKey403.Types(context.Background())
	if e := wantCode(t, err, CodeForbidden); e.Hint != "The authenticated Yeti user lacks the permission; ask a Yeti admin." {
		t.Errorf("403 without APIKey or AuthHint: %+v", e)
	}
	hinted403, _ := New(Config{URL: forbidServer.URL, HTTPClient: forbidServer.Client(), AuthHint: "Ask an admin to grant access."})
	_, _, err = hinted403.Types(context.Background())
	if e := wantCode(t, err, CodeForbidden); e.Hint != "Ask an admin to grant access." {
		t.Errorf("403 with AuthHint: %+v", e)
	}
}

func TestTimeoutPrecedence(t *testing.T) {
	var seenDeadline bool
	var remaining time.Duration
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"observables":[]}`))
	}))
	defer server.Close()

	base := &http.Client{
		Timeout: 10 * time.Second,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			seenDeadline = ok
			remaining = time.Until(deadline)
			return http.DefaultTransport.RoundTrip(r)
		}),
	}

	// Config.Timeout == 0 preserves HTTPClient.Timeout.
	c1, err := New(Config{URL: server.URL, HTTPClient: base})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c1.Types(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !seenDeadline || remaining < 5*time.Second || remaining > 11*time.Second {
		t.Errorf("expected ~10s deadline from HTTPClient.Timeout, got ok=%v remaining=%v", seenDeadline, remaining)
	}

	// Config.Timeout overrides HTTPClient.Timeout without mutating the caller's HTTPClient.
	c2, err := New(Config{URL: server.URL, HTTPClient: base, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c2.Types(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !seenDeadline || remaining <= 0 || remaining > 3*time.Second {
		t.Errorf("expected ~2s deadline from Config.Timeout, got ok=%v remaining=%v", seenDeadline, remaining)
	}
	if base.Timeout != 10*time.Second {
		t.Errorf("caller HTTPClient.Timeout was mutated to %v", base.Timeout)
	}
}
