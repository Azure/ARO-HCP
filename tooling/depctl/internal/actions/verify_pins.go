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

package actions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strings"

	"go.yaml.in/yaml/v3"
)

// PinComparison holds the immutable commits used by the offline verifier.
type PinComparison struct {
	root string
	base string
	head string
}

// ResolvePinComparison snapshots HEAD and either the requested base or the merge base with origin/main.
func ResolvePinComparison(ctx context.Context, root, base string) (*PinComparison, error) {
	comparison := &PinComparison{root: root}
	head, err := comparison.git(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolve committed HEAD: %w", err)
	}
	comparison.head = string(bytes.TrimSpace(head))
	if base != "" {
		resolved, err := comparison.git(ctx, "rev-parse", "--verify", "--end-of-options", base+"^{commit}")
		if err != nil {
			return nil, fmt.Errorf("resolve base %q: %w", base, err)
		}
		comparison.base = string(bytes.TrimSpace(resolved))
		return comparison, nil
	}
	resolved, err := comparison.git(ctx, "merge-base", comparison.head, "refs/remotes/origin/main")
	if err != nil {
		return nil, fmt.Errorf("find merge base with local origin/main (use --base to specify a local revision): %w", err)
	}
	comparison.base = string(bytes.TrimSpace(resolved))
	return comparison, nil
}

// Reads only local objects and disables replacement objects and lazy fetching in partial clones.
func (c *PinComparison) git(ctx context.Context, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = c.root
	command.Env = append(command.Environ(), "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
	output, err := command.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) != 0 {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, bytes.TrimSpace(exit.Stderr))
		}
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return output, nil
}

// Verify checks executable uses against their base blobs, including same-kind renames.
func (c *PinComparison) Verify(ctx context.Context) error {
	if c.base == c.head {
		return nil
	}
	// Raw NUL-delimited records give both blob IDs and modes without consulting the worktree.
	diff, err := c.git(ctx, "diff", "--raw", "-z", "--no-abbrev", "--find-renames", "--no-relative", "--no-ext-diff", "--no-textconv", c.base, c.head, "--")
	if err != nil {
		return fmt.Errorf("list committed changes: %w", err)
	}
	var violations []error
	for len(diff) > 0 {
		metadata, rest, metadataOK := bytes.Cut(diff, []byte{0})
		name, rest, pathOK := bytes.Cut(rest, []byte{0})
		if !metadataOK || !pathOK || len(name) == 0 {
			return errors.New("malformed Git raw diff record")
		}
		baseFilename := string(name)
		fields := bytes.Fields(metadata)
		if len(fields) != 5 {
			return fmt.Errorf("%s: malformed Git raw diff metadata", baseFilename)
		}
		if fields[4][0] == 'R' || fields[4][0] == 'C' {
			name, rest, pathOK = bytes.Cut(rest, []byte{0})
			if !pathOK || len(name) == 0 {
				return fmt.Errorf("%s: missing destination in Git raw diff", baseFilename)
			}
		}
		diff = rest
		filename := string(name)
		kind := actionPinFile(filename)
		if kind == noPins || !regularGitMode(fields[1]) {
			continue
		}
		var before pinDocument
		if fields[4][0] != 'C' && kind == actionPinFile(baseFilename) && regularGitMode(bytes.TrimPrefix(fields[0], []byte{':'})) {
			if bytes.Equal(fields[2], fields[3]) {
				continue
			}
			before, err = c.readPinDocument(ctx, baseFilename, kind, c.base, string(fields[2]))
			if err != nil {
				return fmt.Errorf("%s: read base blob: %w", filename, err)
			}
		}
		after, err := c.readPinDocument(ctx, filename, kind, c.head, string(fields[3]))
		if err != nil {
			return fmt.Errorf("%s: read candidate blob: %w", filename, err)
		}
		violations = append(violations, compareActionPins(filename, kind, before, after)...)
	}
	return errors.Join(violations...)
}

