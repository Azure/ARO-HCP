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

package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// EvidenceRejection identifies rejected untrusted candidate evidence.
type EvidenceRejection struct {
	Reason string
}

// Error returns the policy rejection.
func (e *EvidenceRejection) Error() string {
	return e.Reason
}

// RejectEvidence creates a policy rejection.
func RejectEvidence(reason string) error {
	return &EvidenceRejection{Reason: reason}
}

// DecodeEvidence rejects duplicate keys, trailing JSON and non-integer identity coercion.
func DecodeEvidence(raw []byte) (any, error) {
	check := json.NewDecoder(bytes.NewReader(raw))
	check.UseNumber()
	if err := ValidateJSONValue(check, 0, nil); err != nil {
		return nil, fmt.Errorf("%w: %w", RejectEvidence("invalid native JSON"), err)
	}
	if _, err := check.Token(); err != io.EOF {
		return nil, RejectEvidence("trailing JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("%w: %w", RejectEvidence("invalid native JSON"), err)
	}
	return value, nil
}

// EvidenceObject requires non-null object metadata.
func EvidenceObject(value any) (map[string]any, error) {
	object, ok := value.(map[string]any)
	if !ok || object == nil {
		return nil, RejectEvidence("missing JSON object")
	}
	return object, nil
}

// ValidateJSONValue reads one JSON value, rejecting duplicate keys and excessive depth.
func ValidateJSONValue(decoder *json.Decoder, depth int, validateKey func(string) error) error {
	if depth > 256 {
		return errors.New("inventory nesting is too deep")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return errors.New("duplicate or invalid JSON field")
			}
			if validateKey != nil {
				if err := validateKey(name); err != nil {
					return err
				}
			}
			seen[name] = true
			if err := ValidateJSONValue(decoder, depth+1, validateKey); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := ValidateJSONValue(decoder, depth+1, validateKey); err != nil {
				return err
			}
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}

// SafeRepositoryPath rejects absolute, traversal, control, whitespace and Git metadata paths.
func SafeRepositoryPath(path string) bool {
	return !strings.Contains(path, " ") && SafeGitPath(path)
}

// SafeGitPath allows literal spaces in paths read from NUL-delimited Git output.
func SafeGitPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "\\") ||
		(len(path) >= 2 && path[1] == ':') {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return !strings.ContainsFunc(path, func(r rune) bool { return r < 32 || r != ' ' && unicode.IsSpace(r) })
}
