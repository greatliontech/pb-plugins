package recipe

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/web"
)

// buildBazel fetches the source archive, extracts it with the
// recipe's leading components stripped, copies the recipe's own files
// (plugins/<name>/files) into the source tree at the directory the
// recipe names, builds the target with bazel on the host
// itself and copies the output to the tree. bazelisk is preferred
// where present so the source's own .bazelversion picks the bazel.
func buildBazel(ctx context.Context, c *catalog.Catalog, name string, p *catalog.Plugin, version string, platforms []string, out string) error {
	if len(platforms) != 1 {
		return fmt.Errorf("%s: a bazel recipe builds one platform, the host's", name)
	}
	pl := platforms[0]
	// bazel's own paths nest deep; on windows the source tree sits
	// under a short root so the build's paths stay within the
	// platform's limit.
	root := ""
	if runtime.GOOS == "windows" {
		root = `C:\b`
		if err := os.MkdirAll(root, 0o755); err != nil {
			return err
		}
	}
	src, err := os.MkdirTemp(root, "src-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(src)
	url := catalog.Expand(p.Archive, version, pl)
	if err := extractTarInto(ctx, url, p.Strip, src); err != nil {
		return err
	}
	if p.Files != "" {
		from := filepath.Join(c.Dir, "plugins", filepath.FromSlash(name), "files")
		if err := copyTree(from, filepath.Join(src, p.Files), irregularRefused); err != nil {
			return err
		}
	}
	bazel := "bazelisk"
	if _, err := exec.LookPath(bazel); err != nil {
		bazel = "bazel"
	}
	args := bazelArgs(p, runtime.GOOS)
	env := bazelEnv(ctx, runtime.GOOS, runtime.GOARCH)
	// The build's server holds the output base open; stop it with the
	// same startup flags (including --output_user_root on windows) even
	// on failure so deferred os.RemoveAll(src) can clean up cleanly.
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = run(sctx, src, env, bazel, bazelShutdownArgs(p, runtime.GOOS)...)
	}()
	if err := run(ctx, src, env, bazel, args...); err != nil {
		return err
	}
	built := filepath.Join(src, filepath.FromSlash(catalog.Expand(p.Output, version, pl)))
	if err := layDown(p.Kind, name, pl, built, filepath.Join(TreeDir(out, pl), p.Entrypoint)); err != nil {
		return err
	}
	return nil
}

