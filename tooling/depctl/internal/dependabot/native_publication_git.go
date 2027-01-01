// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License, Version 2.0.

package dependabot

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	gh "github.com/google/go-github/v69/github"

	"github.com/Azure/ARO-HCP/tooling/depctl/internal/policy"
	"github.com/Azure/ARO-HCP/tooling/depctl/internal/repository"
)

// PublicationEmail is the robot GitHub noreply address for the given app ID.
func publicationEmail(botID int64) string {
	return strconv.FormatInt(botID, 10) + "+" + nativePublicationRobot + "@users.noreply.github.com"
}

// Commit writes an ordinary unsigned Git commit with the verified App identity, independent of inherited author variables.
// NativeGit intentionally fixes author environment variables, so hash-object supplies the exact verified commit object instead.
func commitPublication(ctx context.Context, g repository.PublicationGit, tree string, parents []string, botID int64, message string) (string, error) {
	var object strings.Builder
	fmt.Fprintf(&object, "tree %s\n", tree)
	for _, parent := range parents {
		fmt.Fprintf(&object, "parent %s\n", parent)
	}
	identity := nativePublicationRobot + " <" + publicationEmail(botID) + "> " + strconv.FormatInt(time.Now().Unix(), 10) + " +0000"
	fmt.Fprintf(&object, "author %s\ncommitter %s\n\n%s", identity, identity, message)
	head, err := g.Run(ctx, []byte(object.String()), "hash-object", "-t", "commit", "-w", "--stdin")
	if err != nil {
		return "", fmt.Errorf("write verified App publication commit: %w", err)
	}
	if !nativeSHA.MatchString(head) {
		return "", fmt.Errorf("invalid publication commit identity")
	}
	return head, nil
}

// PublicationPredecessor rejects closed-unmerged revival and proves merged predecessor ancestry on exact main.
// NativePublicationContent reads a regular immutable file and verifies complete Git blob bytes.
func (p *NativePublisher) nativePublicationContent(ctx context.Context, sha, filename string) (string, error) {
	if !nativeSHA.MatchString(sha) || !policy.SafeRepositoryPath(filename) {
		return "", nativeReject("invalid immutable content identity")
	}
	file, directory, _, err := p.api.Repositories.GetContents(ctx, p.owner, p.repo, filename, &gh.RepositoryContentGetOptions{Ref: sha})
	if err != nil {
		return "", fmt.Errorf("read immutable file %s at %s: %w", filename, sha, err)
	}
	if file == nil || directory != nil || file.GetType() != "file" || !nativeSHA.MatchString(file.GetSHA()) || file.Size == nil || file.GetSize() < 0 {
		return "", nativeReject("missing immutable regular file")
	}
	blobSHA := file.GetSHA()
	size := file.GetSize()
	encoding, encoded := file.GetEncoding(), file.Content
	if encoding == "none" {
		blob, _, err := p.api.Git.GetBlob(ctx, p.owner, p.repo, blobSHA)
		if err != nil {
			return "", fmt.Errorf("read large immutable blob %s: %w", filename, err)
		}
		if blob == nil || blob.GetSHA() != blobSHA || blob.Size == nil || blob.GetSize() != size {
			return "", nativeReject("large-file blob identity or size changed")
		}
		encoding, encoded = blob.GetEncoding(), blob.Content
	}
	if encoding != "base64" || encoded == nil {
		return "", nativeReject("missing complete immutable file content")
	}
	decoded, err := base64.StdEncoding.DecodeString(*encoded)
	if err != nil {
		return "", fmt.Errorf("%w in %s: %w", nativeReject("invalid immutable file encoding"), filename, err)
	}
	if len(decoded) != size || !utf8.Valid(decoded) {
		return "", nativeReject("truncated or non-UTF-8 immutable content")
	}
	hash := sha1.New()
	_, _ = fmt.Fprintf(hash, "blob %d\x00", len(decoded))
	_, _ = hash.Write(decoded)
	if fmt.Sprintf("%x", hash.Sum(nil)) != blobSHA {
		return "", nativeReject("immutable content does not match blob identity")
	}
	return string(decoded), nil
}
