package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestClientAndSignatureTag(t *testing.T) {
	var headCount atomic.Int64
	base := ociregistry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			headCount.Add(1)
		}
		base.ServeHTTP(w, r)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := New(remote.WithAuth(authn.Anonymous))

	ref := u.Host + "/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12"
	headCount.Store(0)
	digest, exists, err := c.TagDigest(ctx, ref)
	if err != nil || exists || digest != "" {
		t.Fatalf("absent tag TagDigest: digest=%q exists=%v err=%v", digest, exists, err)
	}
	if got := headCount.Load(); got != 1 {
		t.Fatalf("absent TagDigest made %d HEAD requests, want 1", got)
	}
	exists, err = c.TagExists(ctx, ref)
	if err != nil || exists {
		t.Fatalf("absent tag: exists=%v err=%v", exists, err)
	}
	headCount.Store(0)
	signed, err := c.Signed(ctx, ref)
	if err != nil || signed {
		t.Fatalf("absent tag signed: signed=%v err=%v", signed, err)
	}
	if got := headCount.Load(); got != 1 {
		t.Fatalf("absent Signed made %d HEAD requests, want 1", got)
	}

	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, empty.Image, remote.WithAuth(authn.Anonymous)); err != nil {
		t.Fatal(err)
	}
	wantDigest, err := empty.Image.Digest()
	if err != nil {
		t.Fatal(err)
	}

	headCount.Store(0)
	gotDigest, exists, err := c.TagDigest(ctx, ref)
	if err != nil || !exists || gotDigest != wantDigest.String() {
		t.Fatalf("published TagDigest: digest=%q exists=%v err=%v, want %s", gotDigest, exists, err, wantDigest)
	}
	if got := headCount.Load(); got != 1 {
		t.Fatalf("published TagDigest made %d HEAD requests, want 1", got)
	}
	exists, err = c.TagExists(ctx, ref)
	if err != nil || !exists {
		t.Fatalf("published tag: exists=%v err=%v", exists, err)
	}
	gotDigest, err = c.Digest(ctx, ref)
	if err != nil || gotDigest != wantDigest.String() {
		t.Fatalf("digest=%q err=%v, want %s", gotDigest, err, wantDigest)
	}
	headCount.Store(0)
	signed, err = c.Signed(ctx, ref)
	if err != nil || signed {
		t.Fatalf("unsigned published tag: signed=%v err=%v", signed, err)
	}
	if got := headCount.Load(); got != 2 {
		t.Fatalf("unsigned Signed made %d HEAD requests, want 2 (tag + sig)", got)
	}

	sigRef, err := SignatureTag(tag.Context().Name() + "@" + gotDigest)
	if err != nil {
		t.Fatal(err)
	}
	sigTag, err := name.NewTag(sigRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(sigTag, empty.Image, remote.WithAuth(authn.Anonymous)); err != nil {
		t.Fatal(err)
	}
	headCount.Store(0)
	signed, err = c.Signed(ctx, ref)
	if err != nil || !signed {
		t.Fatalf("signed published tag: signed=%v err=%v", signed, err)
	}
	if got := headCount.Load(); got != 2 {
		t.Fatalf("signed Signed made %d HEAD requests, want 2 (tag + sig)", got)
	}

	if _, err := SignatureTag(ref); err == nil {
		t.Fatal("expected error when SignatureTag is given a tag reference without digest")
	}

	// Non-404 registry failures must surface as errors, never false.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	fu, _ := url.Parse(failSrv.URL)
	if _, _, err := c.TagDigest(ctx, fu.Host+"/x/y:v1.0.0"); err == nil {
		t.Fatal("expected 500 registry failure to return error from TagDigest")
	}
	if _, err := c.TagExists(ctx, fu.Host+"/x/y:v1.0.0"); err == nil {
		t.Fatal("expected 500 registry failure to return error")
	}
}
