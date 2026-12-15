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
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// schema52 is the published Azure Data Explorer dashboard schema, version 52
// (https://dataexplorer.azure.com/static/d/schema/52/). One edit: variableName
// used the look-around patterns "^(?!__)" and ".*(?<!__)$", which Go regexp cannot
// compile; they are rewritten as the equivalent "not": {"pattern": "^__"} and
// "not": {"pattern": "__$"}.
//
//go:embed schema52/*.json
var schema52 embed.FS

const schemaBaseURL = "https://dataexplorer.azure.com/static/d/schema/52/"

// Validate checks a document against the schema-52 dashboard schema.
func Validate(doc map[string]any) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	c := jsonschema.NewCompiler()
	files, err := fs.ReadDir(schema52, "schema52")
	if err != nil {
		return err
	}
	for _, f := range files {
		file, err := schema52.Open("schema52/" + f.Name())
		if err != nil {
			return err
		}
		schema, err := jsonschema.UnmarshalJSON(file)
		_ = file.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", f.Name(), err)
		}
		if err := c.AddResource(schemaBaseURL+f.Name(), schema); err != nil {
			return err
		}
	}
	schema, err := c.Compile(schemaBaseURL + "dashboard.json")
	if err != nil {
		return fmt.Errorf("compile schema 52: %w", err)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("dashboard does not match schema 52: %w", err)
	}
	return nil
}
