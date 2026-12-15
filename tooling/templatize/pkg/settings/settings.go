// Copyright 2025 Microsoft Corporation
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

package settings

import (
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

type Settings struct {
	Environments []Environment `json:"environments"`
	// Subscriptions holds a mapping of subscription key to the subscription ID.
	Subscriptions map[string]string `json:"subscriptions"`
}

type Environment struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Defaults    Parameters `json:"defaults"`
}

type Parameters struct {
	// Cloud determines the cloud entry under which the environment sits in the service configuration.
	Cloud string `json:"cloud"`
	// CloudOverride is the cloud to use for Ev2 data, if different from the name of the cloud itself.
	Ev2Cloud string `json:"ev2Cloud"`
	// Region is the region for which this environment is rendered.
	Region string `json:"region"`
	// CxStamp is the stamp for which this environment is rendered.
	CxStamp string `json:"cxStamp"`
	// RegionShortOverride replaces the short region variable from the EV2 central config.
	RegionShortOverride *RegionShortSource `json:"regionShortOverride"`
	// RegionShortSuffix appends to the short region variable.
	RegionShortSuffix *RegionShortSource `json:"regionShortSuffix"`
}

// RegionShortSource builds a region short value from a slice of an environment
// variable, optionally wrapped in literal text. The slice is never taken from a
// shell, so the settings file cannot execute anything.
type RegionShortSource struct {
	// Variable is the name of the environment variable to slice.
	Variable string `json:"variable"`
	// Prefix is literal text prepended to the slice.
	Prefix string `json:"prefix,omitempty"`
	// Offset is the zero-based start of the slice. Negative values count back from the end of the value.
	Offset int `json:"offset,omitempty"`
	// Length is the number of bytes to keep. Zero keeps the rest of the value, and values past the end are truncated.
	Length int `json:"length,omitempty"`
}

// Resolve returns the region short value. A missing variable contributes an
// empty slice, and an offset outside of the value also contributes an empty
// slice, so only a negative length or an incomplete source is an error.
func (s *RegionShortSource) Resolve() (string, error) {
	if s == nil {
		return "", nil
	}

	if s.Length < 0 {
		return "", fmt.Errorf("length %d must not be negative", s.Length)
	}

	if s.Variable == "" {
		if s.Offset != 0 || s.Length != 0 {
			return "", fmt.Errorf("offset and length require a variable")
		}
		if s.Prefix == "" {
			return "", fmt.Errorf("variable or prefix is required")
		}
		return s.Prefix, nil
	}

	value := os.Getenv(s.Variable)
	offset := s.Offset
	if offset < 0 {
		offset += len(value)
	}
	if offset < 0 || offset > len(value) {
		return s.Prefix, nil
	}

	end := len(value)
	if remaining := end - offset; s.Length > 0 && s.Length < remaining {
		end = offset + s.Length
	}

	return s.Prefix + value[offset:end], nil
}

func Load(path string) (*Settings, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var out Settings
	return &out, yaml.Unmarshal(raw, &out)
}

type EnvironmentParameters struct {
	Cloud               string
	Ev2Cloud            string
	Environment         string
	Region              string
	Stamp               string
	RegionShortOverride string
	RegionShortSuffix   string
}

// Resolve looks up the environment for a cloud and returns its resolved parameters.
func (s *Settings) Resolve(cloud, environment string) (EnvironmentParameters, error) {
	var env *Environment
	for i := range s.Environments {
		if s.Environments[i].Defaults.Cloud == cloud && s.Environments[i].Name == environment {
			env = &s.Environments[i]
		}
	}
	if env == nil {
		return EnvironmentParameters{}, fmt.Errorf("cloud %s environment %s not found", cloud, environment)
	}

	return Resolve(*env)
}

// Resolve returns the parameters of an environment with its region short
// override and suffix resolved.
func Resolve(environment Environment) (EnvironmentParameters, error) {
	out := EnvironmentParameters{
		Cloud:       environment.Defaults.Cloud,
		Ev2Cloud:    environment.Defaults.Ev2Cloud,
		Environment: environment.Name,
		Region:      environment.Defaults.Region,
		Stamp:       environment.Defaults.CxStamp,
	}

	suffix, err := environment.Defaults.RegionShortSuffix.Resolve()
	if err != nil {
		return EnvironmentParameters{}, fmt.Errorf("resolving region short suffix: %w", err)
	}
	out.RegionShortSuffix = suffix

	override, err := environment.Defaults.RegionShortOverride.Resolve()
	if err != nil {
		return EnvironmentParameters{}, fmt.Errorf("resolving region short override: %w", err)
	}
	out.RegionShortOverride = override

	return out, nil
}
