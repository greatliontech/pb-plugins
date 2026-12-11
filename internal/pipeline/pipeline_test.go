package pipeline

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/greatliontech/ocifs"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/endpoints"
	"github.com/greatliontech/pb-plugins/internal/github"
	"github.com/greatliontech/pb-plugins/internal/registry"
)

func load(t *testing.T) *catalog.Catalog {
	t.Helper()
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The plan lists what the registry lacks: a native kind one tree job
// per platform on that platform's runner, a cross kind one job for
// every platform, one build per version; a published version is
// left out, every version under --all, and a registry that cannot
// answer fails the plan.
func TestPlan(t *testing.T) {
	c := load(t)
	published := map[string]bool{c.Reference("protocolbuffers/go", "v1.36.12"): true}
	exists := func(_ context.Context, ref string) (bool, error) { return published[ref], nil }
	plan, err := Compute(context.Background(), c, exists, false)
	if err != nil {
		t.Fatal(err)
	}
	// A cross job of a pinned kind carries the catalog's toolchain
	// (including bun for compiled node recipes); one whose pins the
	// build fetches for itself (python, runtime node) carries none.
	crossKinds := map[string]bool{}
	var sawCompiledNode, sawRuntimeNode bool
	for _, cr := range plan.Cross.Include {
		crossKinds[cr.Kind] = true
		p := c.Plugins[cr.Plugin]
		if cr.Toolchain != c.Installed(p) {
			t.Errorf("%s: toolchain %q, want the catalog's %q", cr.Tree, cr.Toolchain, c.Installed(p))
		}
		if cr.Kind == "python" && cr.Toolchain != "" {
			t.Errorf("%s: a python job carries a toolchain for the pipeline to install: %q", cr.Tree, cr.Toolchain)
		}
		if cr.Kind == "node" {
			if p.Runtime {
				sawRuntimeNode = true
				if cr.Toolchain != "" {
					t.Errorf("%s: a runtime node job carries a runner toolchain: %q", cr.Tree, cr.Toolchain)
				}
			} else {
				sawCompiledNode = true
				if cr.Toolchain != c.Toolchains["bun"] {
					t.Errorf("%s: compiled node toolchain = %q, want bun %q", cr.Tree, cr.Toolchain, c.Toolchains["bun"])
				}
			}
		}
	}
	if !crossKinds["jvm"] || !crossKinds["go"] || !crossKinds["python"] || !sawCompiledNode || !sawRuntimeNode || c.Toolchains["python"] == "" {
		t.Errorf("the plan's cross kinds: %v, compiledNode=%v runtimeNode=%v python=%q", crossKinds, sawCompiledNode, sawRuntimeNode, c.Toolchains["python"])
	}
	// A rust or swift tree carries the catalog's pinned toolchain; a
	// bazel one none.
	seen := map[string]bool{}
	for _, tr := range plan.Trees.Include {
		seen[tr.Kind] = true
		switch pin := c.Toolchains[tr.Kind]; {
		case (tr.Kind == "rust" || tr.Kind == "swift" || tr.Kind == "dart" || tr.Kind == "jvm") && pin == "":
			t.Fatalf("the fixture pins no %s toolchain", tr.Kind)
		case tr.Toolchain != pin:
			t.Errorf("%s: toolchain %q, want the catalog's %q", tr.Tree, tr.Toolchain, pin)
		}
	}
	if !seen["rust"] || !seen["swift"] || !seen["dart"] || !seen["bazel"] {
		t.Errorf("the plan's tree kinds: %v", seen)
	}
	builds := map[string]bool{}
	for _, b := range plan.Builds.Include {
		builds[b.Build] = true
	}
	if builds["protocolbuffers--go--v1.36.12"] || !builds["grpc--web--v2.1.1"] || builds["bufbuild--es--v2.15.0"] {
		t.Errorf("builds %v", builds)
	}
	var web, es []Tree
	for _, tr := range plan.Trees.Include {
		switch tr.Build {
		case "grpc--web--v2.1.1":
			web = append(web, tr)
		case "bufbuild--es--v2.15.0":
			t.Errorf("a cross kind among the native trees: %+v", tr)
		}
	}
	for _, tr := range plan.Cross.Include {
		switch tr.Build {
		case "bufbuild--es--v2.15.0":
			es = append(es, tr)
		case "protocolbuffers--go--v1.36.12", "grpc--web--v2.1.1":
			t.Errorf("wrong cross job %+v", tr)
		}
	}
	if len(web) != 5 || web[0].Platforms != "linux/amd64" || web[0].Runner != "ubuntu-24.04" || web[3].Runner != "macos-15" || web[4].Tree != "grpc--web--v2.1.1-windows-amd64" {
		t.Errorf("web trees %+v", web)
	}
	if len(es) != 1 || es[0].Runner != CrossRunner || es[0].Platforms != strings.Join(catalog.Platforms, ",") || es[0].Tree != "bufbuild--es--v2.15.0-cross" {
		t.Errorf("es trees %+v", es)
	}
	if !plan.Any {
		t.Error("Any false")
	}
	all, err := Compute(context.Background(), c, exists, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Cross.Include) != len(plan.Cross.Include)+1 || len(all.Builds.Include) != len(plan.Builds.Include) {
		t.Errorf("--all: %d cross, %d builds; filtered %d, %d", len(all.Cross.Include), len(all.Builds.Include), len(plan.Cross.Include), len(plan.Builds.Include))
	}
	every := func(context.Context, string) (bool, error) { return true, nil }
	none, err := Compute(context.Background(), c, every, false)
	if err != nil || none.Any || len(none.Trees.Include) != 0 || len(none.Cross.Include) != 0 || !strings.Contains(none.String(), "nothing to build") {
		t.Errorf("all published: %v %+v", err, none)
	}
	broken := func(context.Context, string) (bool, error) { return false, errors.New("registry down") }
	if _, err := Compute(context.Background(), c, broken, false); err == nil {
		t.Error("a registry that cannot answer planned")
	}
}

func TestPlanOnly(t *testing.T) {
	c := load(t)
	published := map[string]bool{c.Reference("protocolbuffers/go", "v1.36.12"): true}
	exists := func(_ context.Context, ref string) (bool, error) { return published[ref], nil }

	// Explicit subset deduplicates, trims whitespace, and preserves catalog order across same-kind plugins.
	plan, err := Compute(context.Background(), c, exists, true, " protocolbuffers/cpp ", "protocolbuffers/go", "grpc/web", "grpc/web")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Any {
		t.Fatal("expected non-empty plan")
	}
	if len(plan.Cross.Include) != 1 || plan.Cross.Include[0].Plugin != "protocolbuffers/go" {
		t.Fatalf("cross = %+v, want only protocolbuffers/go", plan.Cross.Include)
	}
	if len(plan.Builds.Include) != 2 || plan.Builds.Include[0].Plugin != "grpc/web" || plan.Builds.Include[1].Plugin != "protocolbuffers/cpp" {
		t.Fatalf("builds = %+v, want [grpc/web, protocolbuffers/cpp] in catalog order", plan.Builds.Include)
	}
	wantTrees := len(c.Plugins["grpc/web"].PlatformsOf()) + len(c.Plugins["protocolbuffers/cpp"].PlatformsOf())
	if len(plan.Trees.Include) != wantTrees {
		t.Fatalf("trees count = %d, want %d", len(plan.Trees.Include), wantTrees)
	}

	// Without all=true, already-published selected plugins are skipped and unselected plugins are never queried.
	allowedRefs := map[string]bool{
		c.Reference("protocolbuffers/go", "v1.36.12"): true,
		c.Reference("grpc/web", "v2.1.1"):             true,
	}
	strictExists := func(_ context.Context, ref string) (bool, error) {
		if !allowedRefs[ref] {
			return false, fmt.Errorf("unexpected registry lookup for unselected ref %q", ref)
		}
		return published[ref], nil
	}
	partial, err := Compute(context.Background(), c, strictExists, false, "protocolbuffers/go", "grpc/web")
	if err != nil {
		t.Fatal(err)
	}
	if len(partial.Cross.Include) != 0 || len(partial.Builds.Include) != 1 || partial.Builds.Include[0].Plugin != "grpc/web" {
		t.Fatalf("partial = %+v, want only grpc/web", partial)
	}

	// Unknown or empty filter entries fail closed.
	if _, err := Compute(context.Background(), c, exists, true, "no/such-plugin"); err == nil || !strings.Contains(err.Error(), "unknown plugin") {
		t.Fatalf("unknown plugin: got %v", err)
	}
	if _, err := Compute(context.Background(), c, exists, true, "grpc/web", " "); err == nil || !strings.Contains(err.Error(), "empty plugin name") {
		t.Fatalf("empty plugin name: got %v", err)
	}
}

func TestBuildIDInjective(t *testing.T) {
	a := BuildID("foo/bar-baz", "v1.0.0")
	b := BuildID("foo-bar/baz", "v1.0.0")
	if a == b {
		t.Fatalf("BuildID collision: both %q", a)
	}
	c := load(t)
	seen := map[string]string{}
	for _, name := range c.Names() {
		for _, v := range c.Plugins[name].Versions {
			id := BuildID(name, v)
			if prev, dup := seen[id]; dup {
				t.Errorf("BuildID collision %q between %s and %s %s", id, prev, name, v)
			}
			seen[id] = name + "@" + v
		}
	}
}

// seedBaseIndex pushes a deterministic two-platform (linux/amd64,
// linux/arm64) base image index to host/distroless/cc-debian13:base
// and returns `<host>/distroless/cc-debian13@<digest>`.
func seedBaseIndex(t *testing.T, host string) string {
	t.Helper()
	idx := mutate.IndexMediaType(v1.ImageIndex(empty.Index), types.OCIImageIndex)
	for _, arch := range []string{"amd64", "arm64"} {
		lyr := static.NewLayer([]byte("base-"+arch), types.OCIUncompressedLayer)
		img, err := mutate.AppendLayers(empty.Image, lyr)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		cfg = cfg.DeepCopy()
		cfg.OS = "linux"
		cfg.Architecture = arch
		img, err = mutate.ConfigFile(img, cfg)
		if err != nil {
			t.Fatal(err)
		}
		img = mutate.Annotations(img, map[string]string{
			"org.opencontainers.image.source": "https://example.invalid/base",
		}).(v1.Image)
		pl := v1.Platform{OS: "linux", Architecture: arch}
		idx = mutate.AppendManifests(idx, mutate.IndexAddendum{
			Add:        img,
			Descriptor: v1.Descriptor{Platform: &pl},
		})
	}
	tag, err := name.NewTag(host + "/distroless/cc-debian13:base")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx, remote.WithAuth(authn.Anonymous)); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return tag.Context().Name() + "@" + d.String()
}

