package yeti

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/yeti-platform/goyeti/internal/api"
)

// DFIQStep is one collection, processing or analysis step in a DFIQ approach.
type DFIQStep struct {
	Name        string `json:"name"`
	Stage       string `json:"stage,omitempty"`
	Type        string `json:"type,omitempty"`
	Value       string `json:"value,omitempty"`
	Description string `json:"description,omitempty"`
}

// DFIQNotes lists what a DFIQ approach covers and leaves out.
type DFIQNotes struct {
	Covered    []string `json:"covered,omitempty"`
	NotCovered []string `json:"not_covered,omitempty"`
}

// DFIQApproach is one way to answer a DFIQ question.
type DFIQApproach struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Tags        []string   `json:"tags,omitempty"`
	References  []string   `json:"references,omitempty"`
	Notes       *DFIQNotes `json:"notes,omitempty"`
	Steps       []DFIQStep `json:"steps,omitempty"`
}

// DFIQNode is a DFIQ scenario, facet or question: as a list summary, a single
// object, an outline node (--tree), or an expanded playbook node (--full-tree).
type DFIQNode struct {
	Ref           string         `json:"ref"`
	DFIQID        string         `json:"dfiq_id,omitempty"`
	UUID          string         `json:"uuid,omitempty"`
	Type          string         `json:"type"`
	Name          string         `json:"name"`
	Tags          []string       `json:"tags,omitempty"`
	Description   string         `json:"description,omitempty"`
	ParentIDs     []string       `json:"parent_ids,omitempty"`
	ApproachCount int            `json:"approach_count,omitempty"`
	Approaches    []DFIQApproach `json:"approaches,omitempty"`
	Indicators    []Summary      `json:"indicators,omitempty"`
	YAML          string         `json:"yaml,omitempty"`
	Facets        []DFIQNode     `json:"facets,omitempty"`
	Questions     []DFIQNode     `json:"questions,omitempty"`
}

// DFIQOptions configures listing, fetching or expanding DFIQ objects.
type DFIQOptions struct {
	// IDs are DFIQ IDs (S1001, F1005, Q1020), UUIDs or dfiq/<id> references.
	// When empty, DFIQ lists matching objects.
	IDs []string
	// Query keeps objects whose name contains it, ignoring case, when listing.
	Query string
	// Type keeps one DFIQ type when listing: scenario, facet or question.
	Type string
	// Tags keeps objects that carry all of these DFIQ tags, ignoring case,
	// when listing.
	Tags []string
	// Tree walks scenario -> facet -> question below each requested object as
	// a compact outline of summaries.
	Tree bool
	// FullTree walks scenario -> facet -> question below each requested object
	// and expands each question's approaches, steps and linked indicators.
	FullTree bool
	// YAML includes each requested object's raw DFIQ YAML.
	YAML bool
	// Limit bounds listed objects (default 50, at most 200), or expanded
	// questions with FullTree (default 20, at most 100).
	Limit int
}

