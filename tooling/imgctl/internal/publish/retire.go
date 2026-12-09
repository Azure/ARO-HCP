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

package publish

import (
	"context"
	"fmt"
)

// Retire closes the open proposal owned by the actor for the publication branch.
func Retire(ctx context.Context, input Input, token TokenSource) (bool, error) {
	if token == nil {
		return false, fmt.Errorf("retiring a proposal requires a token source")
	}
	value, err := token(ctx)
	if err != nil {
		return false, err
	}
	publisher, err := newPublisher(input.HeadRepo, value, input.Actor)
	if err != nil {
		return false, err
	}
	return retire(ctx, publisher, input)
}

// retire closes matching proposals and reports whether it closed any.
func retire(ctx context.Context, publisher Publisher, input Input) (bool, error) {
	open, err := publisher.OpenPullRequests(ctx)
	if err != nil {
		return false, fmt.Errorf("list open proposals: %w", err)
	}
	closed := false
	for _, proposal := range open {
		if proposal.Author != input.Actor || proposal.HeadRepo != input.HeadRepo || proposal.HeadRef != input.Branch {
			continue
		}
		if proposal.BaseRepo != input.HeadRepo || proposal.BaseRef != input.Base || !hasMarker(proposal.Body, input.Marker) {
			continue
		}
		if err := publisher.ClosePullRequest(ctx, proposal, input.Marker); err != nil {
			return closed, err
		}
		closed = true
	}
	return closed, nil
}
