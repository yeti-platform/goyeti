package yeti

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/yeti-platform/goyeti/internal/api"
)

// AddDFIQOptions configures adding DFIQ YAML documents.
type AddDFIQOptions struct {
	// ExtractIndicators tells Yeti to create and link Query and
	// ForensicArtifact indicators from question approaches.
	ExtractIndicators bool
	DryRun            bool
}

type dfiqDraft struct {
	yaml   string
	typ    string
	name   string
	dfiqID string
	uuid   string
	item   string
}

// AddDFIQ creates DFIQ objects from YAML documents unless they already exist.
// Inputs are ordered scenarios -> facets -> questions so multi-object trees
// don't fail on missing parents. Documents without a uuid receive a client-side
// UUIDv4 so they work on Yeti releases before uuid generation landed upstream.
func (c *Client) AddDFIQ(ctx context.Context, yamls []string, opts AddDFIQOptions) (*Changes, Meta, error) {
	var drafts []dfiqDraft
	for i, raw := range yamls {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		h := parseDFIQYAMLHeader(raw)
		item := firstSet(h.dfiqID, h.name, fmt.Sprintf("item #%d", i+1))
		drafts = append(drafts, dfiqDraft{
			yaml:   raw,
			typ:    strings.ToLower(h.typ),
			name:   h.name,
			dfiqID: h.dfiqID,
			uuid:   h.uuid,
			item:   item,
		})
	}
	if len(drafts) == 0 {
		return nil, Meta{}, usage("No DFIQ YAML was given.", "Pass one or more DFIQ YAML files or documents.")
	}

	// Sort parents before children while preserving caller order within a type.
	slices.SortStableFunc(drafts, func(a, b dfiqDraft) int {
		return dfiqTypeRank(a.typ) - dfiqTypeRank(b.typ)
	})

	// Batch-check existing objects by DFIQ ID and UUID from the view, falling
	// back to a direct collection lookup by (type, name) to avoid ArangoSearch
	// view lag right after a write.
	var wantIDs, wantUUIDs []string
	for _, d := range drafts {
		if d.dfiqID != "" {
			wantIDs = append(wantIDs, d.dfiqID)
		}
		if d.uuid != "" {
			wantUUIDs = append(wantUUIDs, d.uuid)
		}
	}
	existingByID := map[string]api.Object{}
	if len(wantIDs) > 0 {
		resp, err := c.api.DFIQSearch(ctx, map[string]any{"dfiq_id__in": wantIDs}, "", len(wantIDs)+10)
		if err != nil {
			return nil, Meta{}, c.wrap(err, "")
		}
		for _, obj := range resp.DFIQ {
			existingByID[strings.ToUpper(str(obj["dfiq_id"]))] = obj
		}
	}
	existingByUUID := map[string]api.Object{}
	if len(wantUUIDs) > 0 {
		resp, err := c.api.DFIQSearch(ctx, map[string]any{"uuid__in": wantUUIDs}, "", len(wantUUIDs)+10)
		if err != nil {
			return nil, Meta{}, c.wrap(err, "")
		}
		for _, obj := range resp.DFIQ {
			existingByUUID[strings.ToLower(str(obj["uuid"]))] = obj
		}
	}

	result := &Changes{DryRun: opts.DryRun}
	for _, d := range drafts {
		var existing api.Object
		if d.dfiqID != "" {
			existing = existingByID[strings.ToUpper(d.dfiqID)]
		}
		if existing == nil && d.uuid != "" {
			existing = existingByUUID[strings.ToLower(d.uuid)]
		}
		if existing == nil && d.name != "" && dfiqTypeRank(d.typ) < 3 {
			found, err := c.api.FindByName(ctx, "dfiq", d.name, d.typ)
			if err != nil {
				result.add(c.failed(d.item, err))
				continue
			}
			existing = found
		}
		if existing != nil {
			result.add(Change{
				Item:   d.item,
				Ref:    ref(existing),
				Type:   str(existing["type"]),
				Name:   str(existing["name"]),
				Action: ActionExists,
			})
			continue
		}

		prepared := d.yaml
		if d.uuid == "" {
			prepared = injectDFIQUUID(prepared, newUUIDv4())
		}

		if opts.DryRun {
			v, err := c.api.ValidateDFIQ(ctx, prepared, true)
			if err != nil {
				result.add(c.failed(d.item, err))
				continue
			}
			if !v.Valid {
				result.add(Change{
					Item:   d.item,
					Type:   d.typ,
					Name:   d.name,
					Action: ActionFailed,
					Error: &Error{
						Code:    CodeInvalidRequest,
						Message: formatDFIQValidationError(v.Error),
						Hint:    "Fix the DFIQ YAML fields (name, type, id, dfiq_version, and parent_ids for facets/questions) and try again.",
					},
				})
				continue
			}
			result.add(Change{Item: d.item, Type: d.typ, Name: d.name, Action: ActionCreated})
			continue
		}

		created, err := c.api.CreateDFIQ(ctx, prepared, opts.ExtractIndicators)
		if err != nil {
			result.add(c.failed(d.item, err))
			continue
		}
		if id := str(created["dfiq_id"]); id != "" {
			existingByID[strings.ToUpper(id)] = created
		}
		if u := str(created["uuid"]); u != "" {
			existingByUUID[strings.ToLower(u)] = created
		}
		result.add(Change{
			Item:   d.item,
			Ref:    ref(created),
			Type:   str(created["type"]),
			Name:   str(created["name"]),
			Action: ActionCreated,
		})
	}
	return result, result.meta(), nil
}

