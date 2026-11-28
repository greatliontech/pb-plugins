package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestClientAndSignatureTag(t *testing.T) {
	srv := httptest.NewServer(ociregistry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := New(remote.WithAuth(authn.Anonymous))

	ref := u.Host + "/greatliontech/pb-plugins/protocolbuffers/go:v1.36.12"
	exists, err := c.TagExists(ctx, ref)
	if err != nil || exists {
		t.Fatalf("absent tag: exists=%v err=%v", exists, err)
	}
	signed, err := c.Signed(ctx, ref)
	if err != nil || signed {
		t.Fatalf("absent tag signed: signed=%v err=%v", signed, err)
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

	exists, err = c.TagExists(ctx, ref)
	if err != nil || !exists {
		t.Fatalf("published tag: exists=%v err=%v", exists, err)
	}
	gotDigest, err := c.Digest(ctx, ref)
	if err != nil || gotDigest != wantDigest.String() {
		t.Fatalf("digest=%q err=%v, want %s", gotDigest, err, wantDigest)
	}
	signed, err = c.Signed(ctx, ref)
	if err != nil || signed {
		t.Fatalf("unsigned published tag: signed=%v err=%v", signed, err)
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
	signed, err = c.Signed(ctx, ref)
	if err != nil || !signed {
		t.Fatalf("signed published tag: signed=%v err=%v", signed, err)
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
	if _, err := c.TagExists(ctx, fu.Host+"/x/y:v1.0.0"); err == nil {
		t.Fatal("expected 500 registry failure to return error")
	}
}
