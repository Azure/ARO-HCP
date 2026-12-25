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
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	azcorearm "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/billingapi"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/storage/cosmosstorageutils"
	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/utils"
)

// fakeBillingDocCRUD stands in for the document operations that
// BillingRecordCRUD calls, returning fixed results and recording its inputs.
type fakeBillingDocCRUD struct {
	doc      *billingDocument
	docs     []*billingDocument
	iterator *fakeBillingDocIterator
	err      error

	gotName      string
	gotClusterID *azcorearm.ResourceID
	gotPatch     *billingDocumentPatchOperations
	created      *billingDocument
	deleted      string
}

var _ billingDocStore = &fakeBillingDocCRUD{}

func (f *fakeBillingDocCRUD) DeleteByID(_ context.Context, billingDocID string) error {
	f.deleted = billingDocID
	return f.err
}

func (f *fakeBillingDocCRUD) Create(_ context.Context, doc *billingDocument) error {
	f.created = doc
	return f.err
}

func (f *fakeBillingDocCRUD) PatchByID(_ context.Context, billingDocID string, ops billingDocumentPatchOperations) error {
	f.gotName = billingDocID
	f.gotPatch = &ops
	return f.err
}

func (f *fakeBillingDocCRUD) PatchByClusterID(_ context.Context, clusterResourceID *azcorearm.ResourceID, ops billingDocumentPatchOperations) error {
	f.gotClusterID = clusterResourceID
	f.gotPatch = &ops
	return f.err
}

func (f *fakeBillingDocCRUD) GetByID(_ context.Context, billingDocID string) (*billingDocument, error) {
	f.gotName = billingDocID
	return f.doc, f.err
}

func (f *fakeBillingDocCRUD) List(context.Context) (cosmosstorageutils.DBClientIterator[billingDocument], error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.iterator, nil
}

func (f *fakeBillingDocCRUD) ListActive(context.Context) ([]*billingDocument, error) {
	return f.docs, f.err
}

func (f *fakeBillingDocCRUD) ListActiveForCluster(_ context.Context, clusterResourceID *azcorearm.ResourceID) ([]*billingDocument, error) {
	f.gotClusterID = clusterResourceID
	return f.docs, f.err
}

type fakeBillingDocIterator struct {
	docs              []*billingDocument
	err               error
	continuationToken string
}

func (f *fakeBillingDocIterator) Items(context.Context) cosmosstorageutils.DBClientIteratorItem[billingDocument] {
	return func(yield func(string, *billingDocument) bool) {
		for _, doc := range f.docs {
			if !yield(doc.ID, doc) {
				return
			}
		}
	}
}

func (f *fakeBillingDocIterator) GetContinuationToken() string {
	return f.continuationToken
}

func (f *fakeBillingDocIterator) GetError() error {
	return f.err
}

type fakeBillingDocGlobalLister struct {
	iterator   *fakeBillingDocIterator
	err        error
	gotOptions *cosmosstorageutils.DBClientListResourceDocsOptions
}

func (f *fakeBillingDocGlobalLister) List(_ context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (cosmosstorageutils.DBClientIterator[billingDocument], error) {
	f.gotOptions = options
	if f.err != nil {
		return nil, f.err
	}
	return f.iterator, nil
}

func testBillingDocument(t *testing.T, name string) *billingDocument {
	t.Helper()
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err, "parsing the test cluster resource ID")
	doc := newBillingDocument(name, clusterResourceID)
	doc.CosmosETag = azcore.ETag("etag-" + name)
	doc.CosmosTimestamp = 1788199837
	doc.CreationTime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	doc.Location = "eastus"
	return doc
}

// unconvertibleBillingDocument has no subscription, so it cannot be given a record ID.
func unconvertibleBillingDocument() *billingDocument {
	return &billingDocument{BaseDocument: cosmosstorageutils.BaseDocument{ID: "uid-bad"}}
}

