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

	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/utils"
)

// BillingRecordCRUD reads, writes and deletes billing records within one
// subscription partition. It runs the same Cosmos operations as BillingDocCRUD,
// plus a delete, and converts between records and stored documents, so callers
// never depend on the stored document layout.
type BillingRecordCRUD interface {
	// Get returns the billing record whose name (its Cosmos document ID) is name.
	Get(ctx context.Context, name string) (*billingapi.BillingRecord, error)

	// List returns an iterator over every billing record in the subscription,
	// including records whose billing has been cut off.
	List(ctx context.Context) (cosmosstorageutils.DBClientIterator[billingapi.BillingRecord], error)

	// ListActive lists the records in the subscription that have no deletion time.
	ListActive(ctx context.Context) ([]*billingapi.BillingRecord, error)

	// ListActiveForCluster lists the active records that bill the given cluster.
	ListActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID) ([]*billingapi.BillingRecord, error)

	// Create stores a new billing record.
	Create(ctx context.Context, record *billingapi.BillingRecord) error

	// Patch makes the patch's changes to the record named name.
	Patch(ctx context.Context, name string, patch BillingRecordPatch) error

	// PatchActiveForCluster makes the patch's changes to every active record
	// that bills the given cluster. It returns a not found error if there are none.
	PatchActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID, patch BillingRecordPatch) error

	// Delete removes the record named name. Only the HCP Billing service deletes
	// billing records, after it has finished billing them.
	Delete(ctx context.Context, name string) error
}

// NewBillingRecordCRUD returns a BillingRecordCRUD for one subscription.
func NewBillingRecordCRUD(containerClient *azcosmos.ContainerClient, subscriptionID string) BillingRecordCRUD {
	return newBillingRecordCRUD(&billingDocCRUD{containerClient: containerClient, subscriptionID: subscriptionID})
}

// NewBillingRecordGlobalLister lists billing records across all subscriptions.
// A stored document that can be decoded but not converted to a billing record,
// such as one without a subscription, is logged and skipped. A document that
// cannot be decoded, and errors from Cosmos, stop the iteration.
func NewBillingRecordGlobalLister(containerClient *azcosmos.ContainerClient) cosmosstorageutils.GlobalLister[billingapi.BillingRecord] {
	return newBillingRecordGlobalLister(&cosmosBillingGlobalLister{containerClient: containerClient})
}

// NewBillingRecordLocationLister lists the billing records of one Azure location
// across all subscriptions. The location is matched without regard to case.
// Stored documents that cannot be read are skipped and reported; see
// BillingRecordLocationIterator.
func NewBillingRecordLocationLister(containerClient *azcosmos.ContainerClient, location string) BillingRecordLocationLister {
	return &billingRecordLocationLister{docs: &cosmosBillingLocationLister{containerClient: containerClient, location: location}}
}

// BillingRecordLocationLister lists the billing records of one Azure location.
type BillingRecordLocationLister interface {
	List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (BillingRecordLocationIterator, error)
}

// BillingRecordLocationIterator iterates over the billing records of one Azure
// location. Unlike the other billing record iterators, it does not stop at a
// stored document that cannot be decoded or converted to a billing record. It
// skips the document, reports it in Unreadable, and returns the records after
// it. GetError reports errors from Cosmos, which still stop the iteration.
type BillingRecordLocationIterator interface {
	cosmosstorageutils.DBClientIterator[billingapi.BillingRecord]

	// Unreadable returns the documents skipped so far, in the order they were
	// read. Call it after the for/range loop over Items.
	Unreadable() []UnreadableBillingDocument
}

// UnreadableBillingDocument is a stored billing document that could not be read
// as a billing record.
type UnreadableBillingDocument struct {
	// ID is the document's Cosmos ID, or empty if the ID could not be read either.
	ID string
	// Err is why the document could not be read.
	Err error
}

// billingDocStore is the document layer that billingRecordCRUD converts records for.
type billingDocStore interface {
	BillingDocCRUD
	deleteByID(ctx context.Context, billingDocID string) error
}

type billingRecordCRUD struct {
	docs billingDocStore
}

var _ BillingRecordCRUD = &billingRecordCRUD{}

func newBillingRecordCRUD(docs billingDocStore) *billingRecordCRUD {
	return &billingRecordCRUD{docs: docs}
}

func (c *billingRecordCRUD) Get(ctx context.Context, name string) (*billingapi.BillingRecord, error) {
	// Errors are returned unwrapped so callers can still test for not found.
	doc, err := c.docs.GetByID(ctx, name)
	if err != nil {
		return nil, err
	}
	return billingDocumentToRecord(doc)
}

func (c *billingRecordCRUD) List(ctx context.Context) (cosmosstorageutils.DBClientIterator[billingapi.BillingRecord], error) {
	docs, err := c.docs.List(ctx)
	if err != nil {
		return nil, err
	}
	return &billingRecordIterator{docs: docs}, nil
}

func (c *billingRecordCRUD) ListActive(ctx context.Context) ([]*billingapi.BillingRecord, error) {
	docs, err := c.docs.ListActive(ctx)
	if err != nil {
		return nil, err
	}
	return billingDocumentsToRecords(docs)
}