// Reads the given blob and defers reading paired Markdown until a generated lock needs its release comments.
func (c *PinComparison) readPinDocument(ctx context.Context, filename string, kind pinFileKind, commit, blob string) (pinDocument, error) {
	data, err := c.git(ctx, "cat-file", "blob", blob)
	if err != nil {
		return pinDocument{}, fmt.Errorf("read Git blob: %w", err)
	}
	document := pinDocument{data: data}
	if kind == lockPins {
		source := strings.TrimSuffix(filename, ".lock.yml") + ".md"
		read := func(source string) ([]byte, error) {
			entry, err := c.git(ctx, "--literal-pathspecs", "ls-tree", "--full-tree", "--format=%(objectmode) %(objectname)", commit, "--", source)
			if err != nil {
				return nil, fmt.Errorf("find committed source %s: %w", source, err)
			}
			mode, object, _ := bytes.Cut(bytes.TrimSpace(entry), []byte{' '})
			if !regularGitMode(mode) {
				return nil, nil
			}
			content, err := c.git(ctx, "cat-file", "blob", string(object))
			if err != nil {
				return nil, fmt.Errorf("read committed source %s: %w", source, err)
			}
			return content, nil
		}
		document.readSource = func() ([]byte, error) { return read(source) }
		document.readMapped = func() ([]executablePin, error) {
			settings, err := read(".github/workflows/aw.json")
			if err != nil || len(settings) == 0 {
				return nil, err
			}
			bootstrap, err := read(".github/workflows/gh-aw-recompile.md")
			if err != nil {
				return nil, fmt.Errorf("read bootstrap action versions: %w", err)
			}
			return mappedTokenPins(settings, bootstrap)
		}
	}
	return document, nil
}

// Distinguishes YAML blobs from symlinks, submodules and absent files.
func regularGitMode(mode []byte) bool {
	return bytes.Equal(mode, []byte("100644")) || bytes.Equal(mode, []byte("100755"))
}

type pinFileKind uint8

const (
	noPins pinFileKind = iota
	workflowPins
	lockPins
	compositePins
	frontmatterPins
)

// Selects workflow sources and composite metadata outside dependency and test fixture trees.
func actionPinFile(filename string) pinFileKind {
	for part := range strings.SplitSeq(path.Dir(filename), "/") {
		switch part {
		case "vendor", "testdata", "fixtures":
			return noPins
		}
	}
	base := path.Base(filename)
	if strings.HasPrefix(filename, ".github/workflows/") && strings.HasSuffix(base, ".md") {
		return frontmatterPins
	}
	if path.Dir(filename) == ".github/workflows" {
		switch {
		case strings.HasSuffix(base, ".lock.yml"):
			return lockPins
		case strings.HasSuffix(base, ".yml"), strings.HasSuffix(base, ".yaml"):
			return workflowPins
		}
	}
	if base == "action.yaml" || base == "action.yml" {
		return compositePins
	}
	return noPins
}

type pinDocument struct {
	data       []byte
	readSource func() ([]byte, error)
	readMapped func() ([]executablePin, error)
}

type pinIdentity struct {
	value   string
	comment string
	version string // Generated manifest evidence when the inline comment is absent.
}

type executablePin struct {
	pinIdentity
	line int
}

// Consumes an occurrence per unchanged value/comment pair, independent of placement within the file.
func compareActionPins(filename string, kind pinFileKind, before, after pinDocument) []error {
	previous, err := executablePins(kind, before)
	if err != nil {
		return []error{fmt.Errorf("%s: read base references: %w", filename, err)}
	}
	candidate, err := executablePins(kind, after)
	if err != nil {
		return []error{fmt.Errorf("%s: read candidate references: %w", filename, err)}
	}
	counts := make(map[pinIdentity]int, len(previous))
	for _, pin := range previous {
		counts[pin.pinIdentity]++
	}
	var violations []error
	for _, pin := range candidate {
		if counts[pin.pinIdentity] > 0 {
			counts[pin.pinIdentity]--
			continue
		}
		repository, ref, _ := strings.Cut(pin.value, "@")
		if owner, name, ok := strings.Cut(repository, "/"); !ok || owner == "" || name == "" || !shaPattern.MatchString(strings.ToLower(ref)) {
			violations = append(violations, fmt.Errorf("%s:%d: uses %q must pin a full 40-hex commit SHA", filename, pin.line, pin.value))
			continue
		}
		tag, _, _ := strings.Cut(pin.comment, " ")
		if !isStableTag(tag) && !isStableTag(pin.version) {
			violations = append(violations, fmt.Errorf("%s:%d: uses %q must have a release version comment (for example, # v1.2.3)", filename, pin.line, pin.value))
		}
	}
	return violations
}

