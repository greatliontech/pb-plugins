// Command catalog drives the plugin catalog's pipeline:
//
//	catalog check                                        validate the catalog
//	catalog plan [--all] [--plugins <p>[,...]] [--json]  what the registry lacks
//	catalog tree <plugin> <version> --platform <os/arch>[,...] --out <dir>
//	catalog publish <plugin> <version> --trees <dir> [--force]
//	catalog bump                        append upstream's new versions
//	catalog toolchain <kind>            the toolchain the catalog pins
//	catalog target <kind>               the host's target a tree job adds
//	catalog sdk <kind>                  the SDK the target needs: its URL and the pinned checksum
//	catalog jdk <kind>                  the host's JDK of the pinned release: its URL and Adoptium's checksum
//
// Every command reads the catalog at --catalog, the working directory
// by default.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/pipeline"
	"github.com/greatliontech/pb-plugins/internal/recipe"
	"github.com/greatliontech/pb-plugins/internal/registry"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "catalog:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	return runTo(ctx, args, os.Stdout)
}

func runTo(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("a command is required: check, plan, tree, publish, bump")
	}
	fs := flag.NewFlagSet("catalog "+args[0], flag.ContinueOnError)
	dir := fs.String("catalog", ".", "the catalog's directory")
	var (
		all       = fs.Bool("all", false, "plan: every version, published or not")
		plugins   = fs.String("plugins", "", "plan: comma-separated plugin names to plan (all when empty)")
		asJSON    = fs.Bool("json", false, "plan: the matrix as JSON")
		platforms = fs.String("platform", "", "tree: the platforms, comma-separated")
		out       = fs.String("out", "trees", "tree: the directory the trees are written under")
		trees     = fs.String("trees", "trees", "publish: the directory the trees lie under")
		cosign    = fs.String("cosign", "cosign", "publish: the cosign executable")
		force     = fs.Bool("force", false, "publish: overwrite an existing tag with a newly built index")
	)
	rest, err := parseInterspersed(fs, args[1:])
	if err != nil {
		return err
	}
	c, err := catalog.Load(*dir)
	if err != nil {
		return err
	}
	switch args[0] {
	case "check":
		fmt.Fprintf(stdout, "%d plugins, %d versions\n", len(c.Plugins), countVersions(c))
		return nil
	case "plan":
		if len(rest) != 0 {
			return fmt.Errorf("plan takes no positional arguments (use --plugins <p>[,...]): %v", rest)
		}
		var only []string
		if *plugins != "" {
			only = strings.Split(*plugins, ",")
		}
		plan, err := pipeline.Compute(ctx, c, registry.New().Signed, *all, only...)
		if err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(stdout).Encode(plan)
		}
		fmt.Fprint(stdout, plan)
		return nil
	case "tree":
		if len(rest) != 2 || *platforms == "" {
			return fmt.Errorf("tree <plugin> <version> --platform <os/arch>[,...] [--out <dir>]")
		}
		return recipe.Build(ctx, c, rest[0], rest[1], strings.Split(*platforms, ","), *out)
	case "publish":
		if len(rest) != 2 {
			return fmt.Errorf("publish <plugin> <version> [--trees <dir>] [--force]")
		}
		p := &pipeline.Publisher{Catalog: c, Registry: registry.New(), Cosign: *cosign, Trees: *trees, Force: *force, Out: stdout}
		return p.Publish(ctx, rest[0], rest[1])
	case "toolchain":
		if len(rest) != 1 {
			return fmt.Errorf("toolchain <kind>")
		}
		v, ok := c.Toolchains[rest[0]]
		if !ok {
			return fmt.Errorf("no toolchain pinned for %q", rest[0])
		}
		fmt.Fprintln(stdout, v)
		return nil
	case "target":
		if len(rest) != 1 {
			return fmt.Errorf("target <kind>")
		}
		kind := catalog.Kind(rest[0])
		if !kind.Known() {
			return fmt.Errorf("no kind %q", rest[0])
		}
		fmt.Fprintln(stdout, recipe.Target(kind, recipe.Host()))
		return nil
	case "sdk":
		if len(rest) != 1 {
			return fmt.Errorf("sdk <kind>")
		}
		if catalog.Kind(rest[0]) != catalog.KindSwift {
			return fmt.Errorf("no SDK for kind %q", rest[0])
		}
		v, ok := c.Toolchains[rest[0]]
		if !ok {
			return fmt.Errorf("no toolchain pinned for %q", rest[0])
		}
		pin := c.SDKs[rest[0]]
		url, err := recipe.PinnedStaticSDK(ctx, v, pin)
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, url, pin)
		return nil
	case "jdk":
		if len(rest) != 1 {
			return fmt.Errorf("jdk <kind>")
		}
		if catalog.Kind(rest[0]) != catalog.KindJvm {
			return fmt.Errorf("no JDK for kind %q", rest[0])
		}
		v, ok := c.Toolchains[rest[0]]
		if !ok {
			return fmt.Errorf("no toolchain pinned for %q", rest[0])
		}
		link, sum, err := recipe.JDKAsset(ctx, v, recipe.Host())
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, link, sum)
		return nil
	case "bump":
		added, err := pipeline.Bump(ctx, c, pipeline.Upstream)
		if err != nil {
			return err
		}
		for _, name := range c.Names() {
			if vs := added[name]; len(vs) > 0 {
				fmt.Fprintf(stdout, "%s: %s\n", name, strings.Join(vs, " "))
			}
		}
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// parseInterspersed parses flags wherever they stand among the
// positional arguments, which are returned in order.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func countVersions(c *catalog.Catalog) int {
	n := 0
	for _, p := range c.Plugins {
		n += len(p.Versions)
	}
	return n
}