func requireRecordFor(t *testing.T, doc *billingDocument, record *billingapi.BillingRecord) {
	t.Helper()
	wantID, err := storedRecordResourceID(doc.SubscriptionID, doc.ID)
	require.NoError(t, err, "building the expected record ID")
	require.NotNil(t, record, "there must be a record")
	require.Empty(t, cmp.Diff(wantID.String(), record.ResourceID.String()), "the record ID must come from the document's subscription and ID")
	require.Empty(t, cmp.Diff(doc.CosmosETag, record.CosmosETag), "the record must keep the document's ETag")
	require.Empty(t, cmp.Diff(int64(doc.CosmosTimestamp), record.CosmosTimestamp), "the record must keep the document's _ts")
	require.Empty(t, cmp.Diff(doc.ResourceID.String(), record.ClusterResourceID.String()), "the record must keep the document's cluster resource ID")
	require.Empty(t, cmp.Diff(doc.Location, record.Location), "the record must keep the document's location")
	require.Empty(t, cmp.Diff(doc.CreationTime, record.CreationTime), "the record must keep the document's creation time")
}

func collectRecords(t *testing.T, iter cosmosstorageutils.DBClientIterator[billingapi.BillingRecord]) ([]string, []*billingapi.BillingRecord) {
	t.Helper()
	var names []string
	var records []*billingapi.BillingRecord
	for name, record := range iter.Items(t.Context()) {
		names = append(names, name)
		records = append(records, record)
	}
	return names, records
}

func TestBillingRecordCRUDGet(t *testing.T) {
	doc := testBillingDocument(t, "uid-1")
	fake := &fakeBillingDocCRUD{doc: doc}

	record, err := newBillingRecordCRUD(fake).Get(t.Context(), "uid-1")
	require.NoError(t, err, "getting the record")
	require.Empty(t, cmp.Diff("uid-1", fake.gotName), "Get must read the document with the record's name")
	requireRecordFor(t, doc, record)
}

func TestBillingRecordCRUDGetReturnsStorageErrorsUnchanged(t *testing.T) {
	fake := &fakeBillingDocCRUD{err: cosmosstorageutils.NewNotFoundError()}

	_, err := newBillingRecordCRUD(fake).Get(t.Context(), "uid-1")
	require.True(t, cosmosstorageutils.IsNotFoundError(err), "callers must still detect not found, got %v", err)
}

func TestBillingRecordCRUDGetRejectsUnconvertibleDocument(t *testing.T) {
	fake := &fakeBillingDocCRUD{doc: unconvertibleBillingDocument()}

	_, err := newBillingRecordCRUD(fake).Get(t.Context(), "uid-bad")
	require.ErrorContains(t, err, `billing document "uid-bad"`, "the error must name the document that cannot become a record")
}

func TestBillingRecordCRUDListActive(t *testing.T) {
	storageErr := errors.New("cosmos unavailable")
	for _, tc := range []struct {
		name    string
		list    func(t *testing.T, crud BillingRecordCRUD) ([]*billingapi.BillingRecord, error)
		checkID bool
	}{
		{
			name: "ListActive",
			list: func(t *testing.T, crud BillingRecordCRUD) ([]*billingapi.BillingRecord, error) {
				return crud.ListActive(t.Context())
			},
		},
		{
			name: "ListActiveForCluster",
			list: func(t *testing.T, crud BillingRecordCRUD) ([]*billingapi.BillingRecord, error) {
				clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
				require.NoError(t, err, "parsing the test cluster resource ID")
				return crud.ListActiveForCluster(t.Context(), clusterResourceID)
			},
			checkID: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("converts every document in order", func(t *testing.T) {
				docs := []*billingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
				fake := &fakeBillingDocCRUD{docs: docs}

				records, err := tc.list(t, newBillingRecordCRUD(fake))
				require.NoError(t, err, "listing the active records")
				require.Len(t, records, len(docs), "every document must become a record")
				for i := range docs {
					requireRecordFor(t, docs[i], records[i])
				}
				if tc.checkID {
					require.Empty(t, cmp.Diff(testClusterResourceIDString, fake.gotClusterID.String()), "the cluster's records must be listed by its resource ID")
				}
			})

			t.Run("returns nil when there are no documents", func(t *testing.T) {
				records, err := tc.list(t, newBillingRecordCRUD(&fakeBillingDocCRUD{}))
				require.NoError(t, err, "listing an empty partition")
				require.Nil(t, records, "no documents must give nil, not an empty list")
			})

			t.Run("returns storage errors", func(t *testing.T) {
				_, err := tc.list(t, newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}))
				require.ErrorIs(t, err, storageErr, "storage errors must be returned")
			})

			t.Run("rejects an unconvertible document", func(t *testing.T) {
				fake := &fakeBillingDocCRUD{docs: []*billingDocument{testBillingDocument(t, "uid-1"), unconvertibleBillingDocument()}}
				_, err := tc.list(t, newBillingRecordCRUD(fake))
				require.ErrorContains(t, err, `billing document "uid-bad"`, "the error must name the document that cannot become a record")
			})
		})
	}
}

