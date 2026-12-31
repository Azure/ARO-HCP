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

package cosmosstorageutils

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/kubeapplierapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/apihelpers/kubeapplierapihelpers"
)

const RedactStr = "REDACTED"

// RedactTypedDocument replaces the caller identities in the document's systemData with RedactStr
// and redacts core/v1 Secrets held in a desire's kubeContent.
// Every code path that logs a stored document must call this first. On error the document is left
// untouched, so callers must not log it.
func RedactTypedDocument(d *TypedDocument) error {
	if d == nil {
		return fmt.Errorf("typed document is nil")
	}

	if len(d.Properties) == 0 {
		return nil
	}

	var props unstructured.Unstructured
	if err := json.Unmarshal(d.Properties, &props.Object); err != nil {
		return fmt.Errorf("failed to unmarshal typed document properties for %s: %w", resourceIDToString(d.ResourceID), err)
	}

	if _, found, err := unstructured.NestedString(props.Object, "systemData", "createdBy"); err != nil {
		return fmt.Errorf("failed to read systemData.createdBy for %s: unexpected type", resourceIDToString(d.ResourceID))
	} else if found {
		if err := unstructured.SetNestedField(props.Object, RedactStr, "systemData", "createdBy"); err != nil {
			return fmt.Errorf("failed to set systemData.createdBy for %s: %w", resourceIDToString(d.ResourceID), err)
		}
	}

	if _, found, err := unstructured.NestedString(props.Object, "systemData", "lastModifiedBy"); err != nil {
		return fmt.Errorf("failed to read systemData.lastModifiedBy for %s: unexpected type", resourceIDToString(d.ResourceID))
	} else if found {
		if err := unstructured.SetNestedField(props.Object, RedactStr, "systemData", "lastModifiedBy"); err != nil {
			return fmt.Errorf("failed to set systemData.lastModifiedBy for %s: %w", resourceIDToString(d.ResourceID), err)
		}
	}

	if err := redactDesireSecrets(d.ResourceType, props.Object); err != nil {
		return fmt.Errorf("failed to redact kubeContent for %s: %w", resourceIDToString(d.ResourceID), err)
	}

	redactedProps, err := json.Marshal(props.Object)
	if err != nil {
		return fmt.Errorf("failed to marshal redacted typed document properties for %s: %w", resourceIDToString(d.ResourceID), err)
	}

	d.Properties = redactedProps
	return nil
}

// redactDesireSecrets drops the unstructured helpers' errors because they embed field values.
func redactDesireSecrets(resourceType string, props map[string]any) error {
	// ManagementClusterContent holds a metav1.List, not a desire manifest.
	if strings.EqualFold(resourceType, coreapi.ClusterScopedManagementClusterContentResourceType.String()) ||
		strings.EqualFold(resourceType, coreapi.NodePoolScopedManagementClusterContentResourceType.String()) {
		return nil
	}
	applied, _, err := unstructured.NestedFieldNoCopy(props, "spec", "serverSideApply", "kubeContent")
	if err != nil {
		return errors.New("spec.serverSideApply is malformed")
	}
	target, _, err := unstructured.NestedStringMap(props, "spec", "targetItem")
	if err != nil {
		return errors.New("spec.targetItem is malformed")
	}
	isSecret := kubeapplierapihelpers.IsSecret(kubeapplierapi.ResourceReference{
		Group:    target["group"],
		Version:  target["version"],
		Resource: target["resource"],
	})
	// Operations store status as a plain string, which cannot hold kubeContent.
	status, _ := props["status"].(map[string]any)

	for _, content := range []any{applied, status["kubeContent"]} {
		if content == nil {
			continue
		}
		object, ok := content.(map[string]any)
		if !ok {
			return errors.New("kubeContent is not an object")
		}
		apiVersion, _, apiVersionErr := unstructured.NestedString(object, "apiVersion")
		kind, _, kindErr := unstructured.NestedString(object, "kind")
		if apiVersionErr != nil || kindErr != nil {
			return errors.New("kubeContent type is malformed")
		}
		if kind == "" && (target["resource"] == "" || target["version"] == "") {
			return errors.New("kubeContent type is missing")
		}

		if kind == "Secret" && (apiVersion == "v1" || apiVersion == "") {
			isSecret = true
		}
		if _, hasItems := object["items"]; (isSecret && hasItems) || kind == "SecretList" || kind == "List" {
			return errors.New("kubeContent must be a single object")
		}
		if isSecret {
			if _, ok := object["metadata"].(map[string]any); !ok && object["metadata"] != nil {
				return errors.New("kubeContent metadata is malformed")
			}
			kubeapplierapihelpers.RedactSecret(&unstructured.Unstructured{Object: object})
		}
	}
	if !isSecret {
		return nil
	}
	// Apply errors can still contain the manifest after a Delete clears kubeContent.
	conditions, ok := status["conditions"].([]any)
	if !ok && status["conditions"] != nil {
		return errors.New("status.conditions is malformed")
	}
	for _, condition := range conditions {
		fields, ok := condition.(map[string]any)
		if !ok {
			return errors.New("status condition is malformed")
		}
		delete(fields, "message")
	}
	return nil
}

func resourceIDToString(id *azcorearm.ResourceID) string {
	if id == nil {
		return "<missing>"
	}
	return id.String()
}
