// Package registry answers what an OCI registry holds: whether a tag
// exists, what manifest digest a tag names, and whether a manifest
// list digest carries cosign's signature tag. Credentials default to
// the ambient Docker/OCI credential store.
package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Client reads a registry.
type Client struct {
	opts []remote.Option
}

// New makes a client over the ambient credential store, or over opts
// when explicit remote options are supplied.
func New(opts ...remote.Option) *Client {
	if len(opts) == 0 {
		opts = []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain)}
	}
	return &Client{opts: opts}
}

// TagDigest resolves a tag's manifest digest in a single HEAD request.
// A registry answering not-found for the tag or the repository reports
// ("", false, nil); any other failure is returned as an error, so an
// unreachable registry never reads as an absent tag.
func (c *Client) TagDigest(ctx context.Context, reference string) (string, bool, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return "", false, err
	}
	desc, err := remote.Head(ref, append(c.opts[:len(c.opts):len(c.opts)], remote.WithContext(ctx))...)
	if err == nil {
		return desc.Digest.String(), true, nil
	}
	if isNotFound(err) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("%s: %w", reference, err)
}

// TagExists reports whether the reference's tag names a manifest.
// A registry answering not-found for the tag or the repository
// reports false; any other failure is an error, so an unreachable
// registry never reads as an absent tag.
func (c *Client) TagExists(ctx context.Context, reference string) (bool, error) {
	_, ok, err := c.TagDigest(ctx, reference)
	return ok, err
}

// Digest is the digest of the manifest a reference names, as the
// registry answers it; a tag naming nothing is an error.
func (c *Client) Digest(ctx context.Context, reference string) (string, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return "", err
	}
	desc, err := remote.Head(ref, append(c.opts[:len(c.opts):len(c.opts)], remote.WithContext(ctx))...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", reference, err)
	}
	return desc.Digest.String(), nil
}

// Signed reports whether a tag is published and its list's digest
// carries cosign's signature tag: what the plan takes as done. A tag
// published by a run that died before signing is not done, and the
// next run signs it.
func (c *Client) Signed(ctx context.Context, reference string) (bool, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return false, err
	}
	digest, ok, err := c.TagDigest(ctx, reference)
	if err != nil || !ok {
		return false, err
	}
	sig, err := SignatureTag(ref.Context().Name() + "@" + digest)
	if err != nil {
		return false, err
	}
	return c.TagExists(ctx, sig)
}

// SignatureTag is cosign's signature tag for a digest reference:
// `<algorithm>-<hex>.sig` in the same repository.
func SignatureTag(reference string) (string, error) {
	ref, err := name.ParseReference(reference)
	if err != nil {
		return "", err
	}
	d, ok := ref.(name.Digest)
	if !ok {
		return "", fmt.Errorf("%s: no digest", reference)
	}
	return ref.Context().Name() + ":" + strings.Replace(d.DigestStr(), ":", "-", 1) + ".sig", nil
}

func isNotFound(err error) bool {
	var te *transport.Error
	if errors.As(err, &te) {
		if te.StatusCode == http.StatusNotFound {
			return true
		}
		for _, e := range te.Errors {
			if e.Code == transport.ManifestUnknownErrorCode || e.Code == transport.NameUnknownErrorCode {
				return true
			}
		}
	}
	return false
}
