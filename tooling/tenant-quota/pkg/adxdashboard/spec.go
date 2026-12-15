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

// Package adxdashboard renders an Azure Data Explorer dashboard (schema 52)
// from a directory of KQL, manifests and parameters, validates it against the
// published schema, and updates an existing dashboard through the (unsupported)
// dashboards.kusto.windows.net API.
package adxdashboard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Spec is a dashboard definition with every referenced file already read.
//
// Layout of the asset directory:
//
//	spec.json              title, data source, data floor, base query order, page order
//	params.json            dashboard parameters
//	notice.md              footer appended to every page's info panel
//	base/<file>.kql        base queries
//	kql/<page>/info.md     page description
//	kql/<page>/manifest.json   tiles of the page
//	kql/<page>/<tile>.kql  query of each non-markdown tile
//
// The text {{DATA_FLOOR}} in any KQL or markdown is replaced by spec.json's
// dataFloor.
type Spec struct {
	Title         string
	DataSource    DataSource
	DataFloor     string
	TimeRangeDays int
	Notice        string
	Files         []string // every asset file read, for orphan checks
	Bases         []BaseQuery
	Params        []Param
	Pages         []Page
}

// DataSource is the single Kusto database every query runs against.
type DataSource struct {
	Name       string `json:"name"`
	ClusterURI string `json:"clusterUri"`
	Database   string `json:"database"`
}

// BaseQuery is a named query other queries can reference by name.
type BaseQuery struct {
	Name string
	Text string
}

// Page is one dashboard page.
type Page struct {
	ID    string
	Title string
	Info  string
	Tiles []Tile
}

// Parameter kinds understood by Build.
const (
	KindTimeRangeStart  = "timerange-start"
	KindTimeRangeEnd    = "timerange-end"
	KindDatetimeQuery   = "datetime-single-query"
	KindStringMultiFix  = "string-multi-fixed"
	KindStringMultiQry  = "string-multi-query"
	KindStringSingleFix = "string-single-fixed"
	KindStringFreetext  = "string-freetext"
)

// Param is a dashboard parameter. HarnessDefault is the KQL literal used when a
// query is run outside the dashboard (tests); the dashboard's own default is
// derived from the kind, except the time range, which uses Spec.TimeRangeDays.
type Param struct {
	VariableName   string   `json:"variableName"`
	Kind           string   `json:"kind"`
	DisplayName    string   `json:"displayName"`
	Note           string   `json:"note"`
	Pages          []string `json:"pages"`
	Values         []string `json:"values"`
	Query          string   `json:"query"`
	Column         string   `json:"column"`
	LabelColumn    string   `json:"labelColumn"`
	HarnessDefault string   `json:"harnessDefault"`
}

// Tile is one tile of a page. KQL is empty for markdown tiles.
type Tile struct {
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	HideTitle     bool           `json:"hideTitle"`
	VisualType    string         `json:"visualType"`
	Layout        Layout         `json:"layout"`
	VisualOptions map[string]any `json:"visualOptions"`
	MarkdownText  string         `json:"markdownText"`
	RenderLinks   []RenderLink   `json:"renderLinks"`
	ColorRules    []ColorRule    `json:"colorRules"`
	CrossFilter   []CrossFilter  `json:"crossFilter"`
	Drillthrough  []Drillthrough `json:"drillthrough"`
	KQL           string         `json:"-"`
}

// Layout is the tile position on the 24-column page grid.
type Layout struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// RenderLink turns a URL column into a link, optionally shown as another column.
type RenderLink struct {
	URLColumn     string `json:"urlColumn"`
	DisplayColumn string `json:"displayColumn"`
}

// ColorRule colors the rows of a table where Column Operator Value holds.
type ColorRule struct {
	Name     string `json:"name"`
	Column   string `json:"column"`
	Operator string `json:"operator"`
	Value    string `json:"value"`
	Color    string `json:"color"`
}

// CrossFilter sets Parameter to the clicked value of Column.
type CrossFilter struct {
	Column    string `json:"column"`
	Parameter string `json:"parameter"`
}

// Drillthrough opens ToPage with parameters set from the clicked row.
type Drillthrough struct {
	ToPage string      `json:"toPage"`
	Pairs  []CrossPair `json:"pairs"`
}

// CrossPair is one column-to-parameter pair of a drillthrough.
type CrossPair struct {
	Column    string `json:"column"`
	Parameter string `json:"parameter"`
}

