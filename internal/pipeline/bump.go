package pipeline

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/endpoints"
	"github.com/greatliontech/pb-plugins/internal/github"
	"github.com/greatliontech/pb-plugins/internal/web"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// Discover lists the versions upstream has for a plugin, each as pb
// spells a tag, in any order; what is no version as the catalog
// spells one (catalog.IsVersion) is dropped by the bump.
type Discover func(ctx context.Context, p *catalog.Plugin) ([]string, error)

// Bump appends to each plugin's versions file the stable versions
// upstream has above its highest listed, ascending, and returns them
// by plugin. Versions below the highest are never backfilled: what
// the catalog skipped stays skipped, and a version enters by a hand
// edit alone. A frozen plugin is passed over whole; one naming a
// line takes that major's versions alone. A non-frozen plugin with an
// empty versions file is refused rather than backfilling its entire
// upstream history. All upstream queries complete (memoized by source)
// before any versions file is mutated.
func Bump(ctx context.Context, c *catalog.Catalog, discover Discover) (map[string][]string, error) {
	type planned struct {
		name  string
		fresh []string
	}
	var updates []planned
	cache := map[string][]string{}
	for _, name := range c.Names() {
		p := c.Plugins[name]
		if p.Frozen {
			continue
		}
		if len(p.Versions) == 0 {
			return nil, fmt.Errorf("%s: versions file is empty; seed an initial version before bumping", name)
		}
		var found []string
		if key, ok := upstreamSourceKey(p); ok {
			if cached, hit := cache[key]; hit {
				found = cached
			} else {
				var err error
				found, err = discover(ctx, p)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", name, err)
				}
				cache[key] = found
			}
		} else {
			var err error
			found, err = discover(ctx, p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		highest := p.Versions[len(p.Versions)-1]
		wantDots := strings.Count(highest, ".")
		byCanon := map[string]string{}
		for _, v := range found {
			if !catalog.IsVersion(v) {
				continue
			}
			if semver.Compare(v, highest) <= 0 {
				continue
			}
			if p.Line != "" && semver.Major(v) != p.Line {
				continue
			}
			canon := semver.Canonical(v)
			if prev, exists := byCanon[canon]; !exists || preferVersionSpelling(v, prev, wantDots) {
				byCanon[canon] = v
			}
		}
		if len(byCanon) == 0 {
			continue
		}
		fresh := make([]string, 0, len(byCanon))
		for _, v := range byCanon {
			fresh = append(fresh, v)
		}
		sort.Slice(fresh, func(i, j int) bool { return semver.Compare(fresh[i], fresh[j]) < 0 })
		updates = append(updates, planned{name: name, fresh: fresh})
	}
	added := make(map[string][]string, len(updates))
	for _, u := range updates {
		if err := catalog.AppendVersions(c.VersionsPath(u.name), u.fresh); err != nil {
			return nil, err
		}
		p := c.Plugins[u.name]
		p.Versions = append(p.Versions, u.fresh...)
		added[u.name] = u.fresh
	}
	return added, nil
}

// preferVersionSpelling deterministically chooses between two
// SemVer-equal spellings (such as v36.2 and v36.2.0): prefer the
// component count matching the plugin's existing highest version, then
// 3-component tags over 2-component tags, then lexicographical order.
func preferVersionSpelling(candidate, existing string, wantDots int) bool {
	cDots, eDots := strings.Count(candidate, "."), strings.Count(existing, ".")
	if (cDots == wantDots) != (eDots == wantDots) {
		return cDots == wantDots
	}
	if cDots != eDots {
		return cDots > eDots
	}
	return candidate < existing
}

// upstreamSourceKey identifies the upstream version source a plugin
// queries so plugins sharing a repository, Go module, npm package,
// Maven coordinate, crate, or PyPI project reuse one discovery call.
func upstreamSourceKey(p *catalog.Plugin) (string, bool) {
	switch p.Kind {
	case catalog.KindGo:
		if p.Repository != "" {
			return "release:" + p.Repository + "\x00" + p.Tag, true
		}
		return "go:" + p.Module, true
	case catalog.KindNode:
		return "npm:" + p.Package, true
	case catalog.KindRelease:
		switch {
		case p.Maven != "":
			return "maven:" + p.Maven, true
		case p.Npm != "":
			return "npm:" + p.Npm, true
		}
		return "release:" + p.Repository + "\x00" + p.Tag, true
	case catalog.KindBazel, catalog.KindSwift, catalog.KindDart:
		return "release:" + p.Repository + "\x00" + p.Tag, true
	case catalog.KindRust:
		return "crates:" + p.Crate, true
	case catalog.KindJvm:
		return "maven:" + p.Maven, true
	case catalog.KindPython:
		return "pypi:" + p.Pypi, true
	}
	return "", false
}

// Upstream discovers versions from where each kind's versions live:
// the module proxy for go — the repository's releases where the
// recipe builds from a tag — the npm registry for node, the GitHub
// releases of the repository for release and bazel — Maven Central's
// metadata or the npm registry for a release recipe naming its
// artifact or package — crates.io for rust, Maven Central's metadata
// for jvm.
func Upstream(ctx context.Context, p *catalog.Plugin) ([]string, error) {
	switch p.Kind {
	case catalog.KindGo:
		if p.Repository != "" {
			return releaseVersions(ctx, p.Repository, p.Tag)
		}
		return goVersions(ctx, p.Module)
	case catalog.KindNode:
		return npmVersions(ctx, p.Package)
	case catalog.KindRelease:
		switch {
		case p.Maven != "":
			return mavenVersions(ctx, p.Maven)
		case p.Npm != "":
			return npmVersions(ctx, p.Npm)
		}
		return releaseVersions(ctx, p.Repository, p.Tag)
	case catalog.KindBazel, catalog.KindSwift, catalog.KindDart:
		return releaseVersions(ctx, p.Repository, p.Tag)
	case catalog.KindRust:
		return cratesVersions(ctx, p.Crate)
	case catalog.KindJvm:
		return mavenVersions(ctx, p.Maven)
	case catalog.KindPython:
		return pypiVersions(ctx, p.Pypi)
	}
	return nil, fmt.Errorf("unknown kind %q", p.Kind)
}

// pypiVersions lists the package's final releases from PyPI, the
// pre-releases, the development ones and the ones serving no file
// left out, each as the tag the catalog spells it (`v` before the
// number).
func pypiVersions(ctx context.Context, pkg string) ([]string, error) {
	body, err := web.Get(ctx, endpoints.PyPI+"/"+pkg+"/json", nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Releases map[string][]struct {
			Yanked bool `json:"yanked"`
		} `json:"releases"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var vs []string
	for v, files := range doc.Releases {
		// A release with no file, or every file yanked, serves nothing.
		served := false
		for _, f := range files {
			served = served || !f.Yanked
		}
		if finalReleaseRE.MatchString(v) && served {
			vs = append(vs, "v"+v)
		}
	}
	return vs, nil
}

// finalReleaseRE is a PEP 440 final release: numbers and dots alone.
var finalReleaseRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)

func goVersions(ctx context.Context, mod string) ([]string, error) {
	escaped, err := module.EscapePath(mod)
	if err != nil {
		return nil, err
	}
	body, err := web.Get(ctx, endpoints.Proxy+"/"+escaped+"/@v/list", nil)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(body)), nil
}

func npmVersions(ctx context.Context, pkg string) ([]string, error) {
	body, err := web.Get(ctx, endpoints.Npm+"/"+pkg, map[string]string{"Accept": "application/vnd.npm.install-v1+json"})
	if err != nil {
		return nil, err
	}
	var doc struct {
		Versions map[string]json.RawMessage `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var vs []string
	for v := range doc.Versions {
		vs = append(vs, "v"+v)
	}
	return vs, nil
}

// cratesVersions lists the crate's versions from crates.io, the
// yanked ones left out; the registry asks every client to name
// itself.
func cratesVersions(ctx context.Context, crate string) ([]string, error) {
	body, err := web.Get(ctx, endpoints.Crates+"/api/v1/crates/"+crate+"/versions", map[string]string{"User-Agent": endpoints.UserAgent})
	if err != nil {
		return nil, err
	}
	var doc struct {
		Versions []struct {
			Num    string `json:"num"`
			Yanked bool   `json:"yanked"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var vs []string
	for _, v := range doc.Versions {
		if !v.Yanked {
			vs = append(vs, "v"+v.Num)
		}
	}
	return vs, nil
}

// mavenVersions lists the artifact's versions from Maven Central's
// metadata, `group:artifact` laid out as the repository has it.
func mavenVersions(ctx context.Context, artifact string) ([]string, error) {
	group, name, _ := strings.Cut(artifact, ":")
	body, err := web.Get(ctx, endpoints.Maven+"/"+strings.ReplaceAll(group, ".", "/")+"/"+name+"/maven-metadata.xml", nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Versions []string `xml:"versioning>versions>version"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	var vs []string
	for _, v := range doc.Versions {
		vs = append(vs, "v"+v)
	}
	return vs, nil
}

// releaseVersions lists the repository's releases, neither drafts
// nor prereleases, and reads a version from each tag through the
// recipe's tag template: the tag is `<prefix><version><suffix>`
// around `{version}`, and a tag of another shape is no version.
func releaseVersions(ctx context.Context, repo, template string) ([]string, error) {
	prefix, suffix, _ := strings.Cut(template, "{version}")
	releases, err := github.Releases(ctx, repo)
	if err != nil {
		return nil, err
	}
	var vs []string
	for _, r := range releases {
		if r.Draft || r.Prerelease {
			continue
		}
		if v, ok := TagVersion(r.Tag, prefix, suffix); ok {
			vs = append(vs, v)
		}
	}
	return vs, nil
}

// TagVersion reads pb's `v`-spelled version from an upstream tag of
// the shape `<prefix><number><suffix>`.
func TagVersion(tag, prefix, suffix string) (string, bool) {
	if !strings.HasPrefix(tag, prefix) || !strings.HasSuffix(tag, suffix) || len(tag) < len(prefix)+len(suffix) {
		return "", false
	}
	number := tag[len(prefix) : len(tag)-len(suffix)]
	if v := "v" + number; catalog.IsVersion(v) {
		return v, true
	}
	return "", false
}
