// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package adxdashboard

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/google/uuid"
)

// idNamespace makes every generated id a pure function of the asset names, so a
// regenerated file diffs cleanly and the server keeps tile, query and parameter
// ids stable across updates. Changing it re-ids the whole dashboard.
var idNamespace = uuid.MustParse("6f1a2c1e-6f0e-4c52-9d6e-3f2b8a7c1d10")

func uid(parts ...string) string {
	return uuid.NewSHA1(idNamespace, []byte(strings.Join(parts, "/"))).String()
}

// Document builds the schema-52 dashboard document and validates it against the
// published schema.
func (s *Spec) Document() (map[string]any, error) {
	doc := s.build()
	if err := Validate(doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// Marshal encodes a document the way it is committed: indented, UTF-8, and
// without HTML escaping (KQL is full of < and >).
func Marshal(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Spec) build() map[string]any {
	dsID := uid("datasource", "hcp-dev-us-2")
	inline := map[string]any{"kind": "inline", "dataSourceId": dsID}
	pageIDs := map[string]string{}
	pageList := make([]any, 0, len(s.Pages))
	for _, p := range s.Pages {
		pageIDs[p.ID] = uid("page", p.ID)
		pageList = append(pageList, map[string]any{"id": pageIDs[p.ID], "name": p.Title})
	}
	paramIDs := map[string]string{}
	names := map[string]bool{}
	baseText := map[string]string{}
	for _, p := range s.Params {
		paramIDs[p.VariableName] = uid("param", p.VariableName)
		names[p.VariableName] = true
	}
	for _, b := range s.Bases {
		baseText[b.Name] = b.Text
		names[b.Name] = true
	}

	// usedVariables must list every parameter AND base query the text depends on,
	// transitively: the UI only substitutes base queries that are listed.
	used := func(text string) []string {
		out, seen := []string{}, map[string]bool{}
		queue := wordRE.FindAllString(text, -1)
		for len(queue) > 0 {
			w := queue[0]
			queue = queue[1:]
			if !names[w] || seen[w] {
				continue
			}
			seen[w] = true
			out = append(out, w)
			if t, ok := baseText[w]; ok {
				queue = append(queue, wordRE.FindAllString(t, -1)...)
			}
		}
		slices.Sort(out)
		return out
	}

	queries := []any{}
	query := func(id, text string) map[string]any {
		queries = append(queries, map[string]any{"id": id, "dataSource": inline, "usedVariables": used(text), "text": text})
		return map[string]any{"queryId": id}
	}

	baseDefs := []any{}
	for _, b := range s.Bases {
		qid := uid("query", "base", b.Name)
		query(qid, b.Text)
		baseDefs = append(baseDefs, map[string]any{"id": uid("base", b.Name), "variableName": b.Name, "queryId": qid})
	}

	var rangeEnd string
	for _, p := range s.Params {
		if p.Kind == KindTimeRangeEnd {
			rangeEnd = p.VariableName
		}
	}
	parameters := []any{}
	for _, p := range s.Params {
		if p.Kind == KindTimeRangeEnd {
			continue // paired with the start parameter
		}
		pageRefs := make([]any, 0, len(p.Pages))
		for _, id := range p.Pages {
			pageRefs = append(pageRefs, pageIDs[id])
		}
		display := cmpOr(p.DisplayName, p.VariableName)
		out := map[string]any{
			"id": paramIDs[p.VariableName], "displayName": display, "description": cmpOr(p.Note, display),
			"showOnPages": map[string]any{"kind": "selection", "pageIds": pageRefs},
		}
		scalar := func(selection string) {
			out["kind"], out["variableName"], out["selectionType"] = "string", p.VariableName, selection
		}
		staticValues := func() map[string]any {
			values := []any{}
			for _, v := range p.Values {
				values = append(values, map[string]any{"value": v, "displayText": v})
			}
			return map[string]any{"kind": "static", "values": values}
		}
		// "All" (allIsNull) injects dynamic(null); a no-selection default makes the UI block every tile.
		multi := func(source map[string]any) {
			scalar("array")
			out["includeAllOption"], out["allIsNull"] = true, true
			out["defaultValue"] = map[string]any{"kind": "all"}
			out["dataSource"] = source
		}
		switch p.Kind {
		case KindTimeRangeStart:
			out["kind"], out["displayName"], out["description"] = "duration", "Time range", "UTC time range (clamped to the data floor)"
			out["beginVariableName"], out["endVariableName"] = p.VariableName, rangeEnd
			out["defaultValue"] = map[string]any{"kind": "dynamic", "count": s.TimeRangeDays, "unit": "days"}
		case KindDatetimeQuery:
			ref := query(uid("query", "param", p.VariableName), p.Query)
			out["kind"], out["variableName"], out["selectionType"], out["includeAllOption"] = "datetime", p.VariableName, "scalar", false
			out["defaultValue"] = map[string]any{"kind": "query-result"}
			out["dataSource"] = map[string]any{"kind": "query", "queryRef": withKind(ref), "columns": map[string]any{"value": "d"}}
		case KindStringMultiFix:
			multi(staticValues())
		case KindStringMultiQry:
			ref := query(uid("query", "param", p.VariableName), p.Query)
			multi(map[string]any{"kind": "query", "autoReset": true, "queryRef": withKind(ref),
				"columns": map[string]any{"value": p.Column, "label": cmpOr(p.LabelColumn, p.Column)}})
		case KindStringSingleFix:
			scalar("scalar")
			out["includeAllOption"] = false
			var def string
			_ = json.Unmarshal([]byte(p.HarnessDefault), &def) // a JSON string literal doubles as a KQL literal
			out["defaultValue"] = map[string]any{"kind": "value", "value": def}
			out["dataSource"] = staticValues()
		case KindStringFreetext:
			scalar("freetext")
			out["defaultValue"] = map[string]any{"kind": "value", "value": ""}
		}
		parameters = append(parameters, out)
	}

	tiles := []any{}
	for _, p := range s.Pages {
		tiles = append(tiles, map[string]any{
			"id": uid("tile", p.ID, "info"), "title": "About this page", "hideTitle": true,
			"layout": Layout{0, 0, 12, 6}, "pageId": pageIDs[p.ID], "visualType": "markdownCard", "visualOptions": map[string]any{},
			"markdownText": p.Info + "\n\n" + s.Notice,
		})
		for _, t := range p.Tiles {
			tile := map[string]any{"id": uid("tile", p.ID, t.ID), "title": t.Title, "layout": t.Layout, "pageId": pageIDs[p.ID], "visualType": t.VisualType}
			if t.HideTitle {
				tile["hideTitle"] = true
			}
			vo := map[string]any{}
			for k, v := range t.VisualOptions {
				vo[k] = v
			}
			tile["visualOptions"] = vo
			if t.VisualType == "markdownCard" {
				tile["markdownText"] = t.MarkdownText
				tiles = append(tiles, tile)
				continue
			}
			tile["queryRef"] = withKind(query(uid("query", "tile", p.ID, t.ID), t.KQL))
			if len(t.RenderLinks) > 0 {
				vo["table__enableRenderLinks"] = true
				links := []any{}
				for _, l := range t.RenderLinks {
					link := map[string]any{"urlColumn": l.URLColumn, "disabled": false}
					if l.DisplayColumn != "" {
						link["displayColumn"] = l.DisplayColumn
					}
					links = append(links, link)
				}
				vo["table__renderLinks"] = links
			}
			if len(t.ColorRules) > 0 {
				vo["colorRulesDisabled"] = false
				rules := []any{}
				for _, r := range t.ColorRules {
					rules = append(rules, map[string]any{
						"id": uid("colorrule", p.ID, t.ID, r.Name), "ruleName": r.Name, "applyTo": "rows", "visualType": t.VisualType,
						"ruleType": "colorByCondition", "chainingOperator": "and", "colorStyle": "light", "applyToColumn": nil,
						"conditions": []any{map[string]any{"column": r.Column, "operator": r.Operator, "values": []any{r.Value}}},
						"color":      r.Color, "tag": "", "icon": nil, "hideText": false,
					})
				}
				vo["colorRules"] = rules
			}
			if len(t.CrossFilter) > 0 {
				vo["crossFilterDisabled"] = false
				filters := []any{}
				for _, c := range t.CrossFilter {
					// "column": a "point" interaction removes the context menu.
					filters = append(filters, map[string]any{"interaction": "column", "property": c.Column, "parameterId": paramIDs[c.Parameter]})
				}
				vo["crossFilter"] = filters
			}
			if len(t.Drillthrough) > 0 {
				vo["drillthroughDisabled"] = false
				drills := []any{}
				for _, d := range t.Drillthrough {
					pairs := []any{}
					for _, q := range d.Pairs {
						pairs = append(pairs, map[string]any{"property": q.Column, "parameterId": paramIDs[q.Parameter]})
					}
					drills = append(drills, map[string]any{"pairs": pairs, "destinationPages": []any{pageIDs[d.ToPage]}})
				}
				vo["drillthrough"] = drills
			}
			tiles = append(tiles, tile)
		}
	}

	return map[string]any{
		"$schema":        "https://dataexplorer.azure.com/static/d/schema/52/dashboard.json",
		"schema_version": "52",
		"id":             uid("dashboard", "ci-health-adx"),
		"title":          s.Title,
		"autoRefresh":    map[string]any{"enabled": false, "defaultInterval": "15m", "minInterval": "5m"},
		"baseQueries":    baseDefs,
		"dataSources": []any{map[string]any{
			"kind": "manual-kusto", "id": dsID, "scopeId": "kusto", "name": s.DataSource.Name, "clusterUri": s.DataSource.ClusterURI, "database": s.DataSource.Database,
		}},
		"pages":      pageList,
		"tiles":      tiles,
		"parameters": parameters,
		"queries":    queries,
	}
}

func withKind(ref map[string]any) map[string]any {
	ref["kind"] = "query"
	return ref
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
