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
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosclient"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosratelimit"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/utils"
)

// BillingDBClient provides access to the Cosmos DB Billing container (separate from ARM resource documents).
type BillingDBClient interface {
	BillingRecords(subscriptionID string) BillingRecordCRUD
	BillingGlobalListers() BillingGlobalListers
}

// BillingGlobalListers exposes cross-partition listers for billing records (for informers).
type BillingGlobalListers interface {
	BillingRecords() cosmosstorageutils.GlobalLister[billingapi.BillingRecord]
}

type billingCosmosDBClient struct {
	billing *azcosmos.ContainerClient
}

var _ BillingDBClient = &billingCosmosDBClient{}

// NewBillingDBClient creates a Billing client with its own Cosmos pipeline bound to bucket.
func NewBillingDBClient(url, databaseName string, options cosmosclient.Options, bucket *cosmosratelimit.TokenBucket) (BillingDBClient, error) {
	database, err := cosmosclient.NewCosmosDatabaseClient(url, databaseName, options, bucket)
	if err != nil {
		return nil, err
	}
	billing, err := database.NewContainer(billingContainer)
	if err != nil {
		return nil, utils.TrackError(err)
	}
	return &billingCosmosDBClient{billing: billing}, nil
}

func (d *billingCosmosDBClient) BillingRecords(subscriptionID string) BillingRecordCRUD {
	return NewBillingRecordCRUD(d.billing, subscriptionID)
}

func (d *billingCosmosDBClient) BillingGlobalListers() BillingGlobalListers {
	return NewCosmosBillingGlobalListers(d.billing)
}

type cosmosBillingGlobalListers struct {
	billing *azcosmos.ContainerClient
}

var _ BillingGlobalListers = &cosmosBillingGlobalListers{}

// NewCosmosBillingGlobalListers builds BillingGlobalListers backed by the Billing container.
func NewCosmosBillingGlobalListers(billing *azcosmos.ContainerClient) BillingGlobalListers {
	return &cosmosBillingGlobalListers{billing: billing}
}

func (g *cosmosBillingGlobalListers) BillingRecords() cosmosstorageutils.GlobalLister[billingapi.BillingRecord] {
	return NewBillingRecordGlobalLister(g.billing)
}

const billingContainer = "Billing"