var (
	dfiqTypes   = map[string]int{"scenario": 0, "facet": 1, "question": 2}
	dfiqIDPat   = regexp.MustCompile(`(?i)^[SFQ][01]\d+$`)
	dfiqUUIDPat = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// DFIQ lists DFIQ objects when opts.IDs is empty, or fetches the requested
// DFIQ objects — optionally walking their scenario -> facet -> question
// hierarchy as an outline (Tree) or with approaches and linked indicators
// (FullTree).
func (c *Client) DFIQ(ctx context.Context, opts DFIQOptions) ([]DFIQNode, Meta, error) {
	ids := cleanList(opts.IDs)
	tags := cleanList(opts.Tags)
	typ := strings.ToLower(strings.TrimSpace(opts.Type))
	query := strings.TrimSpace(opts.Query)

	if typ != "" {
		if _, ok := dfiqTypes[typ]; !ok {
			return nil, Meta{}, usage(fmt.Sprintf("%q is not a DFIQ type.", opts.Type), "Use scenario, facet or question.")
		}
	}
	if len(ids) == 0 {
		if opts.Tree || opts.FullTree {
			return nil, Meta{}, usage("Tree expansion needs a DFIQ object to start from.",
				`Pass a DFIQ ID or reference, e.g. S1001 or dfiq/45; "yeti read dfiq --type scenario" lists the scenarios.`)
		}
		if opts.YAML {
			return nil, Meta{}, usage("--yaml needs one or more DFIQ objects.",
				"Pass DFIQ IDs or references, e.g. Q1020 or dfiq/45.")
		}
		return c.listDFIQ(ctx, query, typ, tags, clamp(opts.Limit, 50, 200))
	}
	if typ != "" || query != "" || len(tags) > 0 {
		return nil, Meta{}, usage("Filters (--type, --query, --tag) only apply when listing DFIQ objects.",
			"Omit the IDs to list matching DFIQ objects, or omit the filters to fetch specific ones.")
	}
	if opts.YAML && (opts.Tree || opts.FullTree) {
		return nil, Meta{}, usage("--yaml returns an object's own YAML, and can't be combined with --tree or --full-tree.",
			"Fetch the tree first, then pass --yaml for specific DFIQ IDs.")
	}

	roots, err := c.resolveDFIQ(ctx, ids)
	if err != nil {
		return nil, Meta{}, err
	}
	if !opts.Tree && !opts.FullTree {
		nodes := make([]DFIQNode, 0, len(roots))
		for _, obj := range roots {
			nodes = append(nodes, dfiqNodeOf(obj, true, opts.YAML))
		}
		return nodes, Meta{}, nil
	}

	full := opts.FullTree
	limit := clamp(opts.Limit, 20, 100)
	expanded, omitted := 0, 0
	var warnings []string
	nodes := make([]DFIQNode, 0, len(roots))
	for _, root := range roots {
		node, extraOmitted, warn, err := c.expandDFIQTree(ctx, root, full, limit, &expanded)
		if err != nil {
			return nil, Meta{}, err
		}
		omitted += extraOmitted
		if warn != "" {
			warnings = append(warnings, warn)
		}
		nodes = append(nodes, node)
	}
	meta := Meta{Warnings: warnings}
	if omitted > 0 {
		meta.Truncated = &Truncated{
			Omitted: omitted,
			Hint:    "Questions were left out: raise the limit, or use --tree to see every question first and fetch the ones you need by ID.",
		}
	}
	return nodes, meta, nil
}

func (c *Client) listDFIQ(ctx context.Context, nameQuery, typ string, tags []string, limit int) ([]DFIQNode, Meta, error) {
	q := map[string]any{}
	if nameQuery != "" {
		q["name"] = nameQuery
	}
	// DFIQ tags are mixed-case strings in Yeti and /dfiq/search matches them
	// case-sensitively, while ASCII sorting puts F and Q ahead of S. Fetching
	// the catalog slice lets us filter tags ignoring case and rank scenarios
	// first.
	resp, err := c.api.DFIQSearch(ctx, q, typ, 1000)
	if err != nil {
		return nil, Meta{}, c.wrap(err, "")
	}
	nodes := []DFIQNode{}
	for _, obj := range resp.DFIQ {
		if !hasAllTagsFold(obj["dfiq_tags"], tags) {
			continue
		}
		nodes = append(nodes, dfiqSummaryOf(obj, true))
	}
	slices.SortFunc(nodes, compareDFIQNodes)
	var meta Meta
	total := len(nodes)
	if len(tags) == 0 && resp.Total > total {
		total = resp.Total
	} else if len(tags) > 0 && resp.Total > len(resp.DFIQ) {
		meta.Warnings = append(meta.Warnings, fmt.Sprintf(
			"Only the first %d of %d DFIQ objects were checked for tags; narrow with --type or --query.",
			len(resp.DFIQ), resp.Total))
	}
	if len(nodes) > limit {
		nodes = nodes[:limit]
	}
	if omitted := total - len(nodes); omitted > 0 {
		meta.Truncated = &Truncated{
			Omitted: omitted,
			Hint:    "Raise the limit, or narrow with --type, --query or --tag.",
		}
	}
	return nodes, meta, nil
}

func (c *Client) resolveDFIQ(ctx context.Context, targets []string) ([]api.Object, error) {
	type lookupKind int
	const (
		byKey lookupKind = iota
		byDFIQID
		byUUID
	)
	type entry struct {
		raw  string
		norm string
		kind lookupKind
	}
	entries := make([]entry, 0, len(targets))
	seen := map[string]bool{}
	var dfiqIDs, uuids []string

	for _, t := range targets {
		var e entry
		switch {
		case strings.Contains(t, "/"):
			col, id, err := parseRef(t)
			if err != nil {
				return nil, err
			}
			if col != "dfiq" {
				return nil, usage(fmt.Sprintf("%s is not a DFIQ object.", t),
					"Pass a DFIQ reference (dfiq/<id>) or DFIQ ID (e.g. S1001, F1005, Q1020).")
			}
			e = entry{raw: t, norm: id, kind: byKey}
		case dfiqIDPat.MatchString(t):
			norm := strings.ToUpper(t)
			e = entry{raw: t, norm: norm, kind: byDFIQID}
		case dfiqUUIDPat.MatchString(t):
			norm := strings.ToLower(t)
			e = entry{raw: t, norm: norm, kind: byUUID}
		default:
			e = entry{raw: t, norm: t, kind: byKey}
		}
		dedupKey := fmt.Sprintf("%d:%s", e.kind, e.norm)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		entries = append(entries, e)
		switch e.kind {
		case byDFIQID:
			dfiqIDs = append(dfiqIDs, e.norm)
		case byUUID:
			uuids = append(uuids, e.norm)
		}
	}

	const notFoundHint = `Pass a DFIQ ID (e.g. S1001, F1005, Q1020), UUID or reference (dfiq/<id>); "yeti read dfiq" lists them, or search by name with "yeti read dfiq --query <text>".`
	foundByDFIQID := map[string]api.Object{}
	if len(dfiqIDs) > 0 {
		resp, err := c.api.DFIQSearch(ctx, map[string]any{"dfiq_id__in": dfiqIDs}, "", len(dfiqIDs)+10)
		if err != nil {
			return nil, c.wrap(err, "")
		}
		for _, obj := range resp.DFIQ {
			foundByDFIQID[strings.ToUpper(str(obj["dfiq_id"]))] = obj
		}
	}
	foundByUUID := map[string]api.Object{}
	if len(uuids) > 0 {
		resp, err := c.api.DFIQSearch(ctx, map[string]any{"uuid__in": uuids}, "", len(uuids)+10)
		if err != nil {
			return nil, c.wrap(err, "")
		}
		for _, obj := range resp.DFIQ {
			foundByUUID[strings.ToLower(str(obj["uuid"]))] = obj
		}
	}

	out := make([]api.Object, 0, len(entries))
	for _, e := range entries {
		switch e.kind {
		case byKey:
			obj, err := c.api.Get(ctx, "dfiq", e.norm)
			if isNotFound(err) {
				return nil, &Error{Code: CodeNotFound, Message: fmt.Sprintf("No DFIQ object exists at %q.", e.raw), Hint: notFoundHint}
			}
			if err != nil {
				return nil, c.wrap(err, notFoundHint)
			}
			out = append(out, obj)
		case byDFIQID:
			obj, ok := foundByDFIQID[e.norm]
			if !ok {
				return nil, &Error{Code: CodeNotFound, Message: fmt.Sprintf("No DFIQ object has ID %q.", e.raw), Hint: notFoundHint}
			}
			out = append(out, obj)
		case byUUID:
			obj, ok := foundByUUID[e.norm]
			if !ok {
				return nil, &Error{Code: CodeNotFound, Message: fmt.Sprintf("No DFIQ object has UUID %q.", e.raw), Hint: notFoundHint}
			}
			out = append(out, obj)
		}
	}
	return out, nil
}

func (c *Client) expandDFIQTree(ctx context.Context, root api.Object, full bool, limit int, expanded *int) (DFIQNode, int, string, error) {
	rootRef := ref(root)
	rootType := str(root["type"])

	maxHops := 0
	var linkTypes []string
	count := 500
	switch rootType {
	case "scenario":
		maxHops = 2
		linkTypes = []string{"facet", "question"}
		if full {
			maxHops = 3
			linkTypes = []string{"facet", "question", "artifact", "query"}
			count = 1000
		}
	case "facet":
		maxHops = 1
		linkTypes = []string{"question"}
		if full {
			maxHops = 2
			linkTypes = []string{"question", "artifact", "query"}
			count = 1000
		}
	case "question":
		if full {
			maxHops = 1
			linkTypes = []string{"artifact", "query"}
		}
	}

	children := map[string][]string{}
	vertices := map[string]api.Object{rootRef: root}
	omitted := 0
	var warning string

	if maxHops > 0 {
		resp, err := c.api.GraphSearch(ctx, api.GraphSearchRequest{
			Source: rootRef, Graph: "links", Direction: "outbound",
			MinHops: 1, MaxHops: maxHops, LinkTypes: linkTypes, TargetTypes: []string{}, Count: count,
		})
		if err != nil {
			return DFIQNode{}, 0, "", c.wrap(err, "")
		}
		for k, v := range resp.Vertices {
			vertices[k] = v
		}
		seenEdge := map[string]bool{}
		for _, path := range resp.Paths {
			for _, edge := range path {
				key := edge.Source + "->" + edge.Target
				if !seenEdge[key] {
					seenEdge[key] = true
					children[edge.Source] = append(children[edge.Source], edge.Target)
				}
			}
		}
		if resp.Total > len(resp.Paths) {
			warning = fmt.Sprintf(
				"Graph walk under %s hit its path cap (%d of %d paths returned); inspect individual facets with --tree.",
				rootRef, len(resp.Paths), resp.Total)
		}
	}

	buildQuestion := func(qObj api.Object, isRoot bool) (DFIQNode, bool) {
		if !full {
			node := dfiqSummaryOf(qObj, isRoot)
			if isRoot {
				node.Description = strings.TrimSpace(str(qObj["description"]))
			}
			return node, true
		}
		if *expanded >= limit {
			omitted++
			return DFIQNode{}, false
		}
		*expanded++
		node := dfiqNodeOf(qObj, isRoot, false)
		qRef := ref(qObj)
		for _, target := range children[qRef] {
			if strings.HasPrefix(target, "indicators/") {
				if ind, ok := vertices[target]; ok {
					node.Indicators = append(node.Indicators, summarize(ind))
				}
			}
		}
		slices.SortFunc(node.Indicators, func(a, b Summary) int {
			if c := strings.Compare(a.Type, b.Type); c != 0 {
				return c
			}
			if c := strings.Compare(a.Name, b.Name); c != 0 {
				return c
			}
			return strings.Compare(a.Ref, b.Ref)
		})
		return node, true
	}

	buildQuestionsUnder := func(parentRef string) []DFIQNode {
		var raw []api.Object
		for _, target := range children[parentRef] {
			if obj, ok := vertices[target]; ok && str(obj["root_type"]) == "dfiq" && str(obj["type"]) == "question" {
				raw = append(raw, obj)
			}
		}
		slices.SortFunc(raw, compareDFIQObjects)
		var out []DFIQNode
		for _, qObj := range raw {
			if qNode, ok := buildQuestion(qObj, false); ok {
				out = append(out, qNode)
			}
		}
		return out
	}

	switch rootType {
	case "question":
		node, ok := buildQuestion(root, true)
		if !ok {
			// A question explicitly requested at the root is returned as a
			// summary if a preceding root already exhausted the budget.
			node = dfiqSummaryOf(root, true)
		}
		return node, omitted, warning, nil
	case "facet":
		node := dfiqSummaryOf(root, true)
		node.Description = strings.TrimSpace(str(root["description"]))
		node.Questions = buildQuestionsUnder(rootRef)
		return node, omitted, warning, nil
	default: // scenario
		node := dfiqSummaryOf(root, true)
		node.Description = strings.TrimSpace(str(root["description"]))
		var rawFacets []api.Object
		for _, target := range children[rootRef] {
			if obj, ok := vertices[target]; ok && str(obj["root_type"]) == "dfiq" && str(obj["type"]) == "facet" {
				rawFacets = append(rawFacets, obj)
			}
		}
		slices.SortFunc(rawFacets, compareDFIQObjects)
		for _, fObj := range rawFacets {
			fNode := dfiqSummaryOf(fObj, false)
			fNode.Questions = buildQuestionsUnder(ref(fObj))
			node.Facets = append(node.Facets, fNode)
		}
		node.Questions = buildQuestionsUnder(rootRef)
		return node, omitted, warning, nil
	}
}

func dfiqSummaryOf(obj api.Object, keepParents bool) DFIQNode {
	approaches, _ := obj["approaches"].([]any)
	var parents []string
	if keepParents {
		parents = stringSlice(obj["parent_ids"])
	}
	return DFIQNode{
		Ref:           ref(obj),
		DFIQID:        str(obj["dfiq_id"]),
		Type:          str(obj["type"]),
		Name:          str(obj["name"]),
		Tags:          tagNames(obj["dfiq_tags"]),
		Description:   shorten(str(obj["description"])),
		ParentIDs:     parents,
		ApproachCount: len(approaches),
	}
}

func dfiqNodeOf(obj api.Object, keepParents, includeYAML bool) DFIQNode {
	var parents []string
	if keepParents {
		parents = stringSlice(obj["parent_ids"])
	}
	node := DFIQNode{
		Ref:         ref(obj),
		DFIQID:      str(obj["dfiq_id"]),
		UUID:        str(obj["uuid"]),
		Type:        str(obj["type"]),
		Name:        str(obj["name"]),
		Tags:        tagNames(obj["dfiq_tags"]),
		Description: strings.TrimSpace(str(obj["description"])),
		ParentIDs:   parents,
		Approaches:  parseApproaches(obj["approaches"]),
	}
	if includeYAML {
		node.YAML = str(obj["dfiq_yaml"])
	}
	return node
}

func parseApproaches(v any) []DFIQApproach {
	items, _ := v.([]any)
	if len(items) == 0 {
		return nil
	}
	out := make([]DFIQApproach, 0, len(items))
	for _, raw := range items {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		a := DFIQApproach{
			Name:        str(m["name"]),
			Description: strings.TrimSpace(str(m["description"])),
			Tags:        stringSlice(m["tags"]),
			References:  stringSlice(m["references"]),
		}
		if notesMap, ok := m["notes"].(map[string]any); ok {
			covered := stringSlice(notesMap["covered"])
			notCovered := stringSlice(notesMap["not_covered"])
			if len(covered) > 0 || len(notCovered) > 0 {
				a.Notes = &DFIQNotes{Covered: covered, NotCovered: notCovered}
			}
		}
		if steps, ok := m["steps"].([]any); ok {
			for _, rs := range steps {
				sm, ok := rs.(map[string]any)
				if !ok {
					continue
				}
				a.Steps = append(a.Steps, DFIQStep{
					Name:        str(sm["name"]),
					Stage:       str(sm["stage"]),
					Type:        str(sm["type"]),
					Value:       str(sm["value"]),
					Description: strings.TrimSpace(str(sm["description"])),
				})
			}
		}
		out = append(out, a)
	}
	return out
}

func stringSlice(v any) []string {
	items, _ := v.([]any)
	var out []string
	for _, item := range items {
		if s := strings.TrimSpace(str(item)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cleanList(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func hasAllTagsFold(raw any, wanted []string) bool {
	if len(wanted) == 0 {
		return true
	}
	have := stringSlice(raw)
	for _, w := range wanted {
		matched := false
		for _, h := range have {
			if strings.EqualFold(h, w) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func compareDFIQNodes(a, b DFIQNode) int {
	if ra, rb := dfiqTypes[a.Type], dfiqTypes[b.Type]; ra != rb {
		return ra - rb
	}
	return compareDFIQOrder(a.DFIQID, a.Name, a.Ref, b.DFIQID, b.Name, b.Ref)
}

func compareDFIQObjects(a, b api.Object) int {
	return compareDFIQOrder(str(a["dfiq_id"]), str(a["name"]), ref(a), str(b["dfiq_id"]), str(b["name"]), ref(b))
}

func compareDFIQOrder(idA, nameA, refA, idB, nameB, refB string) int {
	if (idA == "") != (idB == "") {
		if idA == "" {
			return 1
		}
		return -1
	}
	if c := strings.Compare(idA, idB); c != 0 {
		return c
	}
	if c := strings.Compare(nameA, nameB); c != 0 {
		return c
	}
	return strings.Compare(refA, refB)
}
