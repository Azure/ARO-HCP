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
	doc      *BillingDocument
	docs     []*BillingDocument
	iterator *fakeBillingDocIterator
	err      error

	gotName      string
	gotClusterID *azcorearm.ResourceID
	gotPatch     *BillingDocumentPatchOperations
	created      *BillingDocument
	deleted      string
}

var _ billingDocStore = &fakeBillingDocCRUD{}

func (f *fakeBillingDocCRUD) deleteByID(_ context.Context, billingDocID string) error {
	f.deleted = billingDocID
	return f.err
}

func (f *fakeBillingDocCRUD) Create(_ context.Context, doc *BillingDocument) error {
	f.created = doc
	return f.err
}

func (f *fakeBillingDocCRUD) PatchByID(_ context.Context, billingDocID string, ops BillingDocumentPatchOperations) error {
	f.gotName = billingDocID
	f.gotPatch = &ops
	return f.err
}

func (f *fakeBillingDocCRUD) PatchByClusterID(_ context.Context, clusterResourceID *azcorearm.ResourceID, ops BillingDocumentPatchOperations) error {
	f.gotClusterID = clusterResourceID
	f.gotPatch = &ops
	return f.err
}

func (f *fakeBillingDocCRUD) GetByID(_ context.Context, billingDocID string) (*BillingDocument, error) {
	f.gotName = billingDocID
	return f.doc, f.err
}

func (f *fakeBillingDocCRUD) List(context.Context) (cosmosstorageutils.DBClientIterator[BillingDocument], error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.iterator, nil
}

func (f *fakeBillingDocCRUD) ListActive(context.Context) ([]*BillingDocument, error) {
	return f.docs, f.err
}

func (f *fakeBillingDocCRUD) ListActiveForCluster(_ context.Context, clusterResourceID *azcorearm.ResourceID) ([]*BillingDocument, error) {
	f.gotClusterID = clusterResourceID
	return f.docs, f.err
}

type fakeBillingDocIterator struct {
	docs              []*BillingDocument
	err               error
	continuationToken string
}

func (f *fakeBillingDocIterator) Items(context.Context) cosmosstorageutils.DBClientIteratorItem[BillingDocument] {
	return func(yield func(string, *BillingDocument) bool) {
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

func (f *fakeBillingDocGlobalLister) List(_ context.Context, options *cosmosstorageutils.DBClientListResourceDocsOptions) (cosmosstorageutils.DBClientIterator[BillingDocument], error) {
	f.gotOptions = options
	if f.err != nil {
		return nil, f.err
	}
	return f.iterator, nil
}

func testBillingDocument(t *testing.T, name string) *BillingDocument {
	t.Helper()
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err)
	doc := NewBillingDocument(name, clusterResourceID)
	doc.CosmosETag = azcore.ETag("etag-" + name)
	doc.CosmosTimestamp = 1788199837
	doc.CreationTime = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	doc.Location = "eastus"
	return doc
}

// unconvertibleBillingDocument has no subscription, so it cannot be given a record ID.
func unconvertibleBillingDocument() *BillingDocument {
	return &BillingDocument{BaseDocument: cosmosstorageutils.BaseDocument{ID: "uid-bad"}}
}

func requireRecordFor(t *testing.T, doc *BillingDocument, record *billingapi.BillingRecord) {
	t.Helper()
	wantID, err := storedRecordResourceID(doc.SubscriptionID, doc.ID)
	require.NoError(t, err)
	require.NotNil(t, record)
	require.Equal(t, wantID.String(), record.ResourceID.String())
	require.Equal(t, doc.CosmosETag, record.CosmosETag)
	require.Equal(t, int64(doc.CosmosTimestamp), record.CosmosTimestamp)
	require.Equal(t, doc.ResourceID.String(), record.ClusterResourceID.String())
	require.Equal(t, doc.Location, record.Location)
	require.Equal(t, doc.CreationTime, record.CreationTime)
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
	require.NoError(t, err)
	require.Equal(t, "uid-1", fake.gotName)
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
	require.ErrorContains(t, err, `billing document "uid-bad"`)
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
				require.NoError(t, err)
				return crud.ListActiveForCluster(t.Context(), clusterResourceID)
			},
			checkID: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("converts every document in order", func(t *testing.T) {
				docs := []*BillingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
				fake := &fakeBillingDocCRUD{docs: docs}

				records, err := tc.list(t, newBillingRecordCRUD(fake))
				require.NoError(t, err)
				require.Len(t, records, len(docs))
				for i := range docs {
					requireRecordFor(t, docs[i], records[i])
				}
				if tc.checkID {
					require.Equal(t, testClusterResourceIDString, fake.gotClusterID.String())
				}
			})

			t.Run("returns nil when there are no documents", func(t *testing.T) {
				records, err := tc.list(t, newBillingRecordCRUD(&fakeBillingDocCRUD{}))
				require.NoError(t, err)
				require.Nil(t, records)
			})

			t.Run("returns storage errors", func(t *testing.T) {
				_, err := tc.list(t, newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}))
				require.ErrorIs(t, err, storageErr)
			})

			t.Run("rejects an unconvertible document", func(t *testing.T) {
				fake := &fakeBillingDocCRUD{docs: []*BillingDocument{testBillingDocument(t, "uid-1"), unconvertibleBillingDocument()}}
				_, err := tc.list(t, newBillingRecordCRUD(fake))
				require.ErrorContains(t, err, `billing document "uid-bad"`)
			})
		})
	}
}