func TestBillingRecordCRUDList(t *testing.T) {
	t.Run("converts every document and keeps document names as keys", func(t *testing.T) {
		docs := []*billingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
		fake := &fakeBillingDocCRUD{iterator: &fakeBillingDocIterator{docs: docs}}

		iter, err := newBillingRecordCRUD(fake).List(t.Context())
		require.NoError(t, err, "starting the listing")
		names, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError(), "reading the documents")
		require.Empty(t, cmp.Diff([]string{"uid-1", "uid-2"}, names), "the records must be keyed by their document names, in order")
		for i := range docs {
			requireRecordFor(t, docs[i], records[i])
		}
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		_, err := newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}).List(t.Context())
		require.ErrorIs(t, err, storageErr, "storage errors must be returned")
	})
}

func TestBillingRecordIterator(t *testing.T) {
	t.Run("stops at an unconvertible document and reports it", func(t *testing.T) {
		docs := []*billingDocument{testBillingDocument(t, "uid-1"), unconvertibleBillingDocument(), testBillingDocument(t, "uid-3")}
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{docs: docs}}

		names, _ := collectRecords(t, iter)
		require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "the iterator must stop before the document that cannot become a record")
		require.ErrorContains(t, iter.GetError(), `billing document "uid-bad"`, "the iterator error must name that document")
	})

	t.Run("reports errors from the document iterator", func(t *testing.T) {
		pageErr := errors.New("failed to read page")
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{err: pageErr}}

		collectRecords(t, iter)
		require.ErrorIs(t, iter.GetError(), pageErr, "the document iterator's error must be returned")
	})

	t.Run("returns the continuation token of the document iterator", func(t *testing.T) {
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{continuationToken: "next-page"}}
		require.Empty(t, cmp.Diff("next-page", iter.GetContinuationToken()), "the iterator must return the document iterator's continuation token")
	})

	t.Run("lets the caller stop early", func(t *testing.T) {
		docs := []*billingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{docs: docs}}

		var names []string
		for name := range iter.Items(t.Context()) {
			names = append(names, name)
			break
		}
		require.Empty(t, cmp.Diff([]string{"uid-1"}, names), "stopping early must return only the first record")
		require.NoError(t, iter.GetError(), "stopping early is not an error")
	})
}

func TestBillingRecordGlobalLister(t *testing.T) {
	t.Run("passes options through and converts every document", func(t *testing.T) {
		docs := []*billingDocument{testBillingDocument(t, "uid-1")}
		fake := &fakeBillingDocGlobalLister{iterator: &fakeBillingDocIterator{docs: docs}}
		pageSize := int32(10)
		options := &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize}

		iter, err := newBillingRecordGlobalLister(fake).List(t.Context(), options)
		require.NoError(t, err, "starting the listing")
		require.Same(t, options, fake.gotOptions, "the listing options must be passed through unchanged")
		_, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError(), "reading the documents")
		require.Len(t, records, 1, "the page must hold one record")
		requireRecordFor(t, docs[0], records[0])
	})

	t.Run("logs and skips a document that cannot be converted", func(t *testing.T) {
		docs := &fakeBillingDocIterator{}
		docs.docs = append(docs.docs, testBillingDocument(t, "uid-1"), unconvertibleBillingDocument(), testBillingDocument(t, "uid-3"))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := newBillingRecordGlobalLister(&fakeBillingDocGlobalLister{iterator: docs}).List(ctx, nil)
		require.NoError(t, err, "starting the listing")
		names, _ := collectRecords(t, iter)
		require.NoError(t, iter.GetError(), "a document that cannot be converted must not fail the list")
		require.Empty(t, cmp.Diff([]string{"uid-1", "uid-3"}, names), "the convertible documents must be listed, in order")
		require.Empty(t, cmp.Diff([]string{"uid-bad"}, skippedDocumentIDs(t, *logs)), "the unconvertible document must be logged as skipped")
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		_, err := newBillingRecordGlobalLister(&fakeBillingDocGlobalLister{err: storageErr}).List(t.Context(), nil)
		require.ErrorIs(t, err, storageErr, "storage errors must be returned")
	})
}