// bazelEnv returns the extra environment variables passed to bazelisk.
// A source tree's own `tools/bazel` wrapper is a shell script, which
// bazelisk cannot run on windows; BAZELISK_SKIP_WRAPPER makes bazelisk
// run the bazel named by .bazelversion directly. On windows, when
// BAZEL_LLVM is unset, bazel's rules_cc checks standalone
// C:\Program Files\LLVM before Visual Studio's own bundled LLVM, which
// fails MSVC STL version checks (STL1000) whenever Visual Studio's
// headers are newer than standalone LLVM; pointing BAZEL_LLVM at the
// active Visual Studio installation's VC\Tools\Llvm pairs clang-cl with
// the exact MSVC STL headers bazel compiles against.
func bazelEnv(ctx context.Context, goos, goarch string) []string {
	env := []string{"BAZELISK_SKIP_WRAPPER=true"}
	if goos != "windows" {
		return env
	}
	vswhere := func(component string) (string, error) {
		pf := cleanWinPathEnv(os.Getenv("PROGRAMFILES(X86)"))
		if pf == "" {
			pf = `C:\Program Files (x86)`
		}
		exe := winJoin(pf, "Microsoft Visual Studio", "Installer", "vswhere.exe")
		if !regularFileExists(exe) {
			var err error
			exe, err = exec.LookPath("vswhere.exe")
			if err != nil {
				return "", err
			}
		}
		out, err := exec.CommandContext(ctx, exe, "-requires", component, "-property", "installationPath", "-latest").Output()
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	if llvm := windowsBazelLLVM(goarch, os.Getenv("BAZEL_LLVM"), os.Getenv("BAZEL_VC"), os.Getenv("BAZEL_VS"), vswhere, regularFileExists); llvm != "" {
		fmt.Fprintf(os.Stderr, "+ BAZEL_LLVM=%s\n", llvm)
		env = append(env, "BAZEL_LLVM="+llvm)
	}
	return env
}

// windowsBazelLLVM resolves the Visual Studio bundled LLVM root matching
// the Visual Studio installation bazel selects (BAZEL_VC, then BAZEL_VS,
// then the latest installation reported by vswhere). It returns "" if
// BAZEL_LLVM is already set, no Visual Studio installation is found, or
// the bundled LLVM lacks any tool rules_cc requires (clang-cl.exe,
// lld-link.exe, llvm-lib.exe).
func windowsBazelLLVM(goarch, bazelLLVM, bazelVC, bazelVS string, vswhere func(component string) (string, error), hasFile func(string) bool) string {
	if cleanWinPathEnv(bazelLLVM) != "" {
		return ""
	}
	vcDir := cleanWinPathEnv(bazelVC)
	if vcDir == "" {
		if vs := cleanWinPathEnv(bazelVS); vs != "" {
			vcDir = winJoin(vs, "VC")
		}
	}
	if vcDir == "" && vswhere != nil {
		component := "Microsoft.VisualStudio.Component.VC.Tools.x86.x64"
		if goarch == "arm64" {
			component = "Microsoft.VisualStudio.Component.VC.Tools.ARM64"
		}
		install, err := vswhere(component)
		if err == nil {
			if trimmed := cleanWinPathEnv(install); trimmed != "" {
				vcDir = winJoin(trimmed, "VC")
			}
		}
	}
	if vcDir == "" {
		return ""
	}
	var candidates []string
	switch goarch {
	case "amd64":
		candidates = append(candidates, winJoin(vcDir, "Tools", "Llvm", "x64"))
	case "arm64":
		candidates = append(candidates, winJoin(vcDir, "Tools", "Llvm", "ARM64"))
	}
	candidates = append(candidates, winJoin(vcDir, "Tools", "Llvm"))
	for _, dir := range candidates {
		if hasFile(winJoin(dir, "bin", "clang-cl.exe")) &&
			hasFile(winJoin(dir, "bin", "lld-link.exe")) &&
			hasFile(winJoin(dir, "bin", "llvm-lib.exe")) {
			return dir
		}
	}
	return ""
}

// cleanWinPathEnv matches rules_cc's _get_path_env_var normalization:
// trims whitespace, strips surrounding double quotes (common under
// Windows cmd.exe), and trims trailing path separators.
func cleanWinPathEnv(v string) string {
	s := strings.TrimSpace(v)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return strings.TrimRight(s, `\/`)
}

func winJoin(base string, elems ...string) string {
	out := strings.TrimRight(base, `\/`)
	for _, e := range elems {
		out += `\` + strings.Trim(e, `\/`)
	}
	return out
}

func regularFileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// bazelStartupArgs returns the startup options shared by `build` and
// `shutdown` so both commands address the same Bazel server instance.
func bazelStartupArgs(p *catalog.Plugin, goos string) []string {
	opts := p.Options[goos]
	args := append([]string{}, opts.Startup...)
	if goos == "windows" {
		args = append(args, "--output_user_root=C:/b/out")
	}
	return append(args, "--host_jvm_args=-Djava.net.preferIPv4Stack=true")
}

// bazelArgs composes the build: the startup options for the operating
// system, then `build -c opt` with the recipe's build options and the
// target.
func bazelArgs(p *catalog.Plugin, goos string) []string {
	args := bazelStartupArgs(p, goos)
	args = append(args, "build", "-c", "opt")
	args = append(args, p.Options[goos].Build...)
	return append(args, p.Target)
}

// bazelShutdownArgs composes `shutdown` with the build's startup options.
func bazelShutdownArgs(p *catalog.Plugin, goos string) []string {
	return append(bazelStartupArgs(p, goos), "shutdown")
}

// extractTarInto fetches a gzip-compressed tar and extracts it into
// dir with its leading path components stripped (untar).
func extractTarInto(ctx context.Context, url string, strip int, dir string) error {
	fmt.Fprintf(os.Stderr, "+ fetch %s\n", url)
	body, err := web.Open(ctx, url, nil)
	if err != nil {
		return err
	}
	defer body.Close()
	return untar(body, strip, dir)
}
