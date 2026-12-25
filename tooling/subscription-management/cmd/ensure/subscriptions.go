// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package ensure

import (
	"fmt"
	"strings"
)

// Subscription is a subscription ID with its display name.
type Subscription struct {
	ID   string
	Name string
}

// parseSubscriptions reads an "id=name,id=name" list, the format of the
// pipelines' SUBSCRIPTIONS parameter. The command does not know where the
// list comes from: the caller translates its configuration into it. IDs are
// lowercased, since ARM does not promise the casing it returns and the ID goes
// into scopes and assignment names. A repeated ID keeps its first entry.
func parseSubscriptions(list string) ([]Subscription, error) {
	var result []Subscription
	seen := map[string]bool{}
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		id, name, ok := strings.Cut(entry, "=")
		id, name = strings.ToLower(strings.TrimSpace(id)), strings.TrimSpace(name)
		if !ok || id == "" || name == "" {
			return nil, fmt.Errorf("invalid subscription %q: want <id>=<name>", entry)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, Subscription{ID: id, Name: name})
	}
	return result, nil
}