// logOf is a fake tool's log as the shell wrote it, windows' line
// endings read as LF.
func logOf(path string) []byte {
	b, _ := os.ReadFile(path)
	return []byte(strings.ReplaceAll(string(b), "\r\n", "\n"))
}

func fakeTool(t *testing.T, dir, toolName, report string) (path, log string) {
	t.Helper()
	log = filepath.Join(dir, toolName+".log")
	path = filepath.Join(dir, toolName)
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nprintf '" + report + "'\n"
	if runtime.GOOS == "windows" {
		path += ".cmd"
		script = "@echo off\r\necho %*>>\"" + log + "\"\r\necho " + strings.TrimSuffix(report, "\\n") + "\r\n"
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path, log
}

func pushSignatureTag(t *testing.T, subject string) {
	t.Helper()
	sigRef, err := registry.SignatureTag(subject)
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
}

// Publish packages platform trees into a real OCI image index through
// ocifs.Publish: the reference, the entrypoint, every platform's tree,
// and the catalog's base index on Linux for kinds needing one; then
// signs the index digest recursively where no signature tag exists,
// and leaves a signed one alone. A missing tree refuses before
// anything is pushed.
func TestPublish(t *testing.T) {
	srv := httptest.NewServer(ociregistry.New())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	c := *load(t)
	c.Registry = u.Host + "/greatliontech/pb-plugins"
	c.Base = seedBaseIndex(t, u.Host)

	dir := t.TempDir()
	trees := filepath.Join(dir, "trees")
	for _, pl := range c.Plugins["protocolbuffers/js"].PlatformsOf() {
		goos, arch, _ := strings.Cut(pl, "/")
		d := filepath.Join(trees, goos+"-"+arch)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "protoc-gen-js"), []byte("js-"+pl), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ref := c.Reference("protocolbuffers/js", "v4.0.3")
	cosign, cosignLog := fakeTool(t, dir, "cosign", "")
	var out strings.Builder
	regClient := registry.New(remote.WithAuth(authn.Anonymous))
	p := &Publisher{
		Catalog:  &c,
		Registry: regClient,
		Cosign:   cosign,
		Trees:    trees,
		Out:      &out,
		Keychain: authn.NewMultiKeychain(),
	}
	if err := p.Publish(context.Background(), "protocolbuffers/js", "v4.0.3"); err != nil {
		t.Fatal(err)
	}

	parsedTag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	pushedIdx, err := remote.Index(parsedTag, remote.WithAuth(authn.Anonymous))
	if err != nil {
		t.Fatalf("reading pushed index: %v", err)
	}
	idxDigest, err := pushedIdx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	man, err := pushedIdx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(man.Manifests) != len(c.Plugins["protocolbuffers/js"].PlatformsOf()) {
		t.Fatalf("got %d platform manifests, want %d", len(man.Manifests), len(c.Plugins["protocolbuffers/js"].PlatformsOf()))
	}
	for _, desc := range man.Manifests {
		img, err := pushedIdx.Image(desc.Digest)
		if err != nil {
			t.Fatal(err)
		}
		layers, err := img.Layers()
		if err != nil {
			t.Fatal(err)
		}
		wantLayers := 1
		if desc.Platform.OS == "linux" {
			wantLayers = 2
		}
		if len(layers) != wantLayers {
			t.Errorf("%s/%s: got %d layers, want %d", desc.Platform.OS, desc.Platform.Architecture, len(layers), wantLayers)
		}
		cfg, err := img.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(cfg.Config.Entrypoint, []string{"/protoc-gen-js"}) {
			t.Errorf("%s/%s entrypoint = %v", desc.Platform.OS, desc.Platform.Architecture, cfg.Config.Entrypoint)
		}
	}

	subject := parsedTag.Context().Name() + "@" + idxDigest.String()
	sig := logOf(cosignLog)
	if string(sig) != "sign --yes --recursive "+subject+"\n" {
		t.Errorf("cosign args %q, want %q", sig, "sign --yes --recursive "+subject+"\n")
	}
	if !strings.Contains(out.String(), ref+"@"+idxDigest.String()+" published\n") || !strings.Contains(out.String(), subject+" signed\n") {
		t.Errorf("report %q", out.String())
	}

	// Signed already: neither rebuild/upload nor cosign runs.
	pushSignatureTag(t, subject)
	os.Remove(cosignLog)
	out.Reset()
	if err := p.Publish(context.Background(), "protocolbuffers/js", "v4.0.3"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cosignLog); err == nil {
		t.Error("cosign ran over a signed digest")
	}
	if !strings.Contains(out.String(), "published already") || !strings.Contains(out.String(), "signed already") {
		t.Errorf("report %q", out.String())
	}

	// A missing tree refuses before pushing or signing.
	if err := os.Remove(filepath.Join(trees, "windows-amd64", "protoc-gen-js")); err != nil {
		t.Fatal(err)
	}
	err = p.Publish(context.Background(), "protocolbuffers/js", "v4.0.4")
	if err == nil || !strings.Contains(err.Error(), "no tree for windows/amd64") {
		t.Errorf("missing tree: %v", err)
	}
	if ok, _ := regClient.TagExists(context.Background(), c.Reference("protocolbuffers/js", "v4.0.4")); ok {
		t.Error("partial publish created tag despite missing tree")
	}

	// A tag published already by an interrupted run is not rebuilt:
	// its held digest is read and signed where unsigned.
	heldRef := c.Reference("protocolbuffers/js", "v4.0.5")
	heldTag, _ := name.NewTag(heldRef)
	if err := remote.Write(heldTag, empty.Image, remote.WithAuth(authn.Anonymous)); err != nil {
		t.Fatal(err)
	}
	heldDigest, _ := empty.Image.Digest()
	heldSubject := heldTag.Context().Name() + "@" + heldDigest.String()
	os.Remove(cosignLog)
	out.Reset()
	if err := p.Publish(context.Background(), "protocolbuffers/js", "v4.0.5"); err != nil {
		t.Fatal(err)
	}
	sig = logOf(cosignLog)
	if string(sig) != "sign --yes --recursive "+heldSubject+"\n" || !strings.Contains(out.String(), heldRef+"@"+heldDigest.String()+" published already") {
		t.Errorf("published tag: cosign %q, report %q", sig, out.String())
	}
	pushSignatureTag(t, heldSubject)
	os.Remove(cosignLog)
	if err := p.Publish(context.Background(), "protocolbuffers/js", "v4.0.5"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cosignLog); err == nil {
		t.Error("cosign ran over a published, signed tag")
	}

	// A jvm plugin publishes with its multi-arg Entrypoint, only
	// /jre/bin/java marked 0755 (jar marked 0644), and base on Linux.
	jvmTrees := filepath.Join(dir, "jvm-trees")
	for _, pl := range c.Plugins["grpc/kotlin"].PlatformsOf() {
		goos, arch, _ := strings.Cut(pl, "/")
		d := filepath.Join(jvmTrees, goos+"-"+arch)
		for _, f := range []string{filepath.Join(d, "jre", "bin", "java"), filepath.Join(d, "protoc-gen-grpc-kotlin.jar")} {
			if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	p.Trees = jvmTrees
	if err := p.Publish(context.Background(), "grpc/kotlin", "v1.5.0"); err != nil {
		t.Fatal(err)
	}
	jvmTag, _ := name.NewTag(c.Reference("grpc/kotlin", "v1.5.0"))
	jvmIdx, err := remote.Index(jvmTag, remote.WithAuth(authn.Anonymous))
	if err != nil {
		t.Fatal(err)
	}
	jvmMan, _ := jvmIdx.IndexManifest()
	var linuxDigest v1.Hash
	for _, d := range jvmMan.Manifests {
		if d.Platform != nil && d.Platform.OS == "linux" && d.Platform.Architecture == "amd64" {
			linuxDigest = d.Digest
			break
		}
	}
	jvmLinuxImg, err := jvmIdx.Image(linuxDigest)
	if err != nil {
		t.Fatal(err)
	}
	jvmCfg, _ := jvmLinuxImg.ConfigFile()
	wantJvmArgv := []string{"/jre/bin/java", "-Xmx512m", "-XX:CompressedClassSpaceSize=64m", "-XX:ReservedCodeCacheSize=64m", "-XX:ActiveProcessorCount=2", "-Djdk.lang.Process.launchMechanism=FORK", "-jar", "protoc-gen-grpc-kotlin.jar"}
	if !reflect.DeepEqual(jvmCfg.Config.Entrypoint, wantJvmArgv) {
		t.Errorf("jvm entrypoint = %v, want %v", jvmCfg.Config.Entrypoint, wantJvmArgv)
	}
	jvmLayers, _ := jvmLinuxImg.Layers()
	if len(jvmLayers) != 2 {
		t.Fatalf("jvm linux layers = %d, want 2", len(jvmLayers))
	}
	if jvmCfg.RootFS.Type != "layers" || len(jvmCfg.RootFS.DiffIDs) != len(jvmLayers) {
		t.Fatalf("jvm linux RootFS invalid: type=%q diff_ids=%d layers=%d", jvmCfg.RootFS.Type, len(jvmCfg.RootFS.DiffIDs), len(jvmLayers))
	}
	jvmManImg, _ := jvmLinuxImg.Manifest()
	if len(jvmManImg.Annotations) != 0 {
		t.Fatalf("jvm linux leaked base manifest annotations: %v", jvmManImg.Annotations)
	}
	rc, err := jvmLayers[1].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]int64{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		modes[hdr.Name] = hdr.Mode
	}
	rc.Close()
	if modes["jre/bin/java"] != 0o755 || modes["protoc-gen-grpc-kotlin.jar"] != 0o644 {
		t.Errorf("jvm layer modes = %v, want java=0755 jar=0644", modes)
	}

	// The go kind takes no base even on Linux.
	goTrees := filepath.Join(dir, "go-trees")
	for _, pl := range c.Plugins["protocolbuffers/go"].PlatformsOf() {
		goos, arch, _ := strings.Cut(pl, "/")
		d := filepath.Join(goTrees, goos+"-"+arch)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "protoc-gen-go"), []byte("go-"+pl), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.Trees = goTrees
	if err := p.Publish(context.Background(), "protocolbuffers/go", "v1.36.12"); err != nil {
		t.Fatal(err)
	}
	goTag, _ := name.NewTag(c.Reference("protocolbuffers/go", "v1.36.12"))
	goIdx, err := remote.Index(goTag, remote.WithAuth(authn.Anonymous))
	if err != nil {
		t.Fatal(err)
	}
	goMan, _ := goIdx.IndexManifest()
	for _, desc := range goMan.Manifests {
		img, err := goIdx.Image(desc.Digest)
		if err != nil {
			t.Fatal(err)
		}
		layers, _ := img.Layers()
		if len(layers) != 1 {
			t.Errorf("go kind %s/%s has %d layers, want 1 (no base)", desc.Platform.OS, desc.Platform.Architecture, len(layers))
		}
		goCfg, _ := img.ConfigFile()
		if goCfg.RootFS.Type != "layers" || len(goCfg.RootFS.DiffIDs) != 1 {
			t.Errorf("go kind %s/%s invalid RootFS: type=%q diff_ids=%d", desc.Platform.OS, desc.Platform.Architecture, goCfg.RootFS.Type, len(goCfg.RootFS.DiffIDs))
		}
	}

	// Explicit Force overwrites an already-published tag with a newly
	// built index and signs its updated digest.
	oldGoDigest, err := regClient.Digest(context.Background(), c.Reference("protocolbuffers/go", "v1.36.12"))
	if err != nil {
		t.Fatal(err)
	}
	pushSignatureTag(t, goTag.Context().Name()+"@"+oldGoDigest)
	if err := os.WriteFile(filepath.Join(goTrees, "linux-amd64", "protoc-gen-go"), []byte("go-rebuilt-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Remove(cosignLog)
	p.Force = true
	if err := p.Publish(context.Background(), "protocolbuffers/go", "v1.36.12"); err != nil {
		t.Fatalf("forced republish: %v", err)
	}
	newGoDigest, err := regClient.Digest(context.Background(), c.Reference("protocolbuffers/go", "v1.36.12"))
	if err != nil {
		t.Fatal(err)
	}
	if newGoDigest == oldGoDigest {
		t.Fatalf("forced republish left tag at old digest %s", oldGoDigest)
	}
	if got := string(logOf(cosignLog)); got != "sign --yes --recursive "+goTag.Context().Name()+"@"+newGoDigest+"\n" {
		t.Errorf("forced republish cosign = %q, want sign of %s", got, newGoDigest)
	}

	// Re-running with Force=true when the built digest is already
	// published and signed reports unchanged and does not re-sign.
	pushSignatureTag(t, goTag.Context().Name()+"@"+newGoDigest)
	os.Remove(cosignLog)
	out.Reset()
	if err := p.Publish(context.Background(), "protocolbuffers/go", "v1.36.12"); err != nil {
		t.Fatalf("forced unchanged republish: %v", err)
	}
	if _, err := os.Stat(cosignLog); err == nil {
		t.Error("cosign ran over an unchanged already-signed forced publish")
	}
	if !strings.Contains(out.String(), "unchanged") || !strings.Contains(out.String(), "signed already") {
		t.Errorf("forced unchanged report = %q, want unchanged + signed already", out.String())
	}

	// Invalid version tags are refused before touching the registry or filesystem.
	for _, badVer := range []string{"", "1.0.0", "v1.0.0-rc1", "../bad"} {
		if err := p.Publish(context.Background(), "protocolbuffers/go", badVer); err == nil || !strings.Contains(err.Error(), "is no vMAJOR") {
			t.Errorf("Publish bad version %q = %v, want version validation error", badVer, err)
		}
	}

	// Already-published tag resolves digest in a single TagDigest call (plus 1 for sig).
	counting := &countingRegistry{inner: regClient}
	pCount := *p
	pCount.Force = false
	pCount.Registry = counting
	out.Reset()
	if err := pCount.Publish(context.Background(), "protocolbuffers/go", "v1.36.12"); err != nil {
		t.Fatalf("counting publish: %v", err)
	}
	if counting.calls != 2 {
		t.Errorf("already-published signed tag made %d TagDigest calls, want 2 (1 tag + 1 sig)", counting.calls)
	}

	// Race protection: when Force=false and another publisher created
	// the tag with a different digest after TagDigest returned false,
	// ocifs.Publish still refuses with ErrTagTaken.
	if err := os.WriteFile(filepath.Join(goTrees, "linux-amd64", "protoc-gen-go"), []byte("go-race-v3"), 0o755); err != nil {
		t.Fatal(err)
	}
	pRace := *p
	pRace.Force = false
	pRace.Registry = absentRegistry{}
	if err := pRace.Publish(context.Background(), "protocolbuffers/go", "v1.36.12"); !errors.Is(err, ocifs.ErrTagTaken) {
		t.Fatalf("Force=false tag race = %v, want ocifs.ErrTagTaken", err)
	}
}

type absentRegistry struct{}

func (absentRegistry) TagDigest(context.Context, string) (string, bool, error) {
	return "", false, nil
}

type countingRegistry struct {
	inner Registry
	calls int
}

func (c *countingRegistry) TagDigest(ctx context.Context, ref string) (string, bool, error) {
	c.calls++
	return c.inner.TagDigest(ctx, ref)
}

// The bump appends the stable versions above each plugin's highest,
// ascending and deduplicated, never a prerelease, never a version
// below the highest, and reports them; an upstream that cannot be
// listed fails the bump.
func TestBump(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "plugins", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// One go plugin under the real catalog's header.
	header := string(raw[:strings.Index(string(raw), "plugins:")])
	if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(header+"plugins:\n  a/b:\n    source: s\n    kind: go\n    module: m\n    package: .\n    entrypoint: e\n    platforms: [linux/amd64]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugins", "a", "b", "versions"), []byte("v1.0.0\nv1.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := catalog.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := []string{"v1.1.0", "v0.9.0", "v2.0.0", "v1.2.0-rc1", "v1.2.0", "v2.0.0", "v1.10.0", "junk"}
	added, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) { return found, nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(added["a/b"], " "); got != "v1.2.0 v1.10.0 v2.0.0" {
		t.Errorf("added %q", got)
	}
	vs, _ := catalog.ReadVersions(c.VersionsPath("a/b"))
	if got := strings.Join(vs, " "); got != "v1.0.0 v1.1.0 v1.2.0 v1.10.0 v2.0.0" {
		t.Errorf("file %q", got)
	}
	if _, err := catalog.Load(dir); err != nil {
		t.Errorf("the bumped catalog does not load: %v", err)
	}
	again, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) { return found, nil })
	if err != nil || len(again) != 0 {
		t.Errorf("a second bump added %v, %v", again, err)
	}
	if _, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) { return nil, errors.New("down") }); err == nil {
		t.Error("an upstream down bumped")
	}
	// A frozen plugin is passed over: nothing appended, upstream not
	// even asked.
	c.Plugins["a/b"].Frozen = true
	asked := false
	frozen, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) { asked = true; return []string{"v9.0.0"}, nil })
	if err != nil || len(frozen) != 0 || asked {
		t.Errorf("a frozen plugin bumped: %v %v asked=%v", frozen, err, asked)
	}
}