func TestBillingRecordCRUDList(t *testing.T) {
	t.Run("converts every document and keeps document names as keys", func(t *testing.T) {
		docs := []*BillingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
		fake := &fakeBillingDocCRUD{iterator: &fakeBillingDocIterator{docs: docs}}

		iter, err := newBillingRecordCRUD(fake).List(t.Context())
		require.NoError(t, err)
		names, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError())
		require.Equal(t, []string{"uid-1", "uid-2"}, names)
		for i := range docs {
			requireRecordFor(t, docs[i], records[i])
		}
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		_, err := newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}).List(t.Context())
		require.ErrorIs(t, err, storageErr)
	})
}

func TestBillingRecordIterator(t *testing.T) {
	t.Run("stops at an unconvertible document and reports it", func(t *testing.T) {
		docs := []*BillingDocument{testBillingDocument(t, "uid-1"), unconvertibleBillingDocument(), testBillingDocument(t, "uid-3")}
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{docs: docs}}

		names, _ := collectRecords(t, iter)
		require.Equal(t, []string{"uid-1"}, names)
		require.ErrorContains(t, iter.GetError(), `billing document "uid-bad"`)
	})

	t.Run("reports errors from the document iterator", func(t *testing.T) {
		pageErr := errors.New("failed to read page")
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{err: pageErr}}

		collectRecords(t, iter)
		require.ErrorIs(t, iter.GetError(), pageErr)
	})

	t.Run("returns the continuation token of the document iterator", func(t *testing.T) {
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{continuationToken: "next-page"}}
		require.Equal(t, "next-page", iter.GetContinuationToken())
	})

	t.Run("lets the caller stop early", func(t *testing.T) {
		docs := []*BillingDocument{testBillingDocument(t, "uid-1"), testBillingDocument(t, "uid-2")}
		iter := &billingRecordIterator{docs: &fakeBillingDocIterator{docs: docs}}

		var names []string
		for name := range iter.Items(t.Context()) {
			names = append(names, name)
			break
		}
		require.Equal(t, []string{"uid-1"}, names)
		require.NoError(t, iter.GetError())
	})
}