// Walks the executable parts of a YAML workflow, composite or gh-aw frontmatter document.
func executablePins(kind pinFileKind, documentSource pinDocument) ([]executablePin, error) {
	data := documentSource.data
	if kind == frontmatterPins {
		data = workflowFrontmatter(data)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("parse YAML: %w", err)
		}
		return nil, fmt.Errorf("line %d: expected a single YAML document", extra.Line)
	}
	root := document.Content[0]
	var pins []executablePin
	switch kind {
	case compositePins:
		runs := pinField(root, "runs")
		using := pinAlias(pinField(runs, "using"))
		if using != nil && strings.EqualFold(using.Value, "composite") {
			pins = appendPinSteps(pins, runs, "steps")
		}
	case frontmatterPins:
		pins = appendPinJobs(pins, root)
		pins = appendPinSteps(pins, root, "steps")
		pins = appendPinSteps(pins, root, "post-steps")
		outputs := pinField(root, "safe-outputs")
		pins = appendPinSteps(pins, outputs, "steps")
		pins = appendPinSteps(pins, pinField(outputs, "threat-detection"), "steps")
		pins = appendPinJobs(pins, outputs)
	default:
		pins = appendPinJobs(pins, root)
	}
	if kind == lockPins {
		if err := addGeneratedPinVersions(pins, documentSource); err != nil {
			return nil, fmt.Errorf("resolve generated pin versions: %w", err)
		}
	}
	return pins, nil
}

// Only accept a compiler mapping backed by the same versioned bootstrap SHA.
func mappedTokenPins(settings, bootstrap []byte) ([]executablePin, error) {
	var config struct {
		Pins map[string]string `json:"action_pins"`
	}
	if err := json.Unmarshal(settings, &config); err != nil {
		return nil, fmt.Errorf("decode compiler mappings: %w", err)
	}
	pins, err := executablePins(frontmatterPins, pinDocument{data: bootstrap})
	if err != nil {
		return nil, fmt.Errorf("parse compiler bootstrap: %w", err)
	}
	const prefix = "actions/create-github-app-token@"
	var mapped []executablePin
	for from, to := range config.Pins {
		if !strings.HasPrefix(from, prefix) || !strings.HasPrefix(to, prefix) {
			continue
		}
		for _, pin := range pins {
			if pin.value == to {
				mapped = append(mapped, pin)
			}
		}
	}
	return mapped, nil
}

// Adds version evidence from an exact manifest match, consulting paired source for SHA-only entries.
func addGeneratedPinVersions(pins []executablePin, lock pinDocument) error {
	inventory := generatedPinInventory(lock.data)
	var sourceVersions map[string]string
	for index := range pins {
		pin := &pins[index]
		if pin.comment != "" {
			continue
		}
		key := strings.ToLower(pin.value)
		version := inventory[key]
		switch {
		case isStableTag(version):
			pin.version = version
		case lock.readSource != nil && shaPattern.MatchString(strings.ToLower(version)):
			if sourceVersions == nil {
				data, err := lock.readSource()
				if err != nil {
					return fmt.Errorf("load gh-aw source: %w", err)
				}
				source, err := executablePins(frontmatterPins, pinDocument{data: data})
				if err != nil {
					return fmt.Errorf("parse gh-aw source: %w", err)
				}
				if lock.readMapped != nil {
					mapped, err := lock.readMapped()
					if err != nil {
						return fmt.Errorf("resolve mapped pins: %w", err)
					}
					source = append(source, mapped...)
				}
				sourceVersions = make(map[string]string, len(source))
				for _, reference := range source {
					tag, _, _ := strings.Cut(reference.comment, " ")
					if isStableTag(tag) {
						sourceVersions[strings.ToLower(reference.value)] = tag
					}
				}
			}
			pin.version = sourceVersions[key]
		}
	}
	return nil
}

