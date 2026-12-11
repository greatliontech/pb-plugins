package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/greatliontech/ocifs"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/recipe"
	"github.com/greatliontech/pb-plugins/internal/registry"
)

// Registry is what publishing asks the registry: whether a tag exists
// and what manifest digest it names in a single request.
type Registry interface {
	TagDigest(ctx context.Context, reference string) (digest string, exists bool, err error)
}

// Publisher publishes one plugin version from its trees.
type Publisher struct {
	Catalog  *catalog.Catalog
	Registry Registry
	// Cosign is the executable run to sign published manifest lists;
	// `cosign` on PATH where empty.
	Cosign string
	// Trees holds the trees as recipe.Build laid them out.
	Trees string
	// Out receives the report.
	Out io.Writer
	// Force overwrites an existing tag with a newly built index and
	// signs the new digest when explicitly requested (e.g., to repair
	// defective images); normal publishes leave existing tags untouched.
	Force bool
	// Transport and Keychain override ocifs.Publish's default HTTP
	// transport and ambient credential keychain (used by tests).
	Transport http.RoundTripper
	Keychain  authn.Keychain
}

// Publish packages the trees of the plugin version into a deterministic
// multi-platform OCI image index at its reference through ocifs.Publish
// (every platform the plugin serves must have its tree; a Linux tree of
// a kind needing the base is layered over the catalog's digest-pinned
// base index), then signs the index and its platform images keyless
// with cosign where the index digest carries no signature tag yet. A
// tag already published is not built again unless Force is set — a tag
// normally means one index forever, and a rebuilt tree need not
// reproduce its digest — but is signed where a run died before signing
// it; a publish signed once is not signed again.
func (p *Publisher) Publish(ctx context.Context, pluginName, version string) error {
	pl, ok := p.Catalog.Plugins[pluginName]
	if !ok {
		return fmt.Errorf("%s: not in the catalog", pluginName)
	}
	if !catalog.IsVersion(version) {
		return fmt.Errorf("%s: version %q is no vMAJOR.MINOR[.PATCH]", pluginName, version)
	}
	ref := p.Catalog.Reference(pluginName, version)
	if !p.Force {
		digest, published, err := p.Registry.TagDigest(ctx, ref)
		if err != nil {
			return err
		}
		if published {
			fmt.Fprintf(p.Out, "%s@%s published already\n", ref, digest)
			return p.sign(ctx, ref, digest)
		}
	}

	argv := pl.Argv()
	platforms := make(map[string]ocifs.PlatformTree, len(pl.PlatformsOf()))
	for _, platform := range pl.PlatformsOf() {
		tree := recipe.TreeDir(p.Trees, platform)
		if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(argv[0]))); err != nil {
			return fmt.Errorf("%s %s: no tree for %s: %w", pluginName, version, platform, err)
		}
		pt := ocifs.PlatformTree{Dir: tree}
		if pl.Kind.NeedsBase() && strings.HasPrefix(platform, "linux/") {
			pt.Base = p.Catalog.Base
		}
		platforms[platform] = pt
	}

	pub, err := ocifs.Publish(ctx, ocifs.PublishRequest{
		Reference: ref,
		Force:     p.Force,
		BuildRequest: ocifs.BuildRequest{
			Entrypoint: argv,
			Platforms:  platforms,
			Transport:  p.Transport,
			Keychain:   p.Keychain,
		},
	})
	if err != nil {
		return err
	}

	status := "published"
	if pub.Unchanged {
		status = "unchanged"
	}
	fmt.Fprintf(p.Out, "%s@%s %s\n", pub.Reference, pub.Digest, status)
	for _, img := range pub.Images {
		fmt.Fprintf(p.Out, "  %s %s\n", img.Platform, img.Digest)
	}
	return p.sign(ctx, ref, pub.Digest.String())
}

// sign signs the index at digest and its platform images keyless where
// the digest carries no signature tag yet.
func (p *Publisher) sign(ctx context.Context, ref, digest string) error {
	parsed, err := name.NewTag(ref, name.StrictValidation)
	if err != nil {
		return err
	}
	subject := parsed.Context().Name() + "@" + digest
	sigTag, err := registry.SignatureTag(subject)
	if err != nil {
		return err
	}
	_, signed, err := p.Registry.TagDigest(ctx, sigTag)
	if err != nil {
		return err
	}
	if signed {
		fmt.Fprintf(p.Out, "%s signed already\n", subject)
		return nil
	}
	cosign := p.Cosign
	if cosign == "" {
		cosign = "cosign"
	}
	// cosign 2's default carrier is the signature tag, so the
	// signature's presence is a tag's; the bundle rides its
	// annotations, so the verification pb runs is offline. The
	// workflow pins cosign 2, whose default this is.
	cmd := exec.CommandContext(ctx, cosign, "sign", "--yes", "--recursive", subject)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	fmt.Fprintf(os.Stderr, "+ %s\n", strings.Join(cmd.Args, " "))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("cosign sign %s: %w", subject, err)
	}
	fmt.Fprintf(p.Out, "%s signed\n", subject)
	return nil
}
