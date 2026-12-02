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

package metricgate

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Git runs read-only git commands in a repository. Nothing here checks out a
// revision, creates a worktree or writes inside the repository.
type Git struct {
	// Dir is the repository root.
	Dir string
}

func (g *Git) command(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"--no-pager", "-c", "core.quotePath=false"}, args...)...)
	cmd.Dir = g.Dir
	// Never take optional locks: commands like git diff would otherwise
	// refresh the index file.
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	return cmd
}

func (g *Git) output(args ...string) ([]byte, error) {
	cmd := g.command(args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// FindRepoRoot returns the root of the git repository containing dir.
func FindRepoRoot(dir string) (string, error) {
	out, err := (&Git{Dir: dir}).output("rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("finding the repository root: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ResolveCommit returns the full SHA of ref, which must name a commit that is
// present in the local repository.
func (g *Git) ResolveCommit(ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid revision %q", ref)
	}
	out, err := g.output("rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("%q does not name a commit in the local repository", ref)
	}
	return strings.TrimSpace(string(out)), nil
}

// MergeBase returns the best common ancestor of a and b.
func (g *Git) MergeBase(a, b string) (string, error) {
	out, err := g.output("merge-base", a, b)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// IsAncestor reports whether commit a is an ancestor of commit b.
func (g *Git) IsAncestor(a, b string) bool {
	return g.command("merge-base", "--is-ancestor", a, b).Run() == nil
}

func (g *Git) objectExists(object string) bool {
	return g.command("cat-file", "-e", object).Run() == nil
}

// GitTree reads files from a git revision with git show, without checking it
// out.
type GitTree struct {
	Git *Git
	// Rev is a commit SHA.
	Rev string
}

func (t GitTree) ReadFile(p string) ([]byte, error) {
	object := t.Rev + ":" + p
	out, err := t.Git.output("show", "--no-textconv", object)
	if err != nil {
		if !t.Git.objectExists(object) {
			return nil, fmt.Errorf("%s: %w", object, fs.ErrNotExist)
		}
		return nil, err
	}
	return out, nil
}

func (t GitTree) ListFiles(p string) ([]string, error) {
	out, err := t.Git.output("ls-tree", "-r", "-z", "--full-tree", t.Rev, "--", p)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range strings.Split(string(out), "\x00") {
		// <mode> SP <type> SP <object> TAB <path>
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		// Like the generator's directory walk, only consider regular files.
		if len(fields) != 3 || fields[1] != "blob" || fields[0] == "120000" {
			continue
		}
		if name == p || strings.HasPrefix(name, p+"/") {
			files = append(files, name)
		}
	}
	if len(files) == 0 && !t.Git.objectExists(t.Rev+":"+p) {
		return nil, fmt.Errorf("%s:%s: %w", t.Rev, p, fs.ErrNotExist)
	}
	sort.Strings(files)
	return files, nil
}

// bicepRecordPattern matches a recording rule in a Bicep prometheusRuleGroups
// resource, as written by hand and by the generator: record: 'name'.
var bicepRecordPattern = regexp.MustCompile(`^\s*record:\s*'([^']+)'`)

// BicepRecords returns the names of the recording rules declared in the Bicep
// files of a revision. Hand-written prometheusRuleGroups (for example the
// default recording rules or the underlay cluster inventory) deploy metrics
// that no rule file declares.
func (g *Git) BicepRecords(rev string) ([]string, error) {
	cmd := g.command("grep", "--no-color", "-h", "-I", "-E", `^[[:space:]]*record:[[:space:]]*'`, rev, "--", "*.bicep")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("git grep %s: %w: %s", rev, err, strings.TrimSpace(stderr.String()))
	}
	seen := map[string]bool{}
	var records []string
	for _, line := range strings.Split(string(out), "\n") {
		if match := bicepRecordPattern.FindStringSubmatch(line); match != nil && !seen[match[1]] {
			seen[match[1]] = true
			records = append(records, match[1])
		}
	}
	sort.Strings(records)
	return records, nil
}

// gitLookups answers the questions Evaluate asks about the change: which
// names it adds, and which names already appear in the base tree.
type gitLookups struct {
	git  *Git
	base string
	// excluded reports paths whose added lines do not count as introducing a
	// metric (rule files, tests, generated files, docs, ...).
	excluded func(path string) bool
}

// AddedTokens returns the metric-name-shaped tokens accepted by keep that
// appear on lines the working tree adds relative to the base commit, mapped
// to the first file (in diff order) that adds them. Untracked files count as
// entirely added.
func (l *gitLookups) AddedTokens(keep func(string) bool) (map[string]string, error) {
	tokens := map[string]string{}
	add := func(file, line string) {
		if l.excluded(file) {
			return
		}
		lineTokens(line, func(token string) {
			if _, seen := tokens[token]; !seen && keep(token) {
				tokens[token] = file
			}
		})
	}

	cmd := l.git.command("diff", "--no-color", "--no-ext-diff", "--no-textconv", "--find-renames",
		"--unified=0", "--src-prefix=a/", "--dst-prefix=b/", l.base, "--")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("git diff: %w", err)
	}
	parseErr := parseUnifiedDiff(stdout, add)
	if parseErr != nil {
		// Unblock git if parsing stopped before the end of its output.
		_, _ = io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("git diff %s: %w: %s", l.base, err, strings.TrimSpace(stderr.String()))
	}
	if parseErr != nil {
		return nil, fmt.Errorf("reading git diff output: %w", parseErr)
	}

	out, err := l.git.output("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, file := range strings.Split(string(out), "\x00") {
		if file == "" || l.excluded(file) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(l.git.Dir, filepath.FromSlash(file)))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if isBinary(raw) {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			add(file, line)
		}
	}
	return tokens, nil
}

// grepBatchSize bounds the number of patterns per git grep invocation.
const grepBatchSize = 100

// BaseTreeContains reports which tokens appear as a whole word anywhere in
// the base tree.
func (l *gitLookups) BaseTreeContains(tokens []string) (map[string]bool, error) {
	found := map[string]bool{}
	for start := 0; start < len(tokens); start += grepBatchSize {
		end := min(start+grepBatchSize, len(tokens))
		if err := l.grep(tokens[start:end], found); err != nil {
			return nil, err
		}
	}
	return found, nil
}

func (l *gitLookups) grep(batch []string, found map[string]bool) error {
	want := map[string]bool{}
	args := []string{"grep", "--no-color", "-I", "-w", "-F", "-o", "-h"}
	for _, token := range batch {
		want[token] = true
		args = append(args, "-e", token)
	}
	args = append(args, l.base, "--")

	cmd := l.git.command(args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git grep: %w", err)
	}
	// Each output line is one match. Stop as soon as every token was found,
	// since a common token can match a very large number of lines.
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	stopped := false
	for scanner.Scan() {
		token := scanner.Text()
		if want[token] {
			found[token] = true
			delete(want, token)
		}
		if len(want) == 0 {
			break
		}
	}
	scanErr := scanner.Err()
	if len(want) == 0 || scanErr != nil {
		stopped = true
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	switch {
	case scanErr != nil:
		return fmt.Errorf("reading git grep output: %w", scanErr)
	case stopped:
		return nil
	case waitErr != nil:
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
			// Exit status 1 means no line matched.
			return nil
		}
		return fmt.Errorf("git grep: %w: %s", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// parseUnifiedDiff calls added for every line that a unified diff adds,
// together with the path of the file it is added to.
func parseUnifiedDiff(r io.Reader, added func(file, line string)) error {
	reader := bufio.NewReader(r)
	file, inHunk := "", false
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			line = strings.TrimSuffix(line, "\n")
			switch {
			case strings.HasPrefix(line, "diff --git "):
				file, inHunk = "", false
			case inHunk && strings.HasPrefix(line, "+"):
				if file != "" {
					added(file, line[1:])
				}
			case strings.HasPrefix(line, "@@"):
				inHunk = true
			case !inHunk && strings.HasPrefix(line, "+++ "):
				file = diffPath(strings.TrimPrefix(line, "+++ "))
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// diffPath extracts the path from the target of a "+++ " diff header line.
func diffPath(target string) string {
	// git appends a tab to names that contain a space.
	target = strings.TrimRight(target, "\t")
	if target == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(target, `"`) {
		if unquoted, err := strconv.Unquote(target); err == nil {
			target = unquoted
		}
	}
	return strings.TrimPrefix(target, "b/")
}

// tokenPattern matches metric-name-shaped tokens.
var tokenPattern = regexp.MustCompile(`[a-zA-Z_:][a-zA-Z0-9_:]*`)

// lineTokens calls fn for every metric-name-shaped token in line. A token
// with leading or trailing colons (for example a YAML key such as
// "my_metric_total:") is also reported without them.
func lineTokens(line string, fn func(string)) {
	for _, token := range tokenPattern.FindAllString(line, -1) {
		fn(token)
		if trimmed := strings.Trim(token, ":"); trimmed != token && trimmed != "" {
			fn(trimmed)
		}
	}
}

// isBinary uses git's heuristic: a NUL byte in the first 8000 bytes.
func isBinary(content []byte) bool {
	return bytes.IndexByte(content[:min(len(content), 8000)], 0) >= 0
}

// scanExclusions decides which changed files may introduce a metric name.
type scanExclusions struct {
	// paths are excluded exactly: rule files, rule configs, generated rule
	// output and the exemptions file.
	paths map[string]bool
	// dirs hold rule files; everything directly in them is rule material,
	// such as an upstream rule copy and its local patch.
	dirs map[string]bool
}

// excluded reports whether names on lines added to p are ignored. Rule files
// are covered by recording-rule and base-rule comparisons. Files next to rule
// files, test data, testdata directories, generated rule output, Grafana
// dashboards, docs and the exemptions file use metrics but never emit them.
func (s scanExclusions) excluded(p string) bool {
	if s.paths[p] || s.dirs[path.Dir(p)] {
		return true
	}
	base := path.Base(p)
	switch {
	case strings.HasPrefix(p, "grafana-dashboards/"), strings.Contains(p, "/grafana-dashboards/"):
		return true
	case strings.HasSuffix(base, "_test.yaml"), strings.HasSuffix(base, "_test.yml"):
		return true
	case strings.HasPrefix(p, "testdata/"), strings.Contains(p, "/testdata/"):
		return true
	case strings.HasSuffix(base, ".md"), strings.HasPrefix(p, "docs/"):
		return true
	}
	return false
}