func dfiqTypeRank(typ string) int {
	if rank, ok := dfiqTypes[typ]; ok {
		return rank
	}
	return 3
}

type dfiqHeader struct {
	typ    string
	name   string
	dfiqID string
	uuid   string
}

// parseDFIQYAMLHeader reads the top-level type, name, id and uuid scalars from
// a DFIQ YAML (or JSON) document without re-marshaling it.
func parseDFIQYAMLHeader(doc string) dfiqHeader {
	trimmed := strings.TrimSpace(doc)
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			return dfiqHeader{
				typ:    str(obj["type"]),
				name:   str(obj["name"]),
				dfiqID: str(obj["id"]),
				uuid:   str(obj["uuid"]),
			}
		}
	}
	var h dfiqHeader
	for _, rawLine := range strings.Split(doc, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if strings.HasPrefix(line, "#") || line == "---" || line == "..." {
			continue
		}
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val := strings.TrimSpace(rest)
		if strings.HasPrefix(val, "|") || strings.HasPrefix(val, ">") {
			continue
		}
		val = unquoteYAMLScalar(val)
		switch strings.TrimSpace(key) {
		case "type":
			h.typ = val
		case "name":
			h.name = val
		case "id":
			h.dfiqID = val
		case "uuid":
			h.uuid = val
		}
	}
	return h
}

func unquoteYAMLScalar(s string) string {
	if s == "" || s == "null" || s == "~" || s == "Null" || s == "NULL" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' {
		if end := strings.IndexByte(s[1:], '"'); end >= 0 {
			if unquoted, err := strconv.Unquote(s[:end+2]); err == nil {
				return unquoted
			}
		}
	}
	if len(s) >= 2 && s[0] == '\'' {
		if end := strings.IndexByte(s[1:], '\''); end >= 0 {
			return strings.ReplaceAll(s[1:end+1], "''", "'")
		}
	}
	if idx := strings.Index(s, " #"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

// injectDFIQUUID adds a top-level uuid line to a YAML (or JSON) document whose
// uuid is missing or empty, preserving all other content and formatting.
func injectDFIQUUID(doc, id string) string {
	trimmed := strings.TrimSpace(doc)
	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(trimmed), &obj) == nil {
			obj["uuid"] = id
			if out, err := json.Marshal(obj); err == nil {
				return string(out)
			}
		}
	}
	lines := strings.Split(doc, "\n")
	for i, rawLine := range lines {
		line := strings.TrimRight(rawLine, "\r")
		if len(line) > 0 && line[0] != ' ' && line[0] != '\t' {
			if key, _, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "uuid" {
				lines[i] = "uuid: " + id
				return strings.Join(lines, "\n")
			}
		}
	}
	// Insert right after a leading "---" document marker if present.
	for i, rawLine := range lines {
		t := strings.TrimSpace(rawLine)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		if t == "---" {
			out := make([]string, 0, len(lines)+1)
			out = append(out, lines[:i+1]...)
			out = append(out, "uuid: "+id)
			out = append(out, lines[i+1:]...)
			return strings.Join(out, "\n")
		}
		break
	}
	return "uuid: " + id + "\n" + doc
}

func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func formatDFIQValidationError(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "Invalid DFIQ YAML."
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && text != "" {
		return text
	}
	var fields []struct {
		Field string `json:"field"`
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &fields) == nil && len(fields) > 0 {
		parts := make([]string, 0, len(fields))
		for _, f := range fields {
			if f.Field != "" {
				parts = append(parts, f.Field+": "+f.Error)
			} else {
				parts = append(parts, f.Error)
			}
		}
		return strings.Join(parts, "; ")
	}
	return string(raw)
}
