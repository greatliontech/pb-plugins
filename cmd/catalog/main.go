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
		return fmt.Errorf("a command is required: check, plan, tree, publish, bump, toolchain, target, sdk, jdk")
	}
	cmd := args[0]
	fs := flag.NewFlagSet("catalog "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("catalog", ".", "the catalog's directory")

	switch cmd {
	case "check":
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return fmt.Errorf("check takes no positional arguments: %v", rest)
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%d plugins, %d versions\n", len(c.Plugins), countVersions(c))
		return nil
	case "plan":
		all := fs.Bool("all", false, "plan: every version, published or not")
		plugins := fs.String("plugins", "", "plan: comma-separated plugin names to plan (all when empty)")
		asJSON := fs.Bool("json", false, "plan: the matrix as JSON")
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return fmt.Errorf("plan takes no positional arguments (use --plugins <p>[,...]): %v", rest)
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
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
		platforms := fs.String("platform", "", "tree: the platforms, comma-separated")
		out := fs.String("out", "trees", "tree: the directory the trees are written under")
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 2 || *platforms == "" {
			return fmt.Errorf("tree <plugin> <version> --platform <os/arch>[,...] [--out <dir>]")
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
		}
		return recipe.Build(ctx, c, rest[0], rest[1], strings.Split(*platforms, ","), *out)
	case "publish":
		trees := fs.String("trees", "trees", "publish: the directory the trees lie under")
		cosign := fs.String("cosign", "cosign", "publish: the cosign executable")
		force := fs.Bool("force", false, "publish: overwrite an existing tag with a newly built index")
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 2 {
			return fmt.Errorf("publish <plugin> <version> [--trees <dir>] [--force]")
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
		}
		p := &pipeline.Publisher{Catalog: c, Registry: registry.New(), Cosign: *cosign, Trees: *trees, Force: *force, Out: stdout}
		return p.Publish(ctx, rest[0], rest[1])
	case "toolchain":
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return fmt.Errorf("toolchain <kind>")
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
		}
		v, ok := c.Toolchains[rest[0]]
		if !ok {
			return fmt.Errorf("no toolchain pinned for %q", rest[0])
		}
		fmt.Fprintln(stdout, v)
		return nil
	case "target":
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return fmt.Errorf("target <kind>")
		}
		if _, err := catalog.Load(*dir); err != nil {
			return err
		}
		kind := catalog.Kind(rest[0])
		if !kind.Known() {
			return fmt.Errorf("no kind %q", rest[0])
		}
		fmt.Fprintln(stdout, recipe.Target(kind, recipe.Host()))
		return nil
	case "sdk":
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return fmt.Errorf("sdk <kind>")
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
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
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 1 {
			return fmt.Errorf("jdk <kind>")
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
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
		rest, err := parseInterspersed(fs, args[1:])
		if err != nil {
			return err
		}
		if len(rest) != 0 {
			return fmt.Errorf("bump takes no positional arguments: %v", rest)
		}
		c, err := catalog.Load(*dir)
		if err != nil {
			return err
		}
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
	return fmt.Errorf("unknown command %q", cmd)
}

// parseInterspersed parses flags wherever they stand among the
// positional arguments, which are returned in order. A bare `--`
// terminates flag parsing; every argument after it is returned
// verbatim as a positional argument.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	type boolFlag interface {
		IsBoolFlag() bool
	}
	var positional []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(positional, args[1:]...), nil
		}
		if len(arg) < 2 || arg[0] != '-' {
			positional = append(positional, arg)
			args = args[1:]
			continue
		}
		trimmed := arg[1:]
		if strings.HasPrefix(trimmed, "-") {
			trimmed = trimmed[1:]
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "=") || strings.Contains(trimmed, "=") {
			if err := fs.Parse(args[:1]); err != nil {
				return nil, err
			}
			args = args[1:]
			continue
		}
		f := fs.Lookup(trimmed)
		if f == nil {
			if err := fs.Parse(args[:1]); err != nil {
				return nil, err
			}
			args = args[1:]
			continue
		}
		if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
			if err := fs.Parse(args[:1]); err != nil {
				return nil, err
			}
			args = args[1:]
			continue
		}
		if len(args) < 2 {
			if err := fs.Parse(args[:1]); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("flag needs an argument: %s", arg)
		}
		if err := fs.Parse(args[:2]); err != nil {
			return nil, err
		}
		args = args[2:]
	}
	return positional, nil
}

func countVersions(c *catalog.Catalog) int {
	n := 0
	for _, p := range c.Plugins {
		n += len(p.Versions)
	}
	return n
}
