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

package billingcosmosstoragetesting

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/billingcosmosstorage"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/internal/database/cosmosstoragetesting/corecosmosstoragetesting"
)

// mockBillingStore holds in-memory billing records for MockBillingDBClient,
// keyed by record name (the Cosmos document ID).
type mockBillingStore struct {
	mu      sync.RWMutex
	records map[string]*billingapi.BillingRecord
}

func newMockBillingStore() *mockBillingStore {
	return &mockBillingStore{
		records: make(map[string]*billingapi.BillingRecord),
	}
}

func (s *mockBillingStore) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = make(map[string]*billingapi.BillingRecord)
}

func (s *mockBillingStore) snapshot() map[string]*billingapi.BillingRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*billingapi.BillingRecord, len(s.records))
	for name, record := range s.records {
		out[name] = record
	}
	return out
}

// MockBillingDBClient implements billingcosmosstorage.BillingDBClient with an isolated in-memory store.
type MockBillingDBClient struct {
	store *mockBillingStore
}

var _ billingcosmosstorage.BillingDBClient = (*MockBillingDBClient)(nil)

// NewMockBillingDBClient returns a BillingDBClient with its own empty billing record store.
func NewMockBillingDBClient() *MockBillingDBClient {
	return &MockBillingDBClient{store: newMockBillingStore()}
}

// GetBillingRecords returns the stored billing records by name (for testing).
// The records are the stored values, so a test can change one to act as
// another writer; reads through BillingRecords return copies.
func (m *MockBillingDBClient) GetBillingRecords() map[string]*billingapi.BillingRecord {
	return m.store.snapshot()
}

// Clear removes all billing records (for testing). It does not affect a corecosmosstoragetesting.MockResourcesDBClient.
func (m *MockBillingDBClient) Clear() {
	m.store.clear()
}

func (m *MockBillingDBClient) BillingRecords(subscriptionID string) billingcosmosstorage.BillingRecordCRUD {
	return &mockBillingRecordCRUD{store: m.store, subscriptionID: subscriptionID}
}

func (m *MockBillingDBClient) BillingGlobalListers() billingcosmosstorage.BillingGlobalListers {
	return &mockBillingDBGlobalListers{store: m.store}
}

type mockBillingDBGlobalListers struct {
	store *mockBillingStore
}

var _ billingcosmosstorage.BillingGlobalListers = (*mockBillingDBGlobalListers)(nil)

func (g *mockBillingDBGlobalListers) BillingRecords() cosmosstorageutils.GlobalLister[billingapi.BillingRecord] {
	return &mockBillingGlobalLister{store: g.store}
}

// mockBillingRecordCRUD implements billingcosmosstorage.BillingRecordCRUD for testing.
type mockBillingRecordCRUD struct {
	store          *mockBillingStore
	subscriptionID string
}

var _ billingcosmosstorage.BillingRecordCRUD = &mockBillingRecordCRUD{}

func notFound() error {
	return &azcore.ResponseError{StatusCode: http.StatusNotFound}
}

// inSubscription reports whether record belongs to the CRUD's subscription,
// which Cosmos matches through the lowercased partition key.
func (m *mockBillingRecordCRUD) inSubscription(record *billingapi.BillingRecord) bool {
	return record.ResourceID != nil && strings.EqualFold(record.ResourceID.SubscriptionID, m.subscriptionID)
}

func isActive(record *billingapi.BillingRecord) bool {
	return record.DeletionTime == nil
}

func (m *mockBillingRecordCRUD) Get(ctx context.Context, name string) (*billingapi.BillingRecord, error) {
	m.store.mu.RLock()
	defer m.store.mu.RUnlock()

	record, exists := m.store.records[name]
	if !exists || !m.inSubscription(record) {
		return nil, notFound()
	}
	return record.DeepCopy(), nil
}

func (m *mockBillingRecordCRUD) List(ctx context.Context) (cosmosstorageutils.DBClientIterator[billingapi.BillingRecord], error) {
	return m.list(func(*billingapi.BillingRecord) bool { return true }), nil
}