func TestBillingRecordGlobalLister(t *testing.T) {
	t.Run("passes options through and converts every document", func(t *testing.T) {
		docs := []*BillingDocument{testBillingDocument(t, "uid-1")}
		fake := &fakeBillingDocGlobalLister{iterator: &fakeBillingDocIterator{docs: docs}}
		pageSize := int32(10)
		options := &cosmosstorageutils.DBClientListResourceDocsOptions{PageSizeHint: &pageSize}

		iter, err := newBillingRecordGlobalLister(fake).List(t.Context(), options)
		require.NoError(t, err)
		require.Same(t, options, fake.gotOptions)
		_, records := collectRecords(t, iter)
		require.NoError(t, iter.GetError())
		require.Len(t, records, 1)
		requireRecordFor(t, docs[0], records[0])
	})

	t.Run("logs and skips a document that cannot be converted", func(t *testing.T) {
		docs := &fakeBillingDocIterator{}
		docs.docs = append(docs.docs, testBillingDocument(t, "uid-1"), unconvertibleBillingDocument(), testBillingDocument(t, "uid-3"))
		ctx, logs := contextWithJSONLogs(t)

		iter, err := newBillingRecordGlobalLister(&fakeBillingDocGlobalLister{iterator: docs}).List(ctx, nil)
		require.NoError(t, err)
		names, _ := collectRecords(t, iter)
		require.NoError(t, iter.GetError())
		require.Equal(t, []string{"uid-1", "uid-3"}, names)
		require.Equal(t, []string{"uid-bad"}, skippedDocumentIDs(t, *logs))
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		_, err := newBillingRecordGlobalLister(&fakeBillingDocGlobalLister{err: storageErr}).List(t.Context(), nil)
		require.ErrorIs(t, err, storageErr)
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
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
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
		require.NoError(t, err)
		fake := &fakeBillingDocCRUD{}

		require.NoError(t, newBillingRecordCRUD(fake).Create(t.Context(), record))
		// Cosmos DB sets "_ts" itself when it saves the document.
		wantDoc := *doc
		wantDoc.CosmosTimestamp = 0
		want, err := json.Marshal(&wantDoc)
		require.NoError(t, err)
		got, err := json.Marshal(fake.created)
		require.NoError(t, err)
		require.JSONEq(t, string(want), string(got))
	})

	t.Run("rejects a nil record", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.ErrorContains(t, newBillingRecordCRUD(fake).Create(t.Context(), nil), "billing record is nil")
		require.Nil(t, fake.created)
	})

	t.Run("rejects a record without a record ID", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.ErrorContains(t, newBillingRecordCRUD(fake).Create(t.Context(), &billingapi.BillingRecord{}), "billing record has no resource ID")
		require.Nil(t, fake.created)
	})

	t.Run("returns storage errors", func(t *testing.T) {
		storageErr := errors.New("cosmos unavailable")
		record, err := billingDocumentToRecord(testBillingDocument(t, "uid-1"))
		require.NoError(t, err)
		require.ErrorIs(t, newBillingRecordCRUD(&fakeBillingDocCRUD{err: storageErr}).Create(t.Context(), record), storageErr)
	})
}

func TestBillingRecordCRUDPatch(t *testing.T) {
	var patch BillingRecordPatch
	patch.SetDeletionTime(time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC))
	wantChanges, err := json.Marshal(patch.ops)
	require.NoError(t, err)
	clusterResourceID, err := azcorearm.ParseResourceID(testClusterResourceIDString)
	require.NoError(t, err)

	t.Run("PatchActiveForCluster sends the changes for the cluster", func(t *testing.T) {
		fake := &fakeBillingDocCRUD{}
		require.NoError(t, newBillingRecordCRUD(fake).PatchActiveForCluster(t.Context(), clusterResourceID, patch))
		require.Same(t, clusterResourceID, fake.gotClusterID)
		gotChanges, err := json.Marshal(fake.gotPatch)
		require.NoError(t, err)
		require.JSONEq(t, string(wantChanges), string(gotChanges))
	})

	t.Run("storage errors are returned unchanged", func(t *testing.T) {
		crud := newBillingRecordCRUD(&fakeBillingDocCRUD{err: cosmosstorageutils.NewNotFoundError()})
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.Patch(t.Context(), "uid-1", patch)))
		require.True(t, cosmosstorageutils.IsNotFoundError(crud.PatchActiveForCluster(t.Context(), clusterResourceID, patch)))
	})
}