// Bump deduplicates SemVer-equal forms (v36.2 vs v36.2.0) deterministically,
// refuses empty versions files, repairs missing trailing newlines, memoizes
// identical upstream sources, and leaves all versions files untouched if any
// plugin's discovery fails.
func TestBumpHardening(t *testing.T) {
	raw, err := os.ReadFile("../../catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	header := string(raw[:strings.Index(string(raw), "plugins:")])

	// 1. SemVer-equal forms (v36.2 vs v36.2.0) deduplicate in either order,
	// preferring the existing highest version's component count, and missing
	// trailing newlines do not corrupt the versions file.
	for _, tc := range []struct {
		name     string
		existing string
		found    []string
		want     string
	}{
		{"two-comp prefers two (2 then 3)", "v36.1", []string{"v36.2", "v36.2.0"}, "v36.2"},
		{"two-comp prefers two (3 then 2)", "v36.1", []string{"v36.2.0", "v36.2"}, "v36.2"},
		{"three-comp prefers three (2 then 3)", "v1.1.0", []string{"v1.2", "v1.2.0"}, "v1.2.0"},
		{"three-comp prefers three (3 then 2)", "v1.1.0", []string{"v1.2.0", "v1.2"}, "v1.2.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "plugins", "a", "b"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(header+"plugins:\n  a/b:\n    source: s\n    kind: go\n    module: m\n    package: .\n    entrypoint: e\n    platforms: [linux/amd64]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Deliberately omit trailing newline to verify AppendVersions inserts one.
			if err := os.WriteFile(filepath.Join(dir, "plugins", "a", "b", "versions"), []byte(tc.existing), 0o644); err != nil {
				t.Fatal(err)
			}
			c, err := catalog.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			added, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) {
				return tc.found, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(added["a/b"], " "); got != tc.want {
				t.Fatalf("added = %q, want %q", got, tc.want)
			}
			if _, err := catalog.Load(dir); err != nil {
				t.Fatalf("bumped catalog fails Load: %v", err)
			}
		})
	}

	// 2. Empty versions file on a non-frozen plugin fails closed without
	// querying upstream or dumping history.
	t.Run("empty versions refused", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "plugins", "a", "b"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(header+"plugins:\n  a/b:\n    source: s\n    kind: go\n    module: m\n    package: .\n    entrypoint: e\n    platforms: [linux/amd64]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "plugins", "a", "b", "versions"), []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := catalog.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		called := false
		_, err = Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) {
			called = true
			return []string{"v1.0.0", "v2.0.0"}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "versions file is empty") || called {
			t.Fatalf("empty versions: err=%v called=%v", err, called)
		}
	})

	// 3. Discovery failure on a later plugin leaves earlier plugins untouched
	// on disk and in memory (atomic discovery phase).
	t.Run("atomic across discovery failure", func(t *testing.T) {
		dir := t.TempDir()
		for _, p := range []string{"a/a", "z/z"} {
			if err := os.MkdirAll(filepath.Join(dir, "plugins", filepath.FromSlash(p)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "plugins", filepath.FromSlash(p), "versions"), []byte("v1.0.0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		catYAML := header + "plugins:\n" +
			"  a/a:\n    source: s\n    kind: go\n    module: m1\n    package: .\n    entrypoint: e\n    platforms: [linux/amd64]\n" +
			"  z/z:\n    source: s\n    kind: go\n    module: m2\n    package: .\n    entrypoint: e\n    platforms: [linux/amd64]\n"
		if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(catYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := catalog.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Bump(context.Background(), c, func(_ context.Context, p *catalog.Plugin) ([]string, error) {
			if p.Module == "m2" {
				return nil, errors.New("upstream 500")
			}
			return []string{"v1.1.0"}, nil
		})
		if err == nil || !strings.Contains(err.Error(), "upstream 500") {
			t.Fatalf("expected error, got %v", err)
		}
		vs, _ := catalog.ReadVersions(c.VersionsPath("a/a"))
		if got := strings.Join(vs, " "); got != "v1.0.0" {
			t.Errorf("a/a versions mutated on disk despite z/z failure: %q", got)
		}
		if got := strings.Join(c.Plugins["a/a"].Versions, " "); got != "v1.0.0" {
			t.Errorf("a/a versions mutated in memory despite z/z failure: %q", got)
		}
	})

	// 4. Plugins sharing the same upstream source trigger only one discover call,
	// while plugins sharing a repo with distinct tag templates trigger separate calls.
	t.Run("memoizes shared upstream sources", func(t *testing.T) {
		dir := t.TempDir()
		for _, p := range []string{"a/one", "a/two", "b/one", "b/two", "b/other-tag"} {
			if err := os.MkdirAll(filepath.Join(dir, "plugins", filepath.FromSlash(p)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "plugins", filepath.FromSlash(p), "versions"), []byte("v1.0.0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		catYAML := header + "plugins:\n" +
			"  a/one:\n    source: s\n    kind: go\n    module: shared.example/mod\n    package: cmd/one\n    entrypoint: one\n    platforms: [linux/amd64]\n" +
			"  a/two:\n    source: s\n    kind: go\n    module: shared.example/mod\n    package: cmd/two\n    entrypoint: two\n    platforms: [linux/amd64]\n" +
			"  b/one:\n    source: s\n    kind: swift\n    repository: o/r\n    tag: \"v{version}\"\n    product: one\n    entrypoint: one\n    platforms: [linux/amd64]\n" +
			"  b/two:\n    source: s\n    kind: swift\n    repository: o/r\n    tag: \"v{version}\"\n    product: two\n    entrypoint: two\n    platforms: [linux/amd64]\n" +
			"  b/other-tag:\n    source: s\n    kind: swift\n    repository: o/r\n    tag: \"sub-v{version}\"\n    product: sub\n    entrypoint: sub\n    platforms: [linux/amd64]\n"
		if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(catYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := catalog.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		calls := 0
		added, err := Bump(context.Background(), c, func(_ context.Context, p *catalog.Plugin) ([]string, error) {
			calls++
			if p.Tag == "sub-v{version}" {
				return []string{"v2.0.0"}, nil
			}
			return []string{"v1.1.0"}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if calls != 3 {
			t.Fatalf("discover called %d times for 5 plugins across 3 unique sources, want 3", calls)
		}
		for _, p := range []string{"a/one", "a/two", "b/one", "b/two"} {
			if got := strings.Join(added[p], " "); got != "v1.1.0" {
				t.Errorf("%s added = %q, want v1.1.0", p, got)
			}
		}
		if got := strings.Join(added["b/other-tag"], " "); got != "v2.0.0" {
			t.Errorf("b/other-tag added = %q, want v2.0.0", got)
		}
	})
}

// A plugin naming a line takes the line's versions from the bump
// alone: another major upstream releases beside it is passed over.
func TestBumpLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "plugins", "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("../../catalog.yaml")
	if err != nil {
		t.Fatal(err)
	}
	header := string(raw[:strings.Index(string(raw), "plugins:")])
	if err := os.WriteFile(filepath.Join(dir, "catalog.yaml"), []byte(header+"plugins:\n  a/b:\n    source: s\n    kind: swift\n    repository: o/r\n    tag: \"{version}\"\n    product: e\n    entrypoint: e\n    platforms: [linux/amd64]\n    line: v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugins", "a", "b", "versions"), []byte("v1.27.6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := catalog.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := []string{"v2.2.3", "v1.27.7", "v2.0.0", "v1.28.0"}
	added, err := Bump(context.Background(), c, func(context.Context, *catalog.Plugin) ([]string, error) { return found, nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(added["a/b"], " "); got != "v1.27.7 v1.28.0" {
		t.Errorf("added %q", got)
	}
	if _, err := catalog.Load(dir); err != nil {
		t.Errorf("the bumped catalog does not load: %v", err)
	}
}

// A tag reads as a version through its template's prefix and suffix,
// two-component versions included; another shape is none.
func TestTagVersion(t *testing.T) {
	cases := []struct{ tag, prefix, suffix, want string }{
		{"v36.2", "v", "", "v36.2"},
		{"2.1.1", "", "", "v2.1.1"},
		{"v1.84.0", "v", "", "v1.84.0"},
		{"v1.84.0-pre1", "v", "", ""},
		{"cmd/protoc-gen-go-grpc/v1.6.2", "cmd/protoc-gen-go-grpc/v", "", "v1.6.2"},
		{"v1.6.2", "cmd/protoc-gen-go-grpc/v", "", ""},
		{"release-1.2.3", "v", "", ""},
		{"v", "v", "", ""},
	}
	for _, tc := range cases {
		got, ok := TagVersion(tc.tag, tc.prefix, tc.suffix)
		if ok != (tc.want != "") || got != tc.want {
			t.Errorf("%s: %q %v", tc.tag, got, ok)
		}
	}
}

// A go recipe built from a repository tag discovers its versions
// through the repository's releases, read through the tag template;
// one without a repository through the module proxy's list.
func TestUpstreamGoFromATag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"1.4.1"},{"tag_name":"v0.4"},{"tag_name":"1.4.0","prerelease":true}]`)
	}))
	defer srv.Close()
	saved := github.API
	github.API = srv.URL
	defer func() { github.API = saved }()
	p := &catalog.Plugin{Kind: catalog.KindGo, Dir: ".", Repository: "o/r", Tag: "{version}"}
	vs, err := Upstream(context.Background(), p)
	if err != nil || strings.Join(vs, " ") != "v1.4.1" {
		t.Fatalf("versions from the releases: %v %v", vs, err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/m.example/x/@v/list" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, "v1.0.0\nv1.1.0\n")
	}))
	defer proxy.Close()
	savedProxy := endpoints.Proxy
	endpoints.Proxy = proxy.URL
	defer func() { endpoints.Proxy = savedProxy }()
	vs, err = Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindGo, Module: "m.example/x"})
	if err != nil || strings.Join(vs, " ") != "v1.0.0 v1.1.0" {
		t.Fatalf("versions from the proxy: %v %v", vs, err)
	}
}

// A release recipe naming a Maven artifact discovers its versions
// from Maven Central's metadata; one naming an npm package from the
// registry; one naming neither from the repository's releases.
func TestUpstreamReleaseSources(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/io/grpc/protoc-gen-grpc-java/maven-metadata.xml":
			fmt.Fprint(w, `<?xml version="1.0"?><metadata><groupId>io.grpc</groupId><artifactId>protoc-gen-grpc-java</artifactId><versioning><latest>1.84.0</latest><versions><version>1.83.1</version><version>1.84.0</version></versions></versioning></metadata>`)
		case "/grpc-tools":
			fmt.Fprint(w, `{"versions":{"1.13.0":{},"1.13.1":{}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	savedMaven, savedNpm := endpoints.Maven, endpoints.Npm
	endpoints.Maven, endpoints.Npm = srv.URL, srv.URL
	defer func() { endpoints.Maven, endpoints.Npm = savedMaven, savedNpm }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindRelease, Maven: "io.grpc:protoc-gen-grpc-java"})
	if err != nil || strings.Join(vs, " ") != "v1.83.1 v1.84.0" {
		t.Fatalf("maven: %v %v", vs, err)
	}
	vs, err = Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindRelease, Npm: "grpc-tools"})
	sort.Strings(vs)
	if err != nil || strings.Join(vs, " ") != "v1.13.0 v1.13.1" {
		t.Fatalf("npm: %v %v", vs, err)
	}
}

// A jvm recipe discovers its versions through Maven's metadata, as a
// release recipe naming a Maven artifact does.
func TestUpstreamJvm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/io/grpc/protoc-gen-grpc-kotlin/maven-metadata.xml" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `<metadata><versioning><versions><version>1.4.3</version><version>1.5.0</version></versions></versioning></metadata>`)
	}))
	defer srv.Close()
	saved := endpoints.Maven
	endpoints.Maven = srv.URL
	defer func() { endpoints.Maven = saved }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindJvm, Maven: "io.grpc:protoc-gen-grpc-kotlin"})
	if err != nil || strings.Join(vs, " ") != "v1.4.3 v1.5.0" {
		t.Fatalf("versions from Maven: %v %v", vs, err)
	}
}

// A python recipe discovers its versions on PyPI: the final
// releases serving a file, a pre-release, a development one, one
// with no file and one with every file yanked passed over.
func TestUpstreamPython(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/protoc-gen-py/json" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"info":{"version":"0.6.0"},"releases":{"0.3.0":[],"0.4.0":[{"yanked":true}],"0.5.0":[{"yanked":true},{}],"0.6.0":[{}],"0.7.0rc1":[{}],"0.7.0.dev1":[{}]}}`)
	}))
	defer srv.Close()
	saved := endpoints.PyPI
	endpoints.PyPI = srv.URL
	defer func() { endpoints.PyPI = saved }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindPython, Pypi: "protoc-gen-py"})
	sort.Strings(vs)
	if err != nil || strings.Join(vs, " ") != "v0.5.0 v0.6.0" {
		t.Fatalf("versions from PyPI: %v %v", vs, err)
	}
}