func (m *mockBillingRecordCRUD) ListActive(ctx context.Context) ([]*billingapi.BillingRecord, error) {
	return m.listSlice(isActive), nil
}

func (m *mockBillingRecordCRUD) ListActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID) ([]*billingapi.BillingRecord, error) {
	return m.listSlice(func(record *billingapi.BillingRecord) bool {
		return isActive(record) && record.ClusterResourceID != nil &&
			strings.EqualFold(record.ClusterResourceID.String(), clusterResourceID.String())
	}), nil
}

func (m *mockBillingRecordCRUD) list(matches func(*billingapi.BillingRecord) bool) cosmosstorageutils.DBClientIterator[billingapi.BillingRecord] {
	records := m.listSlice(matches)
	names := make([]string, 0, len(records))
	for _, record := range records {
		names = append(names, record.ResourceID.Name)
	}
	return corecosmosstoragetesting.NewMockIterator(names, records)
}

func (m *mockBillingRecordCRUD) listSlice(matches func(*billingapi.BillingRecord) bool) []*billingapi.BillingRecord {
	m.store.mu.RLock()
	defer m.store.mu.RUnlock()

	var records []*billingapi.BillingRecord
	for _, record := range m.store.records {
		if m.inSubscription(record) && matches(record) {
			records = append(records, record.DeepCopy())
		}
	}
	return records
}

func (m *mockBillingRecordCRUD) Create(ctx context.Context, record *billingapi.BillingRecord) error {
	if record == nil {
		return errors.New("billing record is nil")
	}
	if record.ResourceID == nil {
		return errors.New("billing record has no resource ID")
	}
	if record.ClusterResourceID == nil {
		return errors.New("billing record has no cluster resource ID")
	}

	m.store.mu.Lock()
	defer m.store.mu.Unlock()

	name := record.ResourceID.Name
	if _, exists := m.store.records[name]; exists {
		return &azcore.ResponseError{StatusCode: http.StatusConflict}
	}

	// Store the record the way the billing client reads it back from Cosmos.
	created := record.DeepCopy()
	created.ExistingCosmosUID = name
	created.SetPartitionKey(created.ResourceID.SubscriptionID)
	created.InstanceVersion = 1
	created.CosmosETag = azcore.ETag(uuid.NewString())
	created.CosmosTimestamp = time.Now().Unix()
	m.store.records[name] = created
	return nil
}

func (m *mockBillingRecordCRUD) Patch(ctx context.Context, name string, patch billingcosmosstorage.BillingRecordPatch) error {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()

	record, exists := m.store.records[name]
	if !exists || !m.inSubscription(record) {
		return notFound()
	}

	// ApplyTo makes the same changes as the billing client and, like Cosmos,
	// rejects a change to a record that already has a deletion time.
	updated := record.DeepCopy()
	if err := patch.ApplyTo(updated); err != nil {
		return err
	}
	updated.CosmosETag = azcore.ETag(uuid.NewString())
	updated.CosmosTimestamp = time.Now().Unix()
	m.store.records[name] = updated
	return nil
}

func (m *mockBillingRecordCRUD) PatchActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID, patch billingcosmosstorage.BillingRecordPatch) error {
	records, err := m.ListActiveForCluster(ctx, clusterResourceID)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return notFound()
	}

	for _, record := range records {
		if err := m.Patch(ctx, record.ResourceID.Name, patch); err != nil {
			if cosmosstorageutils.IsNotFoundError(err) {
				continue
			}
			return err
		}
	}
	return nil
}

func (m *mockBillingRecordCRUD) Delete(ctx context.Context, name string) error {
	m.store.mu.Lock()
	defer m.store.mu.Unlock()

	record, exists := m.store.records[name]
	if !exists || !m.inSubscription(record) {
		return notFound()
	}
	delete(m.store.records, name)
	return nil
}
