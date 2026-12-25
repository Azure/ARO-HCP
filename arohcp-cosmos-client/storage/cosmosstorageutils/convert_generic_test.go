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
	"bytes"
	"encoding/json"
	"testing"

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/coreapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/metadataapi"
)

func TestOperationFailureStaysInternalOnRoundTrip(t *testing.T) {
	op := NewOperation(coreapi.OperationRequestCreate, metadataapi.Must(azcorearm.ParseResourceID(testClusterResourceID)), metadataapi.InternalID{}, "eastus", "tenant", "client", "", nil)
	op.Status = coreapi.ProvisioningStateFailed
	op.Error = &coreapi.CloudErrorBody{Code: coreapi.CloudErrorCodeInvalidResource, Message: "public error"}
	original := metadataapi.Must(coreapi.MarshalJSON(ToStatus(op)))
	roundTrip := func(op *coreapi.Operation) *coreapi.Operation {
		t.Helper()
		wire := metadataapi.Must(json.Marshal(metadataapi.Must(InternalToCosmosGeneric(op))))
		if bytes.Contains(wire, []byte(`"failure"`)) != (op.Failure != nil) {
			t.Fatal("failure must be omitted on legacy documents and present for classified failures")
		}
		var stored GenericDocument[coreapi.Operation]
		if err := json.Unmarshal(wire, &stored); err != nil {
			t.Fatal(err)
		}
		saved := metadataapi.Must(CosmosGenericToInternal(&stored))
		if !bytes.Equal(original, metadataapi.Must(coreapi.MarshalJSON(ToStatus(saved)))) {
			t.Fatal("internal attribution changed the ARM operation status")
		}
		return saved
	}
	legacy := roundTrip(op)
	if legacy.Failure != nil {
		t.Fatal("reading a legacy failure must not invent an attribution")
	}
	legacy.Failure = &coreapi.OperationFailure{
		Class: coreapi.OperationFailureClassCustomer, Reason: "MissingRequiredPermissions",
		Source: "ControlPlaneIdentitiesPermissionsClusterValidation", MappingVersion: 1,
	}
	classified := roundTrip(legacy)
	replacement := classified.DeepCopy()
	if replacement.Failure == nil || *replacement.Failure != *legacy.Failure || replacement.Failure == classified.Failure {
		t.Fatal("document replacement must preserve an independent copy of the original failure")
	}
}

func TestTimeToLiveForInternal(t *testing.T) {
	tests := []struct {
		name string
		obj  any
		want int
	}{
		{
			name: "operations are TTL-governed",
			obj:  &coreapi.Operation{},
			want: operationTimeToLive,
		},
		{
			name: "clusters have no TTL",
			obj:  &coreapi.Cluster{},
			want: 0,
		},
		{
			name: "node pools have no TTL",
			obj:  &coreapi.NodePool{},
			want: 0,
		},
		{
			name: "subscriptions have no TTL",
			obj:  &coreapi.Subscription{},
			want: 0,
		},
		{
			name: "nil has no TTL",
			obj:  nil,
			want: 0,
		},
		{
			name: "typed nil operation pointer has no TTL",
			obj:  (*coreapi.Operation)(nil),
			want: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TimeToLiveForInternal(tt.obj); got != tt.want {
				t.Errorf("TimeToLiveForInternal(%T) = %d, want %d", tt.obj, got, tt.want)
			}
		})
	}
}
