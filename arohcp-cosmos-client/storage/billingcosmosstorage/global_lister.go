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

package billingcosmosstorage

import (
	"context"
	"errors"
	"strings"

	"k8s.io/utils/ptr"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
)

// cosmosBillingGlobalLister lists all billing documents across all partitions.
type cosmosBillingGlobalLister struct {
	containerClient *azcosmos.ContainerClient
}

func (l *cosmosBillingGlobalLister) List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (cosmosstorageutils.DBClientIterator[BillingDocument], error) {
	return listBillingDocuments(l.containerClient, "SELECT * FROM c", nil, options, nil), nil
}

// cosmosBillingLocationLister lists the billing documents of one Azure location
// across all partitions.
type cosmosBillingLocationLister struct {
	containerClient *azcosmos.ContainerClient
	location        string
}

// List lists the location's documents. Each document that cannot be decoded is
// given to onUnreadable and skipped.
func (l *cosmosBillingLocationLister) List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions, onUnreadable func(UnreadableBillingDocument)) (cosmosstorageutils.DBClientIterator[BillingDocument], error) {
	if l.location == "" {
		return nil, errors.New("location is required")
	}
	// The same case-insensitive match the HCP Billing service runs today.
	query := "SELECT * FROM c WHERE STRINGEQUALS(c.location, @location, true)"
	parameters := []azcosmos.QueryParameter{{Name: "@location", Value: strings.ToLower(l.location)}}
	return listBillingDocuments(l.containerClient, query, parameters, options, onUnreadable), nil
}

// listBillingDocuments runs a query across all partitions. A positive
// PageSizeHint returns one page and a continuation token for the next one.
// When onUnreadable is set, each document that cannot be decoded is given to
// it and skipped instead of stopping the iteration.
func listBillingDocuments(containerClient *azcosmos.ContainerClient, query string, parameters []azcosmos.QueryParameter, options *cosmosstorageutils.DBClientListResourceDocsOptions, onUnreadable func(UnreadableBillingDocument)) cosmosstorageutils.DBClientIterator[BillingDocument] {
	queryOptions := azcosmos.QueryOptions{
		PageSizeHint:    -1,
		QueryParameters: parameters,
	}
	if options != nil {
		if options.PageSizeHint != nil {
			queryOptions.PageSizeHint = max(*options.PageSizeHint, -1)
		}
		queryOptions.ContinuationToken = options.ContinuationToken
	}

	partitionKey := azcosmos.NewPartitionKey()
	pager := containerClient.NewQueryItemsPager(query, partitionKey, &queryOptions)

	var iter *queryBillingIterator
	if options != nil && ptr.Deref(options.PageSizeHint, -1) > 0 {
		iter = newQueryBillingSinglePageIterator(pager)
	} else {
		iter = newQueryBillingIterator(pager)
	}
	iter.onUnreadable = onUnreadable
	return iter
}
