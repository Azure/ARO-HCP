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

package corelisters

import (
	"context"

	"k8s.io/client-go/tools/cache"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/internal/database/listers/listerutils"
)

// BillingLister lists and gets billing records from an informer's indexer.
type BillingLister interface {
	List(ctx context.Context) ([]*billingapi.BillingRecord, error)
	// GetByID gets the record whose name, its Cosmos document ID, is billingDocID.
	GetByID(ctx context.Context, billingDocID string) (*billingapi.BillingRecord, error)
	ListForSubscription(ctx context.Context, subscriptionID string) ([]*billingapi.BillingRecord, error)
}

// billingRecordLister implements BillingLister backed by a SharedIndexInformer.
type billingRecordLister struct {
	indexer cache.Indexer
}

// NewBillingLister creates a BillingLister from a SharedIndexInformer's indexer.
func NewBillingLister(indexer cache.Indexer) BillingLister {
	return &billingRecordLister{
		indexer: indexer,
	}
}

func (l *billingRecordLister) List(ctx context.Context) ([]*billingapi.BillingRecord, error) {
	return listerutils.ListAll[billingapi.BillingRecord](l.indexer)
}

// GetByID retrieves a single billing record by its name.
// The store key is the lowercased name, the Cosmos document ID.
func (l *billingRecordLister) GetByID(ctx context.Context, billingDocID string) (*billingapi.BillingRecord, error) {
	return listerutils.GetByKey[billingapi.BillingRecord](l.indexer, billingDocID)
}

// ListForSubscription retrieves all billing records for a given subscription.
func (l *billingRecordLister) ListForSubscription(ctx context.Context, subscriptionID string) ([]*billingapi.BillingRecord, error) {
	return listerutils.ListFromIndex[billingapi.BillingRecord](l.indexer, BySubscription, subscriptionID)
}
