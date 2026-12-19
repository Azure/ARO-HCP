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

package coverage

import (
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	imageyaml "github.com/Azure/ARO-HCP/tooling/imgctl/internal/yaml"
)

// pathStep distinguishes sequence entries from literal mapping keys.
type pathStep struct {
	key      string
	index    int
	sequence bool
}

// formatImagePath uses bracket notation for indices and keys that contain path syntax.
func formatImagePath(path []pathStep) string {
	var result strings.Builder
	for _, step := range path {
		switch {
		case step.sequence:
			result.WriteByte('[')
			result.WriteString(strconv.Itoa(step.index))
			result.WriteByte(']')
		case step.key == "" || strings.ContainsAny(step.key, ".[]\"\\") || strings.TrimSpace(step.key) != step.key:
			result.WriteByte('[')
			result.WriteString(strconv.Quote(step.key))
			result.WriteByte(']')
		default:
			if result.Len() > 0 {
				result.WriteByte('.')
			}
			result.WriteString(step.key)
		}
	}
	return result.String()
}

// nodeView holds the source nodes contributing to one effective value, in
// merge order. It does not copy the renderer's configuration tree.
type nodeView []*yaml.Node

// appendLayer implements MergeConfiguration at one subtree: mappings merge,
// and any other value, including null, replaces the previous value.
func appendLayer(view nodeView, node *yaml.Node) nodeView {
	if node == nil {
		return view
	}
	if node.Kind != yaml.MappingNode || !view.isMapping() {
		view = view[:0]
	}
	return append(view, node)
}

// isMapping reports whether the effective value is a mapping.
func (view nodeView) isMapping() bool {
	return len(view) > 0 && view[len(view)-1].Kind == yaml.MappingNode
}

// at projects the merged value onto a child without materializing other keys.
func (view nodeView) at(step pathStep) nodeView {
	if step.sequence {
		if len(view) > 0 && view[0].Kind == yaml.SequenceNode && step.index < len(view[0].Content) {
			return nodeView{view[0].Content[step.index]}
		}
		return nil
	}
	var child nodeView
	for _, node := range view {
		child = appendLayer(child, imageyaml.FindPath(node, step.key))
	}
	return child
}

// atKeys looks up nested mapping keys in the effective value.
func (view nodeView) atKeys(keys ...string) nodeView {
	for _, key := range keys {
		view = view.at(pathStep{key: key})
	}
	return view
}

// imageLayers finds the relevant deployment scopes in renderer merge order.
func imageLayers(root nodeView, path []pathStep) ([4]nodeView, []pathStep) {
	if len(path) < 4 || path[0].key != "clouds" {
		return [4]nodeView{root}, path
	}
	base := root.atKeys("defaults")
	cloud := root.atKeys("clouds", path[1].key)
	cloudDefaults := cloud.atKeys("defaults")
	switch {
	case path[2].key == "defaults":
		return [4]nodeView{base, cloudDefaults}, path[3:]
	case len(path) > 5 && path[2].key == "environments" && path[4].key == "defaults":
		return [4]nodeView{base, cloudDefaults, cloud.atKeys("environments", path[3].key, "defaults")}, path[5:]
	case len(path) > 6 && path[2].key == "environments" && path[4].key == "regions":
		environment := cloud.atKeys("environments", path[3].key)
		return [4]nodeView{base, cloudDefaults, environment.atKeys("defaults"), environment.atKeys("regions", path[5].key)}, path[6:]
	default:
		return [4]nodeView{root}, path
	}
}

// inheritsImageShape checks the surviving keys at the image path. It applies
// replacements at every ancestor so stale metadata cannot hide a later image.
func inheritsImageShape(root nodeView, path []pathStep) bool {
	layers, relative := imageLayers(root, path)
	active := layers[:]
	for _, step := range relative {
		next := active[:0]
		for _, view := range active {
			child := view.at(step)
			if len(child) == 0 {
				continue
			}
			if !child.isMapping() || len(next) > 0 && !next[len(next)-1].isMapping() {
				next = next[:0]
			}
			next = append(next, child)
		}
		active = next
	}
	for _, view := range active {
		for _, node := range view {
			if !hasOnlyImageKeys(node) {
				return false
			}
		}
	}
	return true
}