// contextWithJSONLogs returns a context whose logger collects JSON log lines.
func contextWithJSONLogs(t *testing.T) (context.Context, *[]string) {
	t.Helper()
	var logs []string
	logger := funcr.NewJSON(func(line string) { logs = append(logs, line) }, funcr.Options{})
	return utils.ContextWithLogger(t.Context(), logger), &logs
}

// skippedDocumentIDs returns the billing document ID of each log line about a
// skipped document, and checks that each line is an error with a reason.
func skippedDocumentIDs(t *testing.T, logs []string) []string {
	t.Helper()
	var ids []string
	for _, line := range logs {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry), "decoding a log line")
		if entry["msg"] != "skipped a billing document that cannot be converted to a billing record" {
			continue
		}
		require.NotEmpty(t, entry["error"], "the log line must say why the document was skipped")
		ids = append(ids, entry["billingDocumentId"].(string))
	}
	return ids
}

func TestBillingRecordCRUDCreate(t *testing.T) {
	t.Run("stores the record as today's document", func(t *testing.T) {
		doc := testBillingDocument(t, "uid-1")
		record, err := billingDocumentToRecord(doc)
		require.NoError(t, err, "converting the test document to a record")
		fake := &fakeBillingDocCRUD{}

		require.NoError(t, newBillingRecordCRUD(fake).Create(t.Context(), record), "creating the record")
		// Cosmos DB sets "_ts" itself when it saves the document.
		wantDoc := *doc
		wantDoc.CosmosTimestamp = 0
		want, err := json.Marshal(&wantDoc)
		require.NoError(t, err, "encoding the expected document")
		got, err := json.Marshal(fake.created)
		require.NoError(t, err, "encoding the created document")
		requireEqualJSON(t, string(want), string(got), "Create must store the record as today's document, without _ts")
	})

	t.Run("rejects a nil record", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.ErrorContains(t, newBillingRecordCRUD(fake).Create(t.Context(), nil), "billing record is nil", "a nil record must be refused")
		require.Nil(t, fake.created, "a refused record must not be stored")
	})

	t.Run("rejects a record without a record ID", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.ErrorContains(t, newBillingRecordCRUD(fake).Create(t.Context(), &billingapi.BillingRecord{}), "billing record has no resource ID", "a record without a record ID must be refused")
		require.Nil(t, fake.created, "a refused record must not be stored")
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		record, err := billingDocumentToRecord(testBillingDocument(t, "uid-1"))
		require.NoError(t, err, "converting the test document to a record")
		require.ErrorIs(t, newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}).Create(t.Context(), record), storageErr, "storage errors must be returned")
	})
}

func TestBillingRecordCRUDPatch(t *testing.T) {
	var patch BillingRecordPatch
	patch.SetDeletionTime(time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC))
	wantChanges, err := json.Marshal(patch.ops)
	require.NoError(t, err, "encoding the expected patch")
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err, "parsing the test cluster resource ID")

	t.Run("PatchActiveForCluster sends the changes for the cluster", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.NoError(t, newBillingRecordCRUD(fake).PatchActiveForCluster(t.Context(), clusterResourceID, patch), "patching the cluster's active records")
		require.Same(t, clusterResourceID, fake.gotClusterID, "the patch must be sent for the cluster's own resource ID")
		gotChanges, err := json.Marshal(fake.gotPatch)
		require.NoError(t, err, "encoding the sent patch")
		requireEqualJSON(t, string(wantChanges), string(gotChanges), "the patch must be sent unchanged")
	})

	t.Run("storage errors are returned unchanged", func(t *testing.T) {
		crud := newBillingRecordCRUD(&fakeBillingDocCRUD{err: cosmosstorageutils.NewNotFoundError()})
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Patch(t.Context(), "uid-1", patch)), "Patch must return not found unchanged")
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.PatchActiveForCluster(t.Context(), clusterResourceID, patch)), "PatchActiveForCluster must return not found unchanged")
	})
}