// A dart recipe discovers its versions through the repository's
// releases under its tag prefix: a monorepo's other packages' tags
// are passed over.
func TestUpstreamDart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"protoc_plugin-v25.1.0"},{"tag_name":"protobuf-v6.1.0"},{"tag_name":"protoc_plugin-v25.0.0"}]`)
	}))
	defer srv.Close()
	saved := github.API
	github.API = srv.URL
	defer func() { github.API = saved }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindDart, Repository: "o/r", Tag: "protoc_plugin-v{version}"})
	if err != nil || strings.Join(vs, " ") != "v25.1.0 v25.0.0" {
		t.Fatalf("versions from the releases: %v %v", vs, err)
	}
}

// A swift recipe discovers its versions through the repository's
// releases, as a bazel one does; a tag of another shape is passed.
func TestUpstreamSwift(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/releases" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"tag_name":"1.38.1"},{"tag_name":"protoc-artifactbundle-v32.1"},{"tag_name":"1.38.0","prerelease":true}]`)
	}))
	defer srv.Close()
	saved := github.API
	github.API = srv.URL
	defer func() { github.API = saved }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindSwift, Repository: "o/r", Tag: "{version}"})
	if err != nil || strings.Join(vs, " ") != "v1.38.1" {
		t.Fatalf("versions from the releases: %v %v", vs, err)
	}
}

// A rust recipe discovers its versions from crates.io, the yanked
// ones left out.
func TestUpstreamRust(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/crates/c/versions" || !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"versions":[{"num":"0.9.0","yanked":false},{"num":"0.8.1","yanked":true},{"num":"0.8.0","yanked":false}]}`)
	}))
	defer srv.Close()
	saved := endpoints.Crates
	endpoints.Crates = srv.URL
	defer func() { endpoints.Crates = saved }()
	vs, err := Upstream(context.Background(), &catalog.Plugin{Kind: catalog.KindRust, Crate: "c"})
	if err != nil || strings.Join(vs, " ") != "v0.9.0 v0.8.0" {
		t.Fatalf("crates: %v %v", vs, err)
	}
}