// Returns only a leading delimited YAML block, keeping Markdown line numbers.
func workflowFrontmatter(data []byte) []byte {
	first, rest, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || !bytes.Equal(bytes.TrimSuffix(bytes.TrimPrefix(first, []byte("\ufeff")), []byte{'\r'}), []byte("---")) {
		return nil
	}
	end := len(first) + 1
	for line := range bytes.SplitSeq(rest, []byte{'\n'}) {
		if bytes.Equal(bytes.TrimSuffix(line, []byte{'\r'}), []byte("---")) {
			return data[:end]
		}
		end += len(line) + 1
	}
	return nil
}

// Reads a compiler banner and its manifest from the leading comments of a lock.
func generatedPinInventory(data []byte) map[string]string {
	var manifest []byte
	generated := false
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		switch {
		case bytes.HasPrefix(line, []byte("# This file was automatically generated by gh-aw (")):
			generated = true
		case bytes.HasPrefix(line, []byte("# gh-aw-manifest: ")):
			manifest = bytes.TrimPrefix(line, []byte("# gh-aw-manifest: "))
		}
		if len(line) != 0 && line[0] != '#' {
			break
		}
	}
	if !generated || len(manifest) == 0 {
		return nil
	}
	var lock struct {
		Actions []struct {
			Repo    string `json:"repo"`
			SHA     string `json:"sha"`
			Version string `json:"version"`
		} `json:"actions"`
	}
	if json.Unmarshal(manifest, &lock) != nil {
		return nil
	}
	inventory := make(map[string]string, len(lock.Actions))
	for _, pin := range lock.Actions {
		key := strings.ToLower(pin.Repo + "@" + pin.SHA)
		if isStableTag(pin.Version) || inventory[key] == "" && strings.EqualFold(pin.Version, pin.SHA) {
			inventory[key] = pin.Version
		}
	}
	return inventory
}

// Finds an explicit key on a mapping, including a mapping reached by alias.
func pinField(node *yaml.Node, key string) *yaml.Node {
	node = pinAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

// Follows a YAML alias to its anchored node.
func pinAlias(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// Reads reusable workflow calls and individual job steps.
func appendPinJobs(pins []executablePin, root *yaml.Node) []executablePin {
	jobs := pinAlias(pinField(root, "jobs"))
	if jobs == nil || jobs.Kind != yaml.MappingNode {
		return pins
	}
	for index := 1; index < len(jobs.Content); index += 2 {
		job := jobs.Content[index]
		pins = appendPin(pins, job)
		pins = appendPinSteps(pins, job, "steps")
	}
	return pins
}

// Reads direct uses entries in a named step sequence, never step inputs or scripts.
func appendPinSteps(pins []executablePin, parent *yaml.Node, key string) []executablePin {
	steps := pinAlias(pinField(parent, key))
	if steps == nil || steps.Kind != yaml.SequenceNode {
		return pins
	}
	for _, step := range steps.Content {
		pins = appendPin(pins, step)
	}
	return pins
}

// Records external calls and the inline comment attached to the uses value.
func appendPin(pins []executablePin, parent *yaml.Node) []executablePin {
	uses := pinField(parent, "uses")
	if uses == nil {
		return pins
	}
	value := pinAlias(uses).Value
	if strings.HasPrefix(value, "./") || strings.HasPrefix(value, "docker://") {
		return pins
	}
	comment := strings.TrimSpace(strings.TrimPrefix(uses.LineComment, "#"))
	return append(pins, executablePin{pinIdentity: pinIdentity{value: value, comment: comment}, line: uses.Line})
}