type specFile struct {
	Title         string     `json:"title"`
	DataSource    DataSource `json:"dataSource"`
	DataFloor     string     `json:"dataFloor"`
	TimeRangeDays int        `json:"timeRangeDays"`
	BaseQueries   []struct {
		Name string            `json:"name"`
		File string            `json:"file"`
		Vars map[string]string `json:"vars"`
	} `json:"baseQueries"`
	Pages []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"pages"`
}

var wordRE = regexp.MustCompile(`[A-Za-z0-9_]+`)

// Load reads and cross-checks a dashboard definition. Unknown JSON keys, a
// missing .kql file, an unknown parameter kind or a reference to an unknown
// page, parameter or placeholder are errors.
func Load(fsys fs.FS) (*Spec, error) {
	s := &Spec{}
	readFile := func(name string) ([]byte, error) {
		s.Files = append(s.Files, name)
		return fs.ReadFile(fsys, name)
	}
	decode := func(name string, v any) error {
		b, err := readFile(name)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return nil
	}
	var sf specFile
	if err := decode("spec.json", &sf); err != nil {
		return nil, err
	}
	if sf.Title == "" || sf.DataFloor == "" || sf.TimeRangeDays <= 0 || len(sf.Pages) == 0 {
		return nil, errors.New("spec.json: title, dataFloor, timeRangeDays and pages are required")
	}
	s.Title, s.DataSource, s.DataFloor, s.TimeRangeDays = sf.Title, sf.DataSource, sf.DataFloor, sf.TimeRangeDays
	sub := func(text string, vars map[string]string) (string, error) {
		pairs := []string{"{{DATA_FLOOR}}", s.DataFloor}
		for k, v := range vars {
			pairs = append(pairs, "{{"+k+"}}", v)
		}
		text = strings.TrimSpace(strings.NewReplacer(pairs...).Replace(text))
		if i := strings.Index(text, "{{"); i >= 0 {
			return "", fmt.Errorf("unresolved placeholder near %q", text[i:min(len(text), i+20)])
		}
		return text, nil
	}
	read := func(name string, vars map[string]string) (string, error) {
		b, err := readFile(name)
		if err != nil {
			return "", err
		}
		text, err := sub(string(b), vars)
		if err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		return text, nil
	}

	var err error
	if s.Notice, err = read("notice.md", nil); err != nil {
		return nil, err
	}
	for _, b := range sf.BaseQueries {
		file := b.File
		if file == "" {
			file = b.Name + ".kql"
		}
		text, err := read(path.Join("base", file), b.Vars)
		if err != nil {
			return nil, err
		}
		s.Bases = append(s.Bases, BaseQuery{Name: b.Name, Text: text})
	}
	if err := decode("params.json", &s.Params); err != nil {
		return nil, err
	}
	for i := range s.Params {
		p := &s.Params[i]
		if p.Query, err = sub(p.Query, nil); err != nil {
			return nil, fmt.Errorf("parameter %s: %w", p.VariableName, err)
		}
	}
	for _, p := range sf.Pages {
		page := Page{ID: p.ID, Title: p.Title}
		dir := path.Join("kql", p.ID)
		if page.Info, err = read(path.Join(dir, "info.md"), nil); err != nil {
			return nil, err
		}
		var m struct {
			Tiles []Tile `json:"tiles"`
		}
		if err := decode(path.Join(dir, "manifest.json"), &m); err != nil {
			return nil, err
		}
		for _, t := range m.Tiles {
			if t.VisualType != "markdownCard" {
				if t.KQL, err = read(path.Join(dir, t.ID+".kql"), nil); err != nil {
					return nil, err
				}
			} else if t.MarkdownText, err = sub(t.MarkdownText, nil); err != nil {
				return nil, fmt.Errorf("%s/%s: %w", p.ID, t.ID, err)
			}
			page.Tiles = append(page.Tiles, t)
		}
		s.Pages = append(s.Pages, page)
	}
	slices.Sort(s.Files)
	return s, s.check()
}

// check verifies the references between the loaded pieces.
func (s *Spec) check() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	pages, params, names := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range s.Pages {
		if pages[p.ID] {
			fail("duplicate page %q", p.ID)
		}
		pages[p.ID] = true
	}
	kinds := []string{KindTimeRangeStart, KindTimeRangeEnd, KindDatetimeQuery, KindStringMultiFix, KindStringMultiQry, KindStringSingleFix, KindStringFreetext}
	var starts, ends int
	for _, p := range s.Params {
		if !slices.Contains(kinds, p.Kind) {
			fail("parameter %s: unknown kind %q", p.VariableName, p.Kind)
		}
		starts += btoi(p.Kind == KindTimeRangeStart)
		ends += btoi(p.Kind == KindTimeRangeEnd)
		for _, id := range p.Pages {
			if !pages[id] {
				fail("parameter %s: unknown page %q", p.VariableName, id)
			}
		}
		if params[p.VariableName] || names[p.VariableName] {
			fail("duplicate variable %q", p.VariableName)
		}
		params[p.VariableName], names[p.VariableName] = true, true
	}
	if starts != 1 || ends != 1 {
		fail("exactly one timerange-start and one timerange-end parameter are required")
	}
	for _, b := range s.Bases {
		if names[b.Name] {
			fail("duplicate variable %q", b.Name)
		}
		names[b.Name] = true
	}
	for _, p := range s.Pages {
		ids := map[string]bool{}
		for _, t := range p.Tiles {
			if ids[t.ID] {
				fail("page %s: duplicate tile %q", p.ID, t.ID)
			}
			ids[t.ID] = true
			for _, c := range t.CrossFilter {
				if !params[c.Parameter] {
					fail("%s/%s: crossFilter on unknown parameter %q", p.ID, t.ID, c.Parameter)
				}
			}
			for _, d := range t.Drillthrough {
				if !pages[d.ToPage] {
					fail("%s/%s: drillthrough to unknown page %q", p.ID, t.ID, d.ToPage)
				}
				for _, q := range d.Pairs {
					if !params[q.Parameter] {
						fail("%s/%s: drillthrough on unknown parameter %q", p.ID, t.ID, q.Parameter)
					}
				}
			}
		}
	}
	return errors.Join(errs...)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