func (c *billingRecordCRUD) ListActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID) ([]*billingapi.BillingRecord, error) {
	docs, err := c.docs.ListActiveForCluster(ctx, clusterResourceID)
	if err != nil {
		return nil, err
	}
	return billingDocumentsToRecords(docs)
}

func (c *billingRecordCRUD) Create(ctx context.Context, record *billingapi.BillingRecord) error {
	if record == nil {
		return errors.New("billing record is nil")
	}
	doc, err := billingRecordToDocument(record)
	if err != nil {
		return err
	}
	return c.docs.Create(ctx, doc)
}

func (c *billingRecordCRUD) Patch(ctx context.Context, name string, patch BillingRecordPatch) error {
	return c.docs.PatchByID(ctx, name, patch.ops)
}

func (c *billingRecordCRUD) PatchActiveForCluster(ctx context.Context, clusterResourceID *azcorearm.ResourceID, patch BillingRecordPatch) error {
	return c.docs.PatchByClusterID(ctx, clusterResourceID, patch.ops)
}

func (c *billingRecordCRUD) Delete(ctx context.Context, name string) error {
	return c.docs.deleteByID(ctx, name)
}

func billingDocumentsToRecords(docs []*BillingDocument) ([]*billingapi.BillingRecord, error) {
	var records []*billingapi.BillingRecord
	for _, doc := range docs {
		record, err := billingDocumentToRecord(doc)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

type billingRecordGlobalLister struct {
	docs cosmosstorageutils.GlobalLister[BillingDocument]
}

var _ cosmosstorageutils.GlobalLister[billingapi.BillingRecord] = &billingRecordGlobalLister{}

func newBillingRecordGlobalLister(docs cosmosstorageutils.GlobalLister[BillingDocument]) *billingRecordGlobalLister {
	return &billingRecordGlobalLister{docs: docs}
}

// List lists all billing records. The billing document lister that came before
// records listed every document it could decode, so a document that can be
// decoded but not converted to a record is logged and skipped instead of
// stopping the list. A document that cannot be decoded still stops it.
func (l *billingRecordGlobalLister) List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (cosmosstorageutils.DBClientIterator[billingapi.BillingRecord], error) {
	docs, err := l.docs.List(ctx, options)
	if err != nil {
		return nil, err
	}
	logger := utils.LoggerFromContext(ctx)
	return &billingRecordIterator{docs: docs, onUnreadable: func(doc UnreadableBillingDocument) {
		logger.Error(doc.Err, "skipped a billing document that cannot be converted to a billing record", "billingDocumentId", doc.ID)
	}}, nil
}

type billingRecordLocationLister struct {
	docs *cosmosBillingLocationLister
}

var _ BillingRecordLocationLister = &billingRecordLocationLister{}

func (l *billingRecordLocationLister) List(ctx context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (BillingRecordLocationIterator, error) {
	iter := &billingRecordLocationIterator{}
	docs, err := l.docs.List(ctx, options, iter.skip)
	if err != nil {
		return nil, err
	}
	iter.billingRecordIterator = billingRecordIterator{docs: docs, onUnreadable: iter.skip}
	return iter, nil
}

// billingRecordLocationIterator collects both kinds of unreadable documents:
// those that cannot be decoded and those that cannot be converted to a record.
type billingRecordLocationIterator struct {
	billingRecordIterator
	unreadable []UnreadableBillingDocument
}

var _ BillingRecordLocationIterator = &billingRecordLocationIterator{}

func (it *billingRecordLocationIterator) skip(doc UnreadableBillingDocument) {
	it.unreadable = append(it.unreadable, doc)
}

func (it *billingRecordLocationIterator) Unreadable() []UnreadableBillingDocument {
	return it.unreadable
}

// billingRecordIterator converts the documents of a billing document iterator
// into records. A document that cannot be converted stops the iteration and
// is reported by GetError, the same way an undecodable document is today,
// unless onUnreadable is set.
type billingRecordIterator struct {
	docs cosmosstorageutils.DBClientIterator[BillingDocument]
	err  error

	// onUnreadable, when set, is given each document that cannot be converted,
	// and the iteration continues instead of stopping.
	onUnreadable func(UnreadableBillingDocument)
}

var _ cosmosstorageutils.DBClientIterator[billingapi.BillingRecord] = &billingRecordIterator{}

func (it *billingRecordIterator) Items(ctx context.Context) cosmosstorageutils.DBClientIteratorItem[billingapi.BillingRecord] {
	return func(yield func(string, *billingapi.BillingRecord) bool) {
		for name, doc := range it.docs.Items(ctx) {
			record, err := billingDocumentToRecord(doc)
			if err != nil {
				if it.onUnreadable != nil {
					it.onUnreadable(UnreadableBillingDocument{ID: name, Err: err})
					continue
				}
				it.err = err
				return
			}
			if !yield(name, record) {
				return
			}
		}
	}
}

func (it *billingRecordIterator) GetContinuationToken() string {
	return it.docs.GetContinuationToken()
}

func (it *billingRecordIterator) GetError() error {
	if it.err != nil {
		return it.err
	}
	return it.docs.GetError()
}
