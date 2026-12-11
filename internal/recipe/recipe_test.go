package recipe

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"debug/pe"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/greatliontech/pb-plugins/internal/catalog"
	"github.com/greatliontech/pb-plugins/internal/endpoints"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/pluginpb"
)

func tarGz(t *testing.T, entries map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		mode := int64(0o644)
		if strings.HasSuffix(name, "/") {
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if strings.Contains(name, "bin/") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	for name, target := range links {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target}); err != nil {
			t.Fatal(err)
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipped(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

// A release asset's member lands as the tree's entrypoint from a
// tar.gz and from a zip; a missing member and a status other than
// 200 refuse.
func TestExtractURL(t *testing.T) {
	files := map[string][]byte{
		"/a.tar.gz": tarGz(t, map[string]string{"bin/": "", "bin/e": string(elfOf(elf.EM_X86_64)), "readme": "r"}, nil),
		"/a.zip":    zipped(t, map[string]string{"bin/e.exe": string(peOf(pe.IMAGE_FILE_MACHINE_AMD64)), "readme": "r"}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	out := filepath.Join(dir, "e")
	if err := fetchAsset(context.Background(), srv.URL+"/a.tar.gz", "", "bin/e", "linux/amd64", out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, elfOf(elf.EM_X86_64)) {
		t.Errorf("tar member %q", b)
	}
	if err := fetchAsset(context.Background(), srv.URL+"/a.zip", "", "bin/e.exe", "windows/amd64", out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, peOf(pe.IMAGE_FILE_MACHINE_AMD64)) {
		t.Errorf("zip member %q", b)
	}
	if err := fetchAsset(context.Background(), srv.URL+"/a.zip", "", "bin/other", "windows/amd64", out); err == nil || !strings.Contains(err.Error(), "no member") {
		t.Errorf("missing member: %v", err)
	}
	if err := fetchAsset(context.Background(), srv.URL+"/missing.zip", "", "bin/e", "linux/amd64", out); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("missing asset: %v", err)
	}
	if err := fetchAsset(context.Background(), srv.URL+"/a.tar.gz", "", "bin/e", "linux/amd64", filepath.Join(dir, "deep", "e")); err != nil {
		t.Errorf("a missing directory is created: %v", err)
	}
}

// A release asset named by URL is fetched there, its templates
// filled; one named by its file name under the repository's release
// at the version's tag via endpoints.GitHub.
func TestAssetURL(t *testing.T) {
	byURL := &catalog.Plugin{Assets: map[string]string{"windows/amd64": "https://h/{version}/p-{version}{exe}"}}
	if got := assetURL(byURL, "v1.2.0", "windows/amd64"); got != "https://h/1.2.0/p-1.2.0.exe" {
		t.Errorf("by URL: %s", got)
	}
	byName := &catalog.Plugin{Repository: "o/r", Tag: "v{version}", Assets: map[string]string{"linux/amd64": "p-{version}-linux.tar.gz"}}
	if got := assetURL(byName, "v1.2.0", "linux/amd64"); got != "https://github.com/o/r/releases/download/v1.2.0/p-1.2.0-linux.tar.gz" {
		t.Errorf("by name: %s", got)
	}
	saved := endpoints.GitHub
	endpoints.GitHub = "http://gh.example"
	defer func() { endpoints.GitHub = saved }()
	if got := assetURL(byName, "v1.2.0", "linux/amd64"); got != "http://gh.example/o/r/releases/download/v1.2.0/p-1.2.0-linux.tar.gz" {
		t.Errorf("custom endpoints.GitHub: %s", got)
	}
}

// elfOf, machoOf, fatOf and peOf are the smallest headers the
// standard library's parsers read as an executable of the machine.
func elfOf(machine elf.Machine) []byte {
	b := make([]byte, 64)
	copy(b, "\x7fELF")
	b[4], b[5], b[6] = 2, 1, 1 // 64-bit, little-endian, version 1
	binary.LittleEndian.PutUint16(b[16:], 2)
	binary.LittleEndian.PutUint16(b[18:], uint16(machine))
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[52:], 64) // the header's size
	return b
}

// elfWithInterp is elfOf with one program header, PT_INTERP: a
// dynamically linked executable as the loader sees it.
func elfWithInterp(machine elf.Machine) []byte {
	b := append(elfOf(machine), make([]byte, 56)...)
	binary.LittleEndian.PutUint64(b[32:], 64) // the program headers' offset
	binary.LittleEndian.PutUint16(b[54:], 56) // one entry's size
	binary.LittleEndian.PutUint16(b[56:], 1)  // one entry
	binary.LittleEndian.PutUint32(b[64:], uint32(elf.PT_INTERP))
	return b
}

func machoOf(cpu macho.Cpu) []byte {
	b := make([]byte, 32)
	binary.LittleEndian.PutUint32(b, 0xfeedfacf)
	binary.LittleEndian.PutUint32(b[4:], uint32(cpu))
	binary.LittleEndian.PutUint32(b[12:], 2) // an executable
	return b
}

// machoLoading is machoOf with one LC_LOAD_DYLIB command per
// library named; a name prefixed `weak:` is bound by
// LC_LOAD_WEAK_DYLIB instead, its name at an offset past the
// command's fixed words, as the offset word allows; one prefixed
// `rpath:` is an LC_RPATH run path.
func machoLoading(cpu macho.Cpu, libs ...string) []byte {
	var cmds []byte
	for _, lib := range libs {
		kind, off := uint32(macho.LoadCmdDylib), 24
		if strings.HasPrefix(lib, "weak:") {
			kind, lib, off = 0x80000018, strings.TrimPrefix(lib, "weak:"), 32
		}
		if strings.HasPrefix(lib, "rpath:") {
			kind, lib, off = 0x8000001c, strings.TrimPrefix(lib, "rpath:"), 12
		}
		name := append([]byte(lib), 0)
		for len(name)%8 != 0 {
			name = append(name, 0)
		}
		cmd := make([]byte, off)
		binary.LittleEndian.PutUint32(cmd, kind)
		binary.LittleEndian.PutUint32(cmd[4:], uint32(off+len(name)))
		binary.LittleEndian.PutUint32(cmd[8:], uint32(off)) // the name's offset
		cmds = append(cmds, append(cmd, name...)...)
	}
	b := machoOf(cpu)
	binary.LittleEndian.PutUint32(b[16:], uint32(len(libs)))
	binary.LittleEndian.PutUint32(b[20:], uint32(len(cmds)))
	return append(b, cmds...)
}

// fatOfBodies is a universal executable over the thin ones given.
func fatOfBodies(thins ...[]byte) []byte {
	b := make([]byte, 8+20*len(thins))
	binary.BigEndian.PutUint32(b, 0xcafebabe)
	binary.BigEndian.PutUint32(b[4:], uint32(len(thins)))
	var bodies []byte
	for i, thin := range thins {
		cpu := binary.LittleEndian.Uint32(thin[4:])
		off := len(b) + len(bodies)
		binary.BigEndian.PutUint32(b[8+20*i:], cpu)
		binary.BigEndian.PutUint32(b[8+20*i+8:], uint32(off))
		binary.BigEndian.PutUint32(b[8+20*i+12:], uint32(len(thin)))
		bodies = append(bodies, thin...)
	}
	return append(b, bodies...)
}

func fatOf(cpus ...macho.Cpu) []byte {
	b := make([]byte, 8+20*len(cpus))
	binary.BigEndian.PutUint32(b, 0xcafebabe)
	binary.BigEndian.PutUint32(b[4:], uint32(len(cpus)))
	var bodies []byte
	for i, cpu := range cpus {
		thin := machoOf(cpu)
		off := len(b) + len(bodies)
		binary.BigEndian.PutUint32(b[8+20*i:], uint32(cpu))
		binary.BigEndian.PutUint32(b[8+20*i+8:], uint32(off))
		binary.BigEndian.PutUint32(b[8+20*i+12:], uint32(len(thin)))
		bodies = append(bodies, thin...)
	}
	return append(b, bodies...)
}

func peOf(machine uint16) []byte {
	b := make([]byte, 64+24+112)
	copy(b, "MZ")
	binary.LittleEndian.PutUint32(b[0x3c:], 64)
	copy(b[64:], "PE\x00\x00")
	binary.LittleEndian.PutUint16(b[68:], machine)
	binary.LittleEndian.PutUint16(b[84:], 112) // a PE32+ optional header with no data directories
	binary.LittleEndian.PutUint16(b[88:], 0x20b)
	return b
}

// An asset that is the executable itself lands as the entrypoint
// whole where its header is the platform's executable's, machine
// included — an archive of another shape, or another architecture's
// executable, bare or extracted, is refused with nothing left; a
// sha256 published beside an asset is verified before the asset is
// read, a mismatch or a missing digest refusing it with nothing
// written, the digest read as the first word of the sidecar in
// either case.
func TestFetchAssetBareAndVerified(t *testing.T) {
	exe := elfOf(elf.EM_X86_64)
	sum := sha256.Sum256(exe)
	archive := tarGz(t, map[string]string{"bin/": "", "bin/e": string(exe)}, nil)
	archiveSum := sha256.Sum256(archive)
	files := map[string][]byte{
		"/p-1.0.exe":        exe,
		"/p-1.0.exe.sha256": []byte(strings.ToUpper(hex.EncodeToString(sum[:])) + "  p-1.0.exe\n"),
		"/wrong.exe":        exe,
		"/wrong.exe.sha256": []byte(strings.Repeat("0", 64) + "\n"),
		"/nosum.exe":        exe,
		"/a.tar.gz":         archive,
		"/a.tar.gz.sha256":  []byte(hex.EncodeToString(archiveSum[:])),
		"/x.tar.xz":         []byte("\xfd7zXZ\x00 compressed"),
		"/arm.elf":          elfOf(elf.EM_AARCH64),
		"/mac":              machoOf(macho.CpuArm64),
		"/fat":              fatOf(macho.CpuAmd64, macho.CpuArm64),
		"/fat-amd":          fatOf(macho.CpuAmd64),
		"/win.exe":          peOf(pe.IMAGE_FILE_MACHINE_AMD64),
		"/win-arm.exe":      peOf(pe.IMAGE_FILE_MACHINE_ARM64),
		"/arm.zip":          zipped(t, map[string]string{"bin/e": string(elfOf(elf.EM_AARCH64))}),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	out := filepath.Join(dir, "e")
	if err := fetchAsset(context.Background(), srv.URL+"/p-1.0.exe", "sha256", "", "linux/amd64", out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); !bytes.Equal(b, exe) {
		t.Errorf("the bare asset: %q", b)
	}
	if fi, _ := os.Stat(out); runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
		t.Error("the bare asset is not executable")
	}
	if err := fetchAsset(context.Background(), srv.URL+"/wrong.exe", "sha256", "", "linux/amd64", filepath.Join(dir, "w")); err == nil || !strings.Contains(err.Error(), "upstream publishes") {
		t.Errorf("a mismatched digest: %v", err)
	}
	if err := fetchAsset(context.Background(), srv.URL+"/nosum.exe", "sha256", "", "linux/amd64", filepath.Join(dir, "n")); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a missing digest: %v", err)
	}
	refusals := map[string]struct{ asset, member, platform string }{
		"x":  {"/x.tar.xz", "", "linux/amd64"},
		"a":  {"/arm.elf", "", "linux/amd64"},
		"m":  {"/mac", "", "linux/arm64"},
		"f":  {"/fat-amd", "", "darwin/arm64"},
		"wa": {"/win-arm.exe", "", "windows/amd64"},
		"z":  {"/arm.zip", "bin/e", "linux/amd64"},
	}
	for name, r := range refusals {
		if err := fetchAsset(context.Background(), srv.URL+r.asset, "", r.member, r.platform, filepath.Join(dir, name)); err == nil || !strings.Contains(err.Error(), "no executable of "+r.platform) && !strings.Contains(err.Error(), "executable of "+r.platform) {
			t.Errorf("%s refused: %v", r.asset, err)
		}
	}
	for _, refused := range []string{"w", "n", "x", "a", "m", "f", "wa", "z"} {
		if _, err := os.Stat(filepath.Join(dir, refused)); err == nil {
			t.Errorf("a refused asset was left: %s", refused)
		}
	}
	admissions := map[string]struct{ asset, platform string }{
		"mac":  {"/mac", "darwin/arm64"},
		"fat1": {"/fat", "darwin/amd64"},
		"fat2": {"/fat", "darwin/arm64"},
		"win":  {"/win.exe", "windows/amd64"},
		"wa2":  {"/win-arm.exe", "windows/arm64"},
		"arm":  {"/arm.elf", "linux/arm64"},
	}
	for name, a := range admissions {
		if err := fetchAsset(context.Background(), srv.URL+a.asset, "", "", a.platform, filepath.Join(dir, name)); err != nil {
			t.Errorf("%s for %s: %v", a.asset, a.platform, err)
		}
	}
	if err := fetchAsset(context.Background(), srv.URL+"/a.tar.gz", "sha256", "bin/e", "linux/amd64", filepath.Join(dir, "t")); err != nil {
		t.Fatalf("a verified archive: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "t")); !bytes.Equal(b, exe) {
		t.Errorf("the verified archive's member: %q", b)
	}
}

// A release recipe lays one tree per platform from the asset each
// names, the member a platform's own where the recipe names one.
func TestBuildReleaseMembers(t *testing.T) {
	files := map[string][]byte{
		"/v1.0.0/linux.tar.gz":  tarGz(t, map[string]string{"bin/": "", "bin/e": string(elfOf(elf.EM_X86_64))}, nil),
		"/v1.0.0/darwin.tar.gz": tarGz(t, map[string]string{"x64/": "", "x64/e": string(machoOf(macho.CpuAmd64))}, nil),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	p := &catalog.Plugin{Kind: catalog.KindRelease, Entrypoint: "e", Member: "bin/e", Members: map[string]string{"darwin/amd64": "x64/e"}, Assets: map[string]string{
		"linux/amd64":  srv.URL + "/v{version}/linux.tar.gz",
		"darwin/amd64": srv.URL + "/v{version}/darwin.tar.gz",
	}}
	out := t.TempDir()
	if err := buildRelease(context.Background(), p, "v1.0.0", []string{"linux/amd64", "darwin/amd64"}, out); err != nil {
		t.Fatal(err)
	}
	for pl, want := range map[string][]byte{"linux/amd64": elfOf(elf.EM_X86_64), "darwin/amd64": machoOf(macho.CpuAmd64)} {
		if b, _ := os.ReadFile(filepath.Join(TreeDir(out, pl), "e")); !bytes.Equal(b, want) {
			t.Errorf("%s: %q", pl, b)
		}
	}
}

// A source archive extracts with its leading components stripped,
// executables keeping their bit, links within the archive kept and
// a link escaping it refused; the recipe's files copy in over it.
func TestExtractTarInto(t *testing.T) {
	archive := tarGz(t, map[string]string{"root-1.0/": "", "root-1.0/BUILD": "b", "root-1.0/src/": "", "root-1.0/src/bin/x": "x"}, map[string]string{"root-1.0/src/link": "bin/x"})
	escaping := tarGz(t, map[string]string{"root-1.0/a": "a"}, map[string]string{"root-1.0/link": "../../etc/passwd"})
	throttled := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.tar.gz":
			// Refused for the moment once, as the shared runners are.
			if throttled == 0 {
				throttled++
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Write(archive)
		case "/escape.tar.gz":
			w.Write(escaping)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := extractTarInto(context.Background(), srv.URL+"/ok.tar.gz", 1, dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "BUILD")); string(b) != "b" {
		t.Errorf("BUILD %q", b)
	}
	// windows has no executable bit, and spells a link's target with
	// its own separator.
	if fi, err := os.Stat(filepath.Join(dir, "src", "bin", "x")); err != nil || (runtime.GOOS != "windows" && fi.Mode()&0o111 == 0) {
		t.Errorf("bin/x: %v %v", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(dir, "src", "link")); err != nil || filepath.ToSlash(target) != "bin/x" {
		t.Errorf("link %q %v", target, err)
	}
	if err := extractTarInto(context.Background(), srv.URL+"/escape.tar.gz", 1, t.TempDir()); err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Errorf("escaping link: %v", err)
	}
	from := t.TempDir()
	os.MkdirAll(filepath.Join(from, "sub"), 0o755)
	os.WriteFile(filepath.Join(from, "BUILD.bazel"), []byte("new"), 0o644)
	os.WriteFile(filepath.Join(from, "sub", "x.cc"), []byte("cc"), 0o644)
	if err := copyTree(from, filepath.Join(dir, "plugins"), irregularRefused); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugins", "sub", "x.cc")); string(b) != "cc" {
		t.Errorf("copied %q", b)
	}
}

// A package's executable is read from its `bin`: the map's entry of
// the name, or the sole string; a `bin` naming neither refuses.
func TestBinScript(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"bin":{"protoc-gen-es":"bin/protoc-gen-es","other":"x"}}`), 0o644)
	manifest, err := readPackage(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := binScript(manifest, dir, "protoc-gen-es"); err != nil || got != filepath.Join(dir, "bin", "protoc-gen-es") {
		t.Errorf("map: %q %v", got, err)
	}
	if _, err := binScript(manifest, dir, "missing"); err == nil {
		t.Error("a name the map lacks resolved")
	}
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"bin":"cli.js","type":"module"}`), 0o644)
	manifest, _ = readPackage(dir)
	if got, err := binScript(manifest, dir, "whatever"); err != nil || got != filepath.Join(dir, "cli.js") || manifest.Type != "module" {
		t.Errorf("string: %q %v %q", got, err, manifest.Type)
	}
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"x"}`), 0o644)
	manifest, _ = readPackage(dir)
	if _, err := binScript(manifest, dir, "x"); err == nil {
		t.Error("no bin resolved")
	}
	os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{`), 0o644)
	if _, err := readPackage(dir); err == nil {
		t.Error("a broken package.json read")
	}
}

// Build refuses a platform the plugin does not serve, and a native
// kind refuses a platform other than the host's, before anything
// is fetched or run.
func TestBuildRefusals(t *testing.T) {
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := Build(context.Background(), c, "protocolbuffers/js", "v4.0.3", []string{"windows/arm64"}, out); err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Errorf("unserved platform: %v", err)
	}
	other := "linux/arm64"
	if Host() == other {
		other = "linux/amd64"
	}
	if err := Build(context.Background(), c, "grpc/web", "v2.1.1", []string{other}, out); err == nil || !strings.Contains(err.Error(), "builds on the platform itself") {
		t.Errorf("native kind off-host: %v", err)
	}
	if err := Build(context.Background(), c, "connectrpc/rust", "v0.9.0", []string{other}, out); err == nil || !strings.Contains(err.Error(), "builds on the platform itself") {
		t.Errorf("rust kind off-host: %v", err)
	}
	if err := Build(context.Background(), c, "apple/swift", "v1.38.1", []string{other}, out); err == nil || !strings.Contains(err.Error(), "builds on the platform itself") {
		t.Errorf("swift kind off-host: %v", err)
	}
	if err := Build(context.Background(), c, "protocolbuffers/dart", "v25.1.0", []string{other}, out); err == nil || !strings.Contains(err.Error(), "builds on the platform itself") {
		t.Errorf("dart kind off-host: %v", err)
	}
	if err := Build(context.Background(), c, "nobody/none", "v1.0.0", []string{"linux/amd64"}, out); err == nil {
		t.Error("an unknown plugin built")
	}
	for _, badVer := range []string{"", "1.0.0", "v1.0.0-rc1", "../bad"} {
		if err := Build(context.Background(), c, "protocolbuffers/go", badVer, []string{"linux/amd64"}, out); err == nil || !strings.Contains(err.Error(), "is no vMAJOR") {
			t.Errorf("bad version %q: %v", badVer, err)
		}
	}
	if err := Build(context.Background(), c, "protocolbuffers/go", "v1.36.12", nil, out); err == nil || !strings.Contains(err.Error(), "no platforms") {
		t.Errorf("empty platforms: %v", err)
	}
	if err := Build(context.Background(), c, "protocolbuffers/go", "v1.36.12", []string{"linux/amd64", "linux/amd64"}, out); err == nil || !strings.Contains(err.Error(), "listed more than once") {
		t.Errorf("duplicate platform: %v", err)
	}
	if err := Build(context.Background(), c, "protocolbuffers/js", "v4.0.3", []string{"linux/amd64", "windows/arm64"}, out); err == nil || !strings.Contains(err.Error(), "does not serve") {
		t.Errorf("mixed valid + unserved platform: %v", err)
	}
	badKind := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{
		"a/unknown": {Kind: catalog.Kind("bogus"), Entrypoint: "e", Platforms: []string{"linux/amd64"}},
	}}
	if err := Build(context.Background(), badKind, "a/unknown", "v1.0.0", []string{"linux/amd64"}, out); err == nil || !strings.Contains(err.Error(), "unknown kind") {
		t.Errorf("unknown kind: %v", err)
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("a refusal wrote %v", entries)
	}
}

// The go kind cross-compiles the six platforms from one host
// (network: the module proxy). Runs where PBPLUGINS_LIVE is set.
func TestGoKindLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := Build(context.Background(), c, "protocolbuffers/go", "v1.36.12", []string{"linux/amd64", "windows/arm64"}, out); err != nil {
		t.Fatal(err)
	}
	for _, pl := range []string{"linux/amd64", "windows/arm64"} {
		if fi, err := os.Stat(filepath.Join(TreeDir(out, pl), "protoc-gen-go")); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v", pl, err)
		}
	}
}

// The go kind builds from a repository tag the module proxy does not
// list: an unprefixed tag, and a nested module at the root tag's
// commit with `{major}` in its path (network: GitHub and the module
// proxy). Runs where PBPLUGINS_LIVE is set.
func TestGoKindFromATagLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	for name, version := range map[string]string{"community/chrusty-jsonschema": "v1.4.1", "community/roadrunner-server-php-grpc": "v5.3.0"} {
		out := t.TempDir()
		if err := Build(context.Background(), c, name, version, []string{Host()}, out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), c.Plugins[name].Entrypoint)); err != nil || fi.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The release kind reads beyond GitHub releases: grpc/java's
// executable from Maven Central, its sha256 verified, grpc/node's
// from grpc's binary host,
// every platform each serves built from this host (network). Runs
// where PBPLUGINS_LIVE is set.
func TestReleaseSourcesLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	for name, version := range map[string]string{"grpc/java": "v1.84.0", "grpc/node": "v1.13.1"} {
		out := t.TempDir()
		platforms := c.Plugins[name].PlatformsOf()
		if err := Build(context.Background(), c, name, version, platforms, out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, pl := range platforms {
			if fi, err := os.Stat(filepath.Join(TreeDir(out, pl), c.Plugins[name].Entrypoint)); err != nil || fi.Size() == 0 {
				t.Errorf("%s %s: %v", name, pl, err)
			}
		}
	}
}

// cargo installs the crate at the version's number, locked, into
// the root.
func TestCargoInstallArgs(t *testing.T) {
	if got := strings.Join(cargoInstallArgs("connectrpc-codegen", "v0.9.0", "/r", ""), " "); got != "install connectrpc-codegen --version 0.9.0 --locked --root /r" {
		t.Errorf("cargo args: %s", got)
	}
	if got := strings.Join(cargoInstallArgs("c", "v1.0.0", "/r", "x86_64-unknown-linux-musl"), " "); got != "install c --version 1.0.0 --locked --root /r --target x86_64-unknown-linux-musl" {
		t.Errorf("cargo args with a target: %s", got)
	}
	// linux builds for the musl target, static; the others for the
	// runner's own; the rust kind alone adds a target.
	for pl, want := range map[string]string{"linux/amd64": "x86_64-unknown-linux-musl", "linux/arm64": "aarch64-unknown-linux-musl", "darwin/arm64": "", "windows/amd64": ""} {
		if got := RustTarget(pl); got != want {
			t.Errorf("target of %s: %q, want %q", pl, got, want)
		}
		if got := Target(catalog.KindRust, pl); got != want {
			t.Errorf("the rust kind's target of %s: %q, want %q", pl, got, want)
		}
		if got := Target(catalog.KindSwift, pl); got != SwiftTarget(pl) {
			t.Errorf("the swift kind's target of %s: %q, want %q", pl, got, SwiftTarget(pl))
		}
		for _, k := range []catalog.Kind{catalog.KindGo, catalog.KindBazel, catalog.KindNode, catalog.KindRelease} {
			if got := Target(k, pl); got != "" {
				t.Errorf("a target for the %s kind on %s: %q", k, pl, got)
			}
		}
	}
}

// A crate whose archive publishes no Cargo.lock is refused before
// cargo runs; one with it passes.
func TestCrateLocked(t *testing.T) {
	// As crates.io does: the crate's entry answers any spelling of
	// its name with the canonical one; the archive is served under
	// the canonical spelling alone.
	files := map[string][]byte{
		"/api/v1/crates/lock-ed/1.0.0/download":  tarGz(t, map[string]string{"lock-ed-1.0.0/Cargo.toml": "[package]", "lock-ed-1.0.0/Cargo.lock": "# lock"}, nil),
		"/api/v1/crates/unlocked/1.0.0/download": tarGz(t, map[string]string{"unlocked-1.0.0/Cargo.toml": "[package]"}, nil),
	}
	canonical := map[string]string{"lock-ed": "lock-ed", "Lock-ed": "lock-ed", "lock_ed": "lock-ed", "unlocked": "unlocked"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
			http.Error(w, "name yourself", http.StatusForbidden)
			return
		}
		if name, ok := canonical[strings.TrimPrefix(r.URL.Path, "/api/v1/crates/")]; ok {
			fmt.Fprintf(w, `{"crate":{"name":%q}}`, name)
			return
		}
		if b, ok := files[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	saved := endpoints.Crates
	endpoints.Crates = srv.URL
	defer func() { endpoints.Crates = saved }()
	if err := crateLocked(context.Background(), "lock-ed", "v1.0.0"); err != nil {
		t.Errorf("a locked crate: %v", err)
	}
	// Another spelling of the name: the registry's entry gives the
	// canonical one, under which the archive is read.
	for _, spelling := range []string{"Lock-ed", "lock_ed"} {
		if err := crateLocked(context.Background(), spelling, "v1.0.0"); err != nil {
			t.Errorf("a locked crate spelled %s: %v", spelling, err)
		}
	}
	if err := crateLocked(context.Background(), "unlocked", "v1.0.0"); err == nil || !strings.Contains(err.Error(), "publishes no Cargo.lock") {
		t.Errorf("an unlocked crate: %v", err)
	}
	if err := crateLocked(context.Background(), "missing", "v1.0.0"); err == nil {
		t.Error("a missing crate passed")
	}
}

// A rust build refuses an unlocked crate before cargo runs: with no
// cargo on the path, the refusal is the lock check's, not cargo's.
func TestBuildRustRefusesUnlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/crates/u":
			fmt.Fprint(w, `{"crate":{"name":"u"}}`)
		case "/api/v1/crates/u/1.0.0/download":
			w.Write(tarGz(t, map[string]string{"u-1.0.0/Cargo.toml": "[package]"}, nil))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	saved := endpoints.Crates
	endpoints.Crates = srv.URL
	defer func() { endpoints.Crates = saved }()
	t.Setenv("PATH", t.TempDir())
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindRust, Crate: "u", Entrypoint: "e", Platforms: []string{Host()}}}}
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "publishes no Cargo.lock") {
		t.Errorf("an unlocked crate: %v", err)
	}
}

// A linux tree of the rust kind is static: an ELF naming an
// interpreter is refused, one naming none passes.
func TestCheckStatic(t *testing.T) {
	dir := t.TempDir()
	static, dynamic := filepath.Join(dir, "s"), filepath.Join(dir, "d")
	os.WriteFile(static, elfOf(elf.EM_X86_64), 0o755)
	os.WriteFile(dynamic, elfWithInterp(elf.EM_X86_64), 0o755)
	if err := checkStatic(static); err != nil {
		t.Errorf("a static executable: %v", err)
	}
	if err := checkStatic(dynamic); err == nil || !strings.Contains(err.Error(), "dynamically linked") {
		t.Errorf("a dynamic executable: %v", err)
	}
	if err := checkStatic(filepath.Join(dir, "none")); err == nil {
		t.Error("a missing file passed")
	}
}

// A rust build on linux refuses a dynamically linked executable
// cargo produced, laying nothing down; elsewhere no target is
// named and the check does not apply.
func TestBuildRustRefusesDynamic(t *testing.T) {
	if RustTarget(Host()) == "" {
		t.Skip("no target on this host")
	}
	if runtime.GOOS == "windows" {
		t.Skip("cargo is a shell script here")
	}
	srv := lockedCrate(t)
	defer srv.Close()
	bin := t.TempDir()
	dynamic := filepath.Join(bin, "dynamic")
	os.WriteFile(dynamic, elfWithInterp(map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]), 0o755)
	script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --root ]; then root=$2; fi; shift; done\nmkdir -p \"$root/bin\" && cp " + dynamic + " \"$root/bin/e\"\n"
	if err := os.WriteFile(filepath.Join(bin, "cargo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindRust, Crate: "u", Entrypoint: "e", Platforms: []string{Host()}}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, out); err == nil || !strings.Contains(err.Error(), "dynamically linked") {
		t.Errorf("a dynamic executable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(TreeDir(out, Host()), "e")); err == nil {
		t.Error("the dynamic executable was laid down")
	}
}

// lockedCrate serves the crate u at v1.0.0 with a lockfile, as the
// registry would.
func lockedCrate(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/crates/u":
			fmt.Fprint(w, `{"crate":{"name":"u"}}`)
		case "/api/v1/crates/u/1.0.0/download":
			w.Write(tarGz(t, map[string]string{"u-1.0.0/Cargo.toml": "[package]", "u-1.0.0/Cargo.lock": "# lock"}, nil))
		default:
			http.NotFound(w, r)
		}
	}))
	saved := endpoints.Crates
	endpoints.Crates = srv.URL
	t.Cleanup(func() { endpoints.Crates = saved })
	return srv
}

// A rust build hands cargo the host platform's target: the musl one
// on linux, where the executable is to be static, none elsewhere;
// cargo here a script recording its arguments and laying the
// executable down where the build reads it.
func TestBuildRustTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cargo is a shell script here")
	}
	srv := lockedCrate(t)
	defer srv.Close()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	// The root follows --root; the executable, the fake plugin so
	// the probe is answered, lands under its bin.
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --root ]; then root=$2; fi; shift; done\nmkdir -p \"$root/bin\" && cp " + exe + " \"$root/bin/e\"\n"
	if err := os.WriteFile(filepath.Join(bin, "cargo"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindRust, Crate: "u", Entrypoint: "e", Platforms: []string{Host()}}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, out); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "install u --version 1.0.0 --locked --root "
	if !strings.HasPrefix(string(args), want) {
		t.Errorf("cargo's arguments: %q", args)
	}
	target := RustTarget(Host())
	if has := strings.Contains(string(args), " --target "); has != (target != "") || (target != "" && !strings.HasSuffix(strings.TrimSpace(string(args)), " --target "+target)) {
		t.Errorf("cargo's target on %s: %q, want %q", Host(), args, target)
	}
	if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), "e")); err != nil || fi.Size() == 0 {
		t.Errorf("the tree: %v", err)
	}
}

// swift builds the product in release configuration, for the static
// Linux SDK's target on linux with its symbols stripped, held to the
// package's lockfile where it commits one.
func TestSwiftBuildArgs(t *testing.T) {
	if got := strings.Join(swiftBuildArgs("protoc-gen-swift", "", false), " "); got != "build -c release --product protoc-gen-swift" {
		t.Errorf("swift args: %s", got)
	}
	if got := strings.Join(swiftBuildArgs("e", "x86_64-swift-linux-musl", true), " "); got != "build -c release --product e --swift-sdk x86_64-swift-linux-musl -Xlinker -s --force-resolved-versions" {
		t.Errorf("swift args with a target and a lockfile: %s", got)
	}
	for pl, want := range map[string]string{"linux/amd64": "x86_64-swift-linux-musl", "linux/arm64": "aarch64-swift-linux-musl", "darwin/arm64": "", "darwin/amd64": "", "windows/amd64": ""} {
		if got := SwiftTarget(pl); got != want {
			t.Errorf("target of %s: %q, want %q", pl, got, want)
		}
	}
}

// The static Linux SDK of a Swift release is the bundle swift.org
// lists for it, found by its tag, at the revision and checksum it
// publishes; a release swift.org does not list, or lists without
// the SDK, is refused.
func TestStaticSDK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/install/releases.json" || !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"name":"6.3","tag":"swift-6.3-RELEASE","platforms":[{"name":"Static SDK","platform":"static-sdk","version":"0.1.0","checksum":"63aa"}]},{"name":"6.3.3","tag":"swift-6.3.3-RELEASE","platforms":[{"name":"Ubuntu 24.04","platform":"Linux"}]},{"name":"6.4.0","tag":"swift-6.4.0-RELEASE","platforms":[{"name":"Ubuntu 24.04","platform":"Linux"},{"name":"Wasm SDK","platform":"wasm-sdk","version":"0.1.0","checksum":"f07b"},{"name":"Static SDK","platform":"static-sdk","version":"0.1.0","checksum":"47d2"}]}]`)
	}))
	defer srv.Close()
	saved := endpoints.SwiftOrg
	endpoints.SwiftOrg = srv.URL
	defer func() { endpoints.SwiftOrg = saved }()
	url, sum, err := StaticSDK(context.Background(), "6.4.0")
	if err != nil || sum != "47d2" || url != "https://download.swift.org/swift-6.4.0-release/static-sdk/swift-6.4.0-RELEASE/swift-6.4.0-RELEASE_static-linux-0.1.0.artifactbundle.tar.gz" {
		t.Errorf("the SDK: %s %s %v", url, sum, err)
	}
	// A release swift.org tagged without its zero patch is found
	// from the three-component pin all the same.
	url, sum, err = StaticSDK(context.Background(), "6.3.0")
	if err != nil || sum != "63aa" || url != "https://download.swift.org/swift-6.3-release/static-sdk/swift-6.3-RELEASE/swift-6.3-RELEASE_static-linux-0.1.0.artifactbundle.tar.gz" {
		t.Errorf("the SDK of a release tagged without a patch: %s %s %v", url, sum, err)
	}
	if _, _, err := StaticSDK(context.Background(), "6.3.1"); err == nil || !strings.Contains(err.Error(), "no such release") {
		t.Errorf("a patch release swift.org does not list: %v", err)
	}
	// The pinned SDK is swift.org's where the checksums agree, refused
	// where they do not.
	if url, err := PinnedStaticSDK(context.Background(), "6.4.0", "47d2"); err != nil || !strings.HasSuffix(url, "swift-6.4.0-RELEASE_static-linux-0.1.0.artifactbundle.tar.gz") {
		t.Errorf("the pinned SDK: %s %v", url, err)
	}
	if _, err := PinnedStaticSDK(context.Background(), "6.4.0", "0000"); err == nil || !strings.Contains(err.Error(), "the catalog pins 0000") {
		t.Errorf("a pin swift.org disagrees with: %v", err)
	}
	if _, _, err := StaticSDK(context.Background(), "6.3.3"); err == nil || !strings.Contains(err.Error(), "no static Linux SDK") {
		t.Errorf("a release without the SDK: %v", err)
	}
	if _, _, err := StaticSDK(context.Background(), "6.9.0"); err == nil || !strings.Contains(err.Error(), "no such release") {
		t.Errorf("a release swift.org does not list: %v", err)
	}
}

// A swift build fetches the repository's archive at the tag, hands
// swift the product, the host platform's target (the static Linux
// SDK's on linux, none elsewhere) and the lockfile flag where the
// package commits one, reads the executable where swift says it
// lies and lays it down; swift here a script recording its
// arguments and laying the fake plugin down there.
func TestBuildSwiftTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("swift is a shell script here")
	}
	archives := map[string][]byte{
		"/o/r/archive/refs/tags/1.0.0.tar.gz": tarGz(t, map[string]string{"r-1.0.0/Package.swift": "// swift-tools-version:6.0", "r-1.0.0/Package.resolved": "{}"}, nil),
		"/o/r/archive/refs/tags/2.0.0.tar.gz": tarGz(t, map[string]string{"r-2.0.0/Package.swift": "// swift-tools-version:6.0"}, nil),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := archives[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	saved := endpoints.GitHub
	endpoints.GitHub = srv.URL
	defer func() { endpoints.GitHub = saved }()
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	log := fakeSwift(t, exe)
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindSwift, Repository: "o/r", Tag: "{version}", Product: "e", Entrypoint: "e", Platforms: []string{Host()}}}}
	for version, locked := range map[string]bool{"v1.0.0": true, "v2.0.0": false} {
		os.Remove(log)
		out := t.TempDir()
		if err := Build(context.Background(), c, "a/b", version, []string{Host()}, out); err != nil {
			t.Fatalf("%s: %v", version, err)
		}
		args, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		// The build, then the same build asked where its products lie.
		build := strings.Join(swiftBuildArgs("e", SwiftTarget(Host()), locked), " ")
		if want := build + "\n" + build + " --show-bin-path\n"; string(args) != want {
			t.Errorf("%s: swift's calls %q, want %q", version, args, want)
		}
		if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), "e")); err != nil || fi.Size() == 0 {
			t.Errorf("%s: the tree: %v", version, err)
		}
	}
}

// A swift build on linux refuses a dynamically linked executable
// swift produced, laying nothing down.
func TestBuildSwiftRefusesDynamic(t *testing.T) {
	if SwiftTarget(Host()) == "" {
		t.Skip("no target on this host")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(tarGz(t, map[string]string{"r-1.0.0/Package.swift": "// swift-tools-version:6.0"}, nil))
	}))
	defer srv.Close()
	saved := endpoints.GitHub
	endpoints.GitHub = srv.URL
	defer func() { endpoints.GitHub = saved }()
	dynamic := filepath.Join(t.TempDir(), "dynamic")
	os.WriteFile(dynamic, elfWithInterp(map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[runtime.GOARCH]), 0o755)
	fakeSwift(t, dynamic)
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindSwift, Repository: "o/r", Tag: "{version}", Product: "e", Entrypoint: "e", Platforms: []string{Host()}}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, out); err == nil || !strings.Contains(err.Error(), "dynamically linked") {
		t.Errorf("a dynamic executable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(TreeDir(out, Host()), "e")); err == nil {
		t.Error("the dynamic executable was laid down")
	}
}

// fakeSwift puts a swift on the PATH that records every call and,
// asked where the products lie, answers with the release directory,
// where a build lays exe down under the product's name; the log's
// path is returned.
func fakeSwift(t *testing.T, exe string) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\ncase \"$*\" in *--show-bin-path*) echo \"$PWD/.build/release\"; exit 0;; esac\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --product ]; then prod=$2; fi; shift; done\nmkdir -p .build/release && cp " + exe + " \".build/release/$prod\"\n"
	if err := os.WriteFile(filepath.Join(bin, "swift"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// A darwin tree binds to the system's libraries alone: a Mach-O
// loading a library through a search path or from a toolchain is
// refused, thin or any architecture of a universal one; one loading
// the system's passes.
func TestCheckPortable(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	system := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "/usr/lib/swift/libswiftCore.dylib")
	rpath := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "@rpath/libswiftCompatibilitySpan.dylib")
	toolchain := machoLoading(macho.CpuAmd64, "/Library/Developer/Toolchains/swift-6.4.0-RELEASE.xctoolchain/usr/lib/swift/macosx/libswift_Concurrency.dylib")
	weak := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "weak:@rpath/libswiftCompatibilitySpan.dylib")
	weakSystem := machoLoading(macho.CpuArm64, "weak:/usr/lib/swift/libswift_Concurrency.dylib")
	if err := checkPortable(write("system", system), ".", "."); err != nil {
		t.Errorf("the system's libraries: %v", err)
	}
	if err := checkPortable(write("rpath", rpath), ".", "."); err == nil || !strings.Contains(err.Error(), "@rpath/libswiftCompatibilitySpan.dylib") {
		t.Errorf("a search path: %v", err)
	}
	if err := checkPortable(write("toolchain", toolchain), ".", "."); err == nil || !strings.Contains(err.Error(), "/Library/Developer/Toolchains") {
		t.Errorf("a toolchain's library: %v", err)
	}
	// A weak binding counts as a binding: a toolchain's compatibility
	// library is bound so.
	if err := checkPortable(write("weak", weak), ".", "."); err == nil || !strings.Contains(err.Error(), "@rpath/libswiftCompatibilitySpan.dylib") {
		t.Errorf("a weak search-path binding: %v", err)
	}
	if err := checkPortable(write("weak-system", weakSystem), ".", "."); err != nil {
		t.Errorf("a weak binding to the system: %v", err)
	}
	// A bundled runtime's launcher binds its own libraries relative
	// to the image: an @rpath binding with an @executable_path run
	// path, or a binding through @loader_path, is admitted; an
	// @rpath binding whose run paths are absolute and foreign, or a
	// foreign absolute run path itself, is refused.
	bundled := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "rpath:@executable_path/../lib", "@rpath/libjli.dylib")
	if err := checkPortable(write("bundled", bundled), "jre/bin", "jre/bin"); err != nil {
		t.Errorf("a runtime bound relative to the image: %v", err)
	}
	loader := machoLoading(macho.CpuArm64, "@loader_path/libjvm.dylib")
	if err := checkPortable(write("loader", loader), ".", "."); err != nil {
		t.Errorf("a loader-relative binding: %v", err)
	}
	// A run path that is the loader's own directory, as the swift
	// toolchain's programs search theirs, names nothing under it.
	bare := machoLoading(macho.CpuArm64, "rpath:@loader_path", "@rpath/libswiftCore.dylib")
	if err := checkPortable(write("bare", bare), ".", "."); err != nil {
		t.Errorf("the loader's own directory as a run path: %v", err)
	}
	impostor := machoLoading(macho.CpuArm64, "rpath:@loader_pathological", "@rpath/libx.dylib")
	if err := checkPortable(write("impostor", impostor), ".", "."); err == nil || !strings.Contains(err.Error(), "searches @loader_pathological") {
		t.Errorf("a run path spelled like the anchor: %v", err)
	}
	// A path under the anchor stays within the tree: a launcher under
	// jre/bin reaches jre/lib (the bundled case), the entrypoint at
	// the root reaches nothing above it, where the runner's own files
	// would resolve.
	if err := checkPortable(write("bundled-root", bundled), ".", "."); err == nil || !strings.Contains(err.Error(), "searches @executable_path/../lib") {
		t.Errorf("a run path above the tree's root: %v", err)
	}
	parent := machoLoading(macho.CpuArm64, "rpath:@executable_path/..", "@rpath/libx.dylib")
	if err := checkPortable(write("parent", parent), ".", "."); err == nil || !strings.Contains(err.Error(), "searches @executable_path/..") {
		t.Errorf("the root's parent as a run path: %v", err)
	}
	climbing := machoLoading(macho.CpuArm64, "rpath:@loader_path/../../../opt/homebrew/lib", "@rpath/libfoo.dylib")
	if err := checkPortable(write("climbing", climbing), "jre/bin", "jre/bin"); err == nil || !strings.Contains(err.Error(), "searches @loader_path/../../../opt/homebrew/lib") {
		t.Errorf("a run path climbing out of the tree: %v", err)
	}
	escapingBinding := machoLoading(macho.CpuArm64, "@loader_path/../libx.dylib")
	if err := checkPortable(write("escaping-binding", escapingBinding), ".", "."); err == nil || !strings.Contains(err.Error(), "loads @loader_path/../libx.dylib") {
		t.Errorf("a binding climbing out of the tree: %v", err)
	}
	// A library's @executable_path is the launcher's directory, its
	// @loader_path its own: a runtime's libjvm under jre/lib/server
	// reaches jre/lib either way, and nothing above the root.
	dylib := machoLoading(macho.CpuArm64, "@executable_path/../lib/libjli.dylib", "@loader_path/../libjli.dylib")
	binary.LittleEndian.PutUint32(dylib[12:], uint32(macho.TypeDylib))
	if err := checkPortable(write("dylib", dylib), "jre/lib/server", "jre/bin"); err != nil {
		t.Errorf("a library bound beside the launcher's directory: %v", err)
	}
	if err := checkPortable(write("dylib-shallow", dylib), "jre/lib/server", "."); err == nil || !strings.Contains(err.Error(), "loads @executable_path/../lib/libjli.dylib") {
		t.Errorf("a library bound above the launcher's root: %v", err)
	}
	if err := checkPortable(write("dylib-root", dylib), ".", "jre/bin"); err == nil || !strings.Contains(err.Error(), "loads @loader_path/../libjli.dylib") {
		t.Errorf("a library at the root bound above it: %v", err)
	}
	foreignRpath := machoLoading(macho.CpuArm64, "rpath:/Library/Developer/Toolchains/x/usr/lib", "@rpath/libswift_Concurrency.dylib")
	if err := checkPortable(write("foreign-rpath", foreignRpath), ".", "."); err == nil || !strings.Contains(err.Error(), "searches /Library/Developer/Toolchains") {
		t.Errorf("a foreign run path: %v", err)
	}
	// A run path binds nothing by itself: a toolchain's, or one
	// climbing past the root, is inert in an executable bound to the
	// system alone (the swift and dart toolchains record such), and
	// refuses an @rpath binding beside an image-relative run path,
	// which dyld would search after it.
	inert := machoLoading(macho.CpuArm64, "rpath:/Users/x/Library/Developer/Toolchains/swift.xctoolchain/usr/lib/swift-6.2/macosx", "rpath:@loader_path/../../..", "/usr/lib/libSystem.B.dylib", "/usr/lib/swift/libswiftCore.dylib")
	if err := checkPortable(write("inert", inert), ".", "."); err != nil {
		t.Errorf("run paths elsewhere with no binding through them: %v", err)
	}
	ordered := machoLoading(macho.CpuArm64, "rpath:@loader_path", "rpath:/Users/x/Library/Developer/Toolchains/swift.xctoolchain/usr/lib", "@rpath/libswiftCore.dylib")
	if err := checkPortable(write("ordered", ordered), ".", "."); err == nil || !strings.Contains(err.Error(), "loads @rpath/libswiftCore.dylib, searches /Users/x/Library/Developer/Toolchains") {
		t.Errorf("an @rpath binding beside a run path elsewhere: %v", err)
	}
	// The system's run path beside an image-relative one is searched
	// after the image: admitted, as the system's libraries are.
	imageThenSystem := machoLoading(macho.CpuArm64, "rpath:@loader_path", "rpath:/usr/lib/swift", "@rpath/libswift_Concurrency.dylib")
	if err := checkPortable(write("image-then-system", imageThenSystem), ".", "."); err != nil {
		t.Errorf("the system's run path beside the image's: %v", err)
	}
	systemRpath := machoLoading(macho.CpuArm64, "rpath:/usr/lib/swift", "@rpath/libswift_Concurrency.dylib")
	if err := checkPortable(write("system-rpath", systemRpath), ".", "."); err == nil || !strings.Contains(err.Error(), "@rpath/libswift_Concurrency.dylib") {
		t.Errorf("an @rpath binding with the system's run path alone: %v", err)
	}
	// The substrate is the system's libraries and frameworks, not
	// everything under /System; a loader environment is refused.
	volumes := machoLoading(macho.CpuArm64, "rpath:/System/Volumes/Data/x", "@rpath/libx.dylib")
	if err := checkPortable(write("volumes", volumes), ".", "."); err == nil || !strings.Contains(err.Error(), "searches /System/Volumes/Data/x") {
		t.Errorf("a run path under /System outside the substrate: %v", err)
	}
	env := machoOf(macho.CpuArm64)
	env = append(env, 0x27, 0, 0, 0, 24, 0, 0, 0, 12, 0, 0, 0, 'D', 'Y', 'L', 'D', '_', 'X', '=', '1', 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(env[16:], 1)
	binary.LittleEndian.PutUint32(env[20:], 24)
	if err := checkPortable(write("env", env), ".", "."); err == nil || !strings.Contains(err.Error(), "sets a loader environment") {
		t.Errorf("a loader environment: %v", err)
	}
	// A binding whose name cannot be read is refused, not passed over.
	malformed := machoLoading(macho.CpuArm64, "weak:/usr/lib/libSystem.B.dylib")
	binary.LittleEndian.PutUint32(malformed[32+8:], 0xffff) // the name's offset, outside the command
	if err := checkPortable(write("malformed", malformed), ".", "."); err == nil || !strings.Contains(err.Error(), "no readable library") {
		t.Errorf("a malformed binding: %v", err)
	}
	// A command too short for a binding's fixed words is refused too.
	short := machoOf(macho.CpuArm64)
	short = append(short, 0x18, 0, 0, 0x80, 8, 0, 0, 0) // LC_LOAD_WEAK_DYLIB, 8 bytes long
	binary.LittleEndian.PutUint32(short[16:], 1)
	binary.LittleEndian.PutUint32(short[20:], 8)
	if err := checkPortable(write("short", short), ".", "."); err == nil || !strings.Contains(err.Error(), "no readable library") {
		t.Errorf("a binding too short for its words: %v", err)
	}
	inHeader := machoLoading(macho.CpuArm64, "weak:/usr/lib/libSystem.B.dylib")
	binary.LittleEndian.PutUint32(inHeader[32+8:], 8) // the name's offset, inside the fixed words
	if err := checkPortable(write("in-header", inHeader), ".", "."); err == nil || !strings.Contains(err.Error(), "no readable library") {
		t.Errorf("a binding named inside the command's fixed words: %v", err)
	}
	if err := checkPortable(write("fat", fatOfBodies(system, toolchain)), ".", "."); err == nil || !strings.Contains(err.Error(), "/Library/Developer/Toolchains") {
		t.Errorf("a universal executable with one architecture bound to a toolchain: %v", err)
	}
	if err := checkPortable(write("none", []byte("x")), ".", "."); err == nil {
		t.Error("no Mach-O passed")
	}
}

// An executable is laid down as a platform's entrypoint once held to
// load elsewhere than the runner: a linux one static where its kind
// takes no base, a darwin one bound to the system's libraries, a
// windows one as it is; a refused one is not laid down.
// A runtime's darwin tree is held in whole: its libraries as its
// launcher, a library's @executable_path the launcher's directory;
// what is no Mach-O passes; a linux runtime is not held.
func TestHoldRuntime(t *testing.T) {
	lay := func(files map[string][]byte) string {
		tree := t.TempDir()
		for name, b := range files {
			p := filepath.Join(tree, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, b, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return tree
	}
	launcher := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "rpath:@executable_path/../lib", "@rpath/libjli.dylib")
	jli := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "@loader_path/server/libjvm.dylib")
	binary.LittleEndian.PutUint32(jli[12:], uint32(macho.TypeDylib))
	foreign := machoLoading(macho.CpuArm64, "rpath:/Library/Java/JavaVirtualMachines/lib", "@rpath/libjsig.dylib")
	binary.LittleEndian.PutUint32(foreign[12:], uint32(macho.TypeDylib))
	classFile := []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 65, 0, 0, 0, 0}
	sound := map[string][]byte{"jre/bin/java": launcher, "jre/lib/libjli.dylib": jli, "jre/lib/modules": []byte("jimage"), "jre/lib/A.class": classFile, "e.jar": []byte("PK")}
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err != nil {
		t.Errorf("a runtime bound within its tree: %v", err)
	}
	sound["jre/lib/server/libjvm.dylib"] = foreign
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "a/b darwin/arm64: jre/lib/server/libjvm.dylib: loads @rpath/libjsig.dylib, searches /Library/Java") {
		t.Errorf("a library bound to a foreign run path: %v", err)
	}
	if err := holdRuntime("a/b", "linux/arm64", lay(sound), "jre/bin"); err != nil {
		t.Errorf("a linux runtime: %v", err)
	}
	// A launcher's run path elsewhere is live where a library of the
	// tree binds through @rpath, dyld searching the chain's run paths
	// after the library's own; inert where none does.
	delete(sound, "jre/lib/server/libjvm.dylib")
	sound["jre/bin/java"] = machoLoading(macho.CpuArm64, "rpath:/Library/Java/JavaVirtualMachines/lib", "/usr/lib/libSystem.B.dylib", "@executable_path/../lib/libjli.dylib")
	chained := machoLoading(macho.CpuArm64, "rpath:@loader_path", "@rpath/libjsig.dylib")
	binary.LittleEndian.PutUint32(chained[12:], uint32(macho.TypeDylib))
	sound["jre/lib/libjli.dylib"] = chained
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/bin/java: searches /Library/Java/JavaVirtualMachines/lib, which the tree's libraries bind through") {
		t.Errorf("a launcher's run path elsewhere on a chain binding through @rpath: %v", err)
	}
	sound["jre/lib/libjli.dylib"] = jli
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err != nil {
		t.Errorf("a launcher's run path elsewhere on a chain binding nothing through @rpath: %v", err)
	}
	sound["jre/bin/java"] = launcher
	// A file bearing a Mach-O magic the reader cannot parse is
	// refused, not passed over; a universal file is told from a
	// class file by the word after the magic.
	sound["jre/lib/libtorn.dylib"] = append(machoOf(macho.CpuArm64)[:12], 0xff)
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/lib/libtorn.dylib: no Mach-O executable") {
		t.Errorf("a Mach-O the reader cannot parse: %v", err)
	}
	for _, magic := range [][]byte{{0xfe, 0xed, 0xfa, 0xce}, {0xfe, 0xed, 0xfa, 0xcf}, {0xce, 0xfa, 0xed, 0xfe}, {0xcf, 0xfa, 0xed, 0xfe}, {0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 2}} {
		sound["jre/lib/libtorn.dylib"] = append(magic, 0xff, 0xff, 0xff, 0xff, 0xff)
		if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/lib/libtorn.dylib: no Mach-O executable") {
			t.Errorf("a Mach-O magic %x before what the reader cannot parse: %v", magic, err)
		}
	}
	sound["jre/lib/libtorn.dylib"] = []byte{0xca, 0xfe, 0xba, 0xbe}
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/lib/libtorn.dylib: no Mach-O executable") {
		t.Errorf("a universal magic alone: %v", err)
	}
	// The word after the universal magic: 44 is an architecture
	// count, 45 the earliest class file's version.
	sound["jre/lib/libtorn.dylib"] = []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 44}
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/lib/libtorn.dylib: no Mach-O executable") {
		t.Errorf("a universal file of 44 architectures: %v", err)
	}
	sound["jre/lib/libtorn.dylib"] = []byte{0xca, 0xfe, 0xba, 0xbe, 0, 0, 0, 45}
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err != nil {
		t.Errorf("the earliest class file: %v", err)
	}
	delete(sound, "jre/lib/libtorn.dylib")
	foreignAmd := machoLoading(macho.CpuAmd64, "rpath:/Library/Java/JavaVirtualMachines/lib", "@rpath/libjsig.dylib")
	binary.LittleEndian.PutUint32(foreignAmd[12:], uint32(macho.TypeDylib))
	sound["jre/lib/libfat.dylib"] = fatOfBodies(jli, foreignAmd)
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "jre/lib/libfat.dylib: loads @rpath/libjsig.dylib, searches /Library/Java") {
		t.Errorf("a universal library with one architecture foreign: %v", err)
	}
	delete(sound, "jre/lib/libfat.dylib")
	sound["jre/lib/short"] = []byte{0xcf, 0xfa, 0xed}
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err != nil {
		t.Errorf("a file shorter than a magic: %v", err)
	}
	// An executable's @executable_path is its own directory, wherever
	// the launcher lies: one at the root reaches nothing above it.
	sound["t"] = machoLoading(macho.CpuArm64, "rpath:@executable_path/../x", "@rpath/libx.dylib")
	if err := holdRuntime("a/b", "darwin/arm64", lay(sound), "jre/bin"); err == nil || !strings.Contains(err.Error(), "t: loads @rpath/libx.dylib, searches @executable_path/../x") {
		t.Errorf("an executable at the root climbing above it: %v", err)
	}
}

func TestLayDown(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		name     string
		kind     catalog.Kind
		platform string
		built    []byte
		want     string
	}{
		{"static elf", catalog.KindSwift, "linux/arm64", elfOf(elf.EM_AARCH64), ""},
		{"dynamic elf", catalog.KindRust, "linux/amd64", elfWithInterp(elf.EM_X86_64), "dynamically linked"},
		{"dynamic elf of a kind over the base", catalog.KindBazel, "linux/amd64", elfWithInterp(elf.EM_X86_64), ""},
		{"system macho", catalog.KindSwift, "darwin/arm64", machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib"), ""},
		{"rpath macho", catalog.KindBazel, "darwin/amd64", machoLoading(macho.CpuAmd64, "@rpath/libswift_Concurrency.dylib"), "@rpath/libswift_Concurrency.dylib"},
		// An entrypoint lies at the tree's root: a run path above its
		// own directory leaves the tree.
		{"climbing macho", catalog.KindSwift, "darwin/arm64", machoLoading(macho.CpuArm64, "rpath:@executable_path/../lib", "@rpath/libjli.dylib"), "searches @executable_path/../lib"},
		{"windows as it is", catalog.KindRust, "windows/amd64", []byte("MZ"), ""},
	} {
		dst := filepath.Join(dir, tc.name, "e")
		err := layDown(tc.kind, "a/b", tc.platform, write(tc.name+".built", tc.built), dst)
		_, laid := os.Stat(dst)
		switch {
		case tc.want == "" && (err != nil || laid != nil):
			t.Errorf("%s: %v, laid down: %v", tc.name, err, laid == nil)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "a/b "+tc.platform) || laid == nil):
			t.Errorf("%s: %v, laid down: %v", tc.name, err, laid == nil)
		}
	}
}

// The probe's request carries its one file in both lists protoc
// fills, named to generate, with the recipe's parameter where one
// is given.
func TestProbeRequest(t *testing.T) {
	for _, parameter := range []string{"", "extern_path=.=crate::proto"} {
		b, err := probeRequest(parameter)
		if err != nil {
			t.Fatal(err)
		}
		var req pluginpb.CodeGeneratorRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			t.Fatal(err)
		}
		if len(req.FileToGenerate) != 1 || len(req.ProtoFile) != 1 || len(req.SourceFileDescriptors) != 1 || req.ProtoFile[0].GetName() != req.FileToGenerate[0] || req.SourceFileDescriptors[0].GetName() != req.FileToGenerate[0] || req.GetParameter() != parameter {
			t.Errorf("the request with parameter %q: %v", parameter, &req)
		}
		if len(req.SourceFileDescriptors[0].Service) != 1 || len(req.SourceFileDescriptors[0].MessageType) != 2 {
			t.Errorf("the file's shapes: %v", req.SourceFileDescriptors[0])
		}
	}
}

// dart compiles the script to a standalone executable at the path
// given.
func TestDartCompileArgs(t *testing.T) {
	if got := strings.Join(dartCompileArgs("bin/m.dart", "/o/e"), " "); got != "compile exe bin/m.dart -o /o/e" {
		t.Errorf("dart args: %s", got)
	}
}

// A dart build fetches the repository's archive at the tag, resolves
// the package in its directory, compiles the script to the
// entrypoint's name and lays it down; dart here a script recording
// its calls and laying the fake plugin down at the output path.
func TestBuildDart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("dart is a shell script here")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/r/archive/refs/tags/p-v1.0.0.tar.gz" {
			http.NotFound(w, r)
			return
		}
		w.Write(tarGz(t, map[string]string{"r-p-v1.0.0/pubspec.yaml": "name: w", "r-p-v1.0.0/packages/p/pubspec.yaml": "name: p", "r-p-v1.0.0/packages/p/bin/m.dart": "void main() {}"}, nil))
	}))
	defer srv.Close()
	saved := endpoints.GitHub
	endpoints.GitHub = srv.URL
	defer func() { endpoints.GitHub = saved }()
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	// Every call is recorded with the directory it runs in; a
	// compile lays the fake plugin down at -o.
	script := "#!/bin/sh\nprintf '%s: %s\\n' \"$(basename \"$(dirname \"$PWD\")\")/$(basename \"$PWD\")\" \"$*\" >> " + log + "\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -o ]; then cp " + exe + " \"$2\"; fi; shift; done\n"
	if err := os.WriteFile(filepath.Join(bin, "dart"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindDart, Repository: "o/r", Tag: "p-v{version}", Dir: "packages/p", Main: "bin/m.dart", Entrypoint: "e", Platforms: []string{Host()}}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, out); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 2 || lines[0] != "packages/p: pub get" || !strings.HasPrefix(lines[1], "packages/p: compile exe bin/m.dart -o ") || !strings.HasSuffix(lines[1], string(filepath.Separator)+"e") {
		t.Errorf("dart's calls: %q", lines)
	}
	if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), "e")); err != nil || fi.Size() == 0 {
		t.Errorf("the tree: %v", err)
	}
}

// The swift and dart kinds build every plugin of theirs that serves
// this host, at the versions the catalog's files hold, bufbuild's
// swift ones from the moved repository (network: GitHub, the
// packages' dependencies; the kind's toolchain, swift with the
// static Linux SDK installed on linux): the versions the catalog
// holds for the host, no fewer than the kind's floor here — swift
// serves no windows, dart every platform — so a test building
// nothing is caught. Runs where PBPLUGINS_LIVE is set.
func TestTagKindsLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	floors := map[catalog.Kind]int{catalog.KindSwift: 7, catalog.KindDart: 2}
	if runtime.GOOS == "windows" {
		floors[catalog.KindSwift] = 0
	}
	for _, kind := range []catalog.Kind{catalog.KindSwift, catalog.KindDart} {
		served, built := 0, 0
		for _, name := range c.Names() {
			p := c.Plugins[name]
			if p.Kind != kind || !slices.Contains(p.PlatformsOf(), Host()) {
				continue
			}
			served += len(p.Versions)
			for _, version := range p.Versions {
				out := t.TempDir()
				if err := Build(context.Background(), c, name, version, []string{Host()}, out); err != nil {
					t.Errorf("%s %s: %v", name, version, err)
					continue
				}
				if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), p.Entrypoint)); err != nil || fi.Size() == 0 {
					t.Errorf("%s %s: the tree: %v", name, version, err)
				}
				built++
			}
		}
		if built != served || served < floors[kind] {
			t.Errorf("%s: %d of %d versions serving this host built, the floor here %d", kind, built, served, floors[kind])
		}
	}
}

// A jvm build fetches the JDK of the pinned release for each
// platform from Adoptium at the checksum it publishes, once per
// platform under the cache, links a runtime from its modules, lays
// the launcher down under its bare name, fetches the jar from Maven
// at its coordinates held to the sha1 Maven publishes, and probes
// the host's tree as the image runs it; jlink here a script laying
// the fake plugin down as the launcher.
func TestBuildJvm(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("jlink is a shell script here")
	}
	jdk := tarGz(t, map[string]string{"jdk-21.0.12.1+1/jmods/java.base.jmod": "jmod"}, nil)
	jdkZip := zipped(t, map[string]string{"jdk-21.0.12.1+1/jmods/java.base.jmod": "jmod"})
	jdkSum := sha256Of(jdk)
	jdkZipSum := sha256Of(jdkZip)
	jar := []byte("PK the jar")
	var mu sync.Mutex
	fetched := map[string]int{}
	count := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return fetched[path]
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched[r.URL.Path]++
		mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/v3/assets/release_name/eclipse/jdk-21.0.12.1+1"):
			if r.URL.Query().Get("architecture") == "" {
				fmt.Fprintf(w, `{"binaries":[{"package":{"link":"http://%s/x.tar.gz","checksum":"../escape"}}]}`, r.Host)
				return
			}
			if !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
				http.Error(w, "name yourself", http.StatusForbidden)
				return
			}
			q := r.URL.Query()
			if q.Get("os") == "windows" {
				fmt.Fprintf(w, `{"binaries":[{"package":{"link":"http://%s/jdk-%s-%s.zip","checksum":%q}}]}`, r.Host, q.Get("os"), q.Get("architecture"), jdkZipSum)
				return
			}
			if q.Get("os") == "mac" && q.Get("architecture") == "x64" {
				// A checksum the archive disagrees with.
				fmt.Fprintf(w, `{"binaries":[{"package":{"link":"http://%s/jdk-%s-%s.tar.gz","checksum":%q}}]}`, r.Host, q.Get("os"), q.Get("architecture"), strings.Repeat("0", 64))
				return
			}
			fmt.Fprintf(w, `{"binaries":[{"package":{"link":"http://%s/jdk-%s-%s.tar.gz","checksum":%q}}]}`, r.Host, q.Get("os"), q.Get("architecture"), jdkSum)
		case strings.HasSuffix(r.URL.Path, ".tar.gz"):
			w.Write(jdk)
		case strings.HasSuffix(r.URL.Path, ".zip"):
			w.Write(jdkZip)
		case r.URL.Path == "/g/h/a/1.0.0/a-1.0.0-c.jar":
			w.Write(jar)
		case r.URL.Path == "/g/h/a/1.0.0/a-1.0.0-c.jar.sha1":
			fmt.Fprint(w, sha1Of(jar))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, ep := range []*string{&endpoints.Adoptium, &endpoints.Maven} {
		saved := *ep
		*ep = srv.URL
		defer func() { *ep = saved }()
	}
	savedCache := toolCache
	toolCache = t.TempDir()
	defer func() { toolCache = savedCache }()
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	// jlink records its arguments and lays the launcher and the
	// spawner down under the output: the fake plugin for the host,
	// a darwin launcher fixture for a darwin output (bound to the
	// system and, through an image-relative run path, its own
	// libraries, as a runtime's is).
	// Temurin's launcher as it is bound: libjli through @rpath with
	// loader-relative run paths, the system's frameworks and libSystem.
	// On a darwin host the darwin output is the host's, which the
	// probe runs: the fake plugin serves there, the fixture only
	// where the darwin tree is built across.
	darwinLauncher := filepath.Join(bin, "java-darwin")
	if err := os.WriteFile(darwinLauncher, machoLoading(macho.CpuArm64, "@rpath/libjli.dylib", "/System/Library/Frameworks/Cocoa.framework/Versions/A/Cocoa", "/System/Library/Frameworks/Security.framework/Versions/A/Security", "/usr/lib/libSystem.B.dylib", "rpath:@loader_path/.", "rpath:@loader_path/../lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A windows runtime's launcher comes out of jlink as java.exe;
	// jlink's legal/ notices are links to one another.
	darwinOutput := darwinLauncher
	if runtime.GOOS == "darwin" {
		darwinOutput = exe
	}
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --output ]; then out=$2; fi; shift; done\nmkdir -p \"$out/bin\" \"$out/lib\"\ncase \"$out\" in *darwin-*) cp " + darwinOutput + " \"$out/bin/java\";; *windows-*) cp " + exe + " \"$out/bin/java.exe\";; *) cp " + exe + " \"$out/bin/java\";; esac\nprintf x > \"$out/lib/jspawnhelper\"\nmkdir -p \"$out/legal/java.base\" && printf n > \"$out/legal/java.base/NOTICE\" && ln -s NOTICE \"$out/legal/java.base/ADDITIONAL_LICENSE_INFO\"\n"
	if err := os.WriteFile(filepath.Join(bin, "jlink"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	platforms := []string{Host(), "windows/arm64", "darwin/arm64"}
	if runtime.GOOS == "darwin" {
		platforms = []string{Host(), "windows/arm64"}
	}
	c := &catalog.Catalog{Toolchains: map[string]string{"jvm": "21.0.12.1+1"}, Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindJvm, Maven: "g.h:a", Classifier: "c", Checksum: "sha1", Entrypoint: "e", Platforms: platforms}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms, out); err != nil {
		t.Fatal(err)
	}
	for _, pl := range platforms {
		tree := TreeDir(out, pl)
		if b, err := os.ReadFile(filepath.Join(tree, "e.jar")); err != nil || string(b) != string(jar) {
			t.Errorf("%s: the jar: %v", pl, err)
		}
		// The launcher under its bare name on every platform, the
		// windows one renamed from java.exe.
		if fi, err := os.Stat(filepath.Join(tree, "jre", "bin", "java")); err != nil || fi.Size() == 0 {
			t.Errorf("%s: the launcher: %v", pl, err)
		}
		if _, err := os.Stat(filepath.Join(tree, "jre", "bin", "java.exe")); err == nil {
			t.Errorf("%s: java.exe left beside the launcher", pl)
		}
		// jlink's notice links are dropped, the notices kept.
		if _, err := os.Lstat(filepath.Join(tree, "jre", "legal", "java.base", "ADDITIONAL_LICENSE_INFO")); err == nil {
			t.Errorf("%s: a link left in the runtime", pl)
		}
		if _, err := os.Stat(filepath.Join(tree, "jre", "legal", "java.base", "NOTICE")); err != nil {
			t.Errorf("%s: the notice: %v", pl, err)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != len(platforms) || !strings.Contains(lines[0], "--add-modules "+strings.Join(catalog.JvmModules, ",")+" --strip-java-debug-attributes --no-header-files --no-man-pages --compress zip-6 --output "+filepath.Join(TreeDir(out, Host()), "jre")) || !strings.Contains(lines[0], "--module-path "+filepath.Join(toolCache, "jdk", "21.0.12.1+1", strings.ReplaceAll(Host(), "/", "-"))) {
		t.Errorf("jlink's calls: %q", lines)
	}
	if count("/g/h/a/1.0.0/a-1.0.0-c.jar") != 1 {
		t.Errorf("the jar fetched %d times", count("/g/h/a/1.0.0/a-1.0.0-c.jar"))
	}
	// A second build finds the JDKs in the cache under their
	// checksums; an extraction left beside its place, never moved
	// in, is no hit, and the JDK lies under the checksum alone.
	hostJDK := "/jdk-" + map[string]string{"linux": "linux", "darwin": "mac"}[runtime.GOOS] + "-" + map[string]string{"amd64": "x64", "arm64": "aarch64"}[runtime.GOARCH] + ".tar.gz"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if count(hostJDK) != 1 {
		t.Errorf("the JDK fetched %d times after a hit", count(hostJDK))
	}
	if _, err := os.Stat(filepath.Join(toolCache, "jdk", "21.0.12.1+1", strings.ReplaceAll(Host(), "/", "-"), jdkSum, "jdk-21.0.12.1+1", "jmods")); err != nil {
		t.Errorf("the JDK's place under its checksum: %v", err)
	}
	if torn, err := filepath.Glob(filepath.Join(toolCache, "jdk", "21.0.12.1+1", "*", ".extract-*")); err != nil || len(torn) != 0 {
		t.Errorf("extractions left beside their place: %v %v", torn, err)
	}
	// An extraction a killed build left beside is swept on a miss
	// once it is old; one in progress (young) is left alone.
	beside := filepath.Join(toolCache, "jdk", "21.0.12.1+1", strings.ReplaceAll(Host(), "/", "-"))
	stale, young := filepath.Join(beside, ".extract-stale"), filepath.Join(beside, ".extract-young")
	for _, d := range []string{stale, young} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-3 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(filepath.Join(beside, jdkSum))
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Error("a stale extraction left beside the cache")
	}
	if _, err := os.Stat(young); err != nil {
		t.Error("an extraction in progress beside the cache swept")
	}
	// A darwin launcher bound through a search path no run path of
	// the image resolves is held where it lies and refused.
	if runtime.GOOS != "darwin" {
		if err := os.WriteFile(darwinLauncher, machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "rpath:/Library/Java/lib", "@rpath/libjli.dylib"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{"darwin/arm64"}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "a/b darwin/arm64") || !strings.Contains(err.Error(), "searches /Library/Java/lib") {
			t.Errorf("a darwin launcher bound to a foreign run path: %v", err)
		}
	}
	// A checksum of no sha256's shape names no cache directory.
	if _, _, err := JDKAsset(context.Background(), "21.0.12.1+1", "linux/shaped"); err == nil || !strings.Contains(err.Error(), "no one asset with a sha256") {
		t.Errorf("a checksum of another shape: %v", err)
	}
	// An archive disagreeing with the checksum Adoptium publishes is
	// refused, and nothing of it kept.
	if _, err := fetchJmods(context.Background(), "21.0.12.1+1", "darwin/amd64"); err == nil || !strings.Contains(err.Error(), "Adoptium publishes") {
		t.Errorf("an archive disagreeing with Adoptium's checksum: %v", err)
	}
	if _, err := os.Stat(filepath.Join(toolCache, "jdk", "21.0.12.1+1", "darwin-amd64", strings.Repeat("0", 64))); err == nil {
		t.Error("a disagreeing archive kept in the cache")
	}
	// A jar whose digest disagrees with Maven's is refused.
	c.Plugins["a/b"].Classifier = "d"
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "-d.jar"):
			w.Write([]byte("other bytes"))
		case strings.HasSuffix(r.URL.Path, "-d.jar.sha1"):
			fmt.Fprint(w, sha1Of(jar))
		default:
			http.NotFound(w, r)
		}
	})
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "sha1") {
		t.Errorf("a jar disagreeing with Maven's digest: %v", err)
	}
}

// sha256Of and sha1Of are the hex digests of bytes.
func sha256Of(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func sha1Of(b []byte) string   { h := sha1.Sum(b); return hex.EncodeToString(h[:]) }

// A JDK archive extracts whole under a directory, its modes kept and
// an entry escaping the directory refused; its jmods directory is
// found at any depth.
func TestJDKArchives(t *testing.T) {
	dir := t.TempDir()
	tgz := bytes.NewReader(tarGz(t, map[string]string{"jdk/Contents/Home/jmods/java.base.jmod": "j", "jdk/bin/": "", "jdk/bin/java": "x"}, nil))
	if err := untarInto(tgz, filepath.Join(dir, "t")); err != nil {
		t.Fatal(err)
	}
	if jm, err := findDir(filepath.Join(dir, "t"), "jmods"); err != nil || !strings.HasSuffix(jm, filepath.Join("Contents", "Home", "jmods")) {
		t.Errorf("the jmods: %s %v", jm, err)
	}
	zf, err := os.CreateTemp(dir, "z")
	if err != nil {
		t.Fatal(err)
	}
	defer zf.Close()
	zf.Write(zipped(t, map[string]string{"jdk/jmods/java.base.jmod": "j"}))
	if err := unzipInto(zf, filepath.Join(dir, "z")); err != nil {
		t.Fatal(err)
	}
	if _, err := findDir(filepath.Join(dir, "z"), "jmods"); err != nil {
		t.Errorf("the zip's jmods: %v", err)
	}
	if _, err := findDir(filepath.Join(dir, "z"), "nothing"); err == nil {
		t.Error("a directory not in the archive found")
	}
	escaping := bytes.NewReader(tarGz(t, map[string]string{"../escape": "x"}, nil))
	if err := untarInto(escaping, filepath.Join(dir, "e")); err == nil || !strings.Contains(err.Error(), "outside the directory") {
		t.Errorf("an escaping entry: %v", err)
	}
}

// The probe runs a tree's argv as a runner does: the program
// resolved in the tree, the arguments as spelled, the tree the
// working directory, so a jar named relative to the root is found.
func TestProbeArgv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher is a shell script here")
	}
	tree := t.TempDir()
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	// A launcher that refuses to run unless its jar lies in the
	// working directory, then answers as the fake plugin.
	if err := os.MkdirAll(filepath.Join(tree, "jre", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1\" = -jar ] && [ -f \"$2\" ] || { echo \"no jar $2 in $PWD\" >&2; exit 3; }\nexec " + exe + "\n"
	if err := os.WriteFile(filepath.Join(tree, "jre", "bin", "java"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "e.jar"), []byte("jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ProbeArgv(context.Background(), tree, []string{"/jre/bin/java", "-jar", "e.jar"}, "", false); err != nil {
		t.Errorf("the argv in the tree: %v", err)
	}
	if err := ProbeArgv(context.Background(), tree, []string{"/jre/bin/java", "-jar", "missing.jar"}, "", false); err == nil || !strings.Contains(err.Error(), "no jar missing.jar") {
		t.Errorf("a jar the tree lacks: %v", err)
	}
}

// The jvm kind builds grpc/kotlin for every platform from this host
// and every other jvm plugin for the host, at the versions the
// catalog holds, each probed (network: Adoptium, Maven Central; the
// pinned JDK's jlink). Runs where PBPLUGINS_LIVE is set.
func TestJvmKindLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	for _, name := range c.Names() {
		p := c.Plugins[name]
		if p.Kind != catalog.KindJvm {
			continue
		}
		platforms := []string{Host()}
		if name == "grpc/kotlin" {
			platforms = p.PlatformsOf()
		}
		for _, version := range p.Versions {
			out := t.TempDir()
			if err := Build(context.Background(), c, name, version, platforms, out); err != nil {
				t.Errorf("%s %s: %v", name, version, err)
				continue
			}
			for _, pl := range platforms {
				if fi, err := os.Stat(filepath.Join(TreeDir(out, pl), "jre", "bin", "java")); err != nil || fi.Size() == 0 {
					t.Errorf("%s %s %s: the launcher: %v", name, version, pl, err)
				}
			}
			built++
		}
	}
	if built < 8 {
		t.Errorf("%d jvm plugin versions built, the catalog holding eight at least", built)
	}
}

// A runtime node build installs the package with npm, holds its bin
// to the recipe's script, copies the package's files under app/ in
// every tree, fetches node's binary for each platform from nodejs.org
// at the checksum SHASUMS256.txt publishes and lays it down under
// its bare name, and probes the host's tree as the image runs it;
// npm here a script laying the package down with the fake plugin as
// the script.
func TestBuildNodeRuntime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("npm is a shell script here")
	}
	exe := fakePlugin(t)
	exeBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	// The host's node is a script holding the argument it is handed
	// to the script's path relative to the tree, then answering as
	// the fake plugin.
	fakeNode := "#!/bin/sh\n[ \"$1\" = app/node_modules/@o/p/bin/e.js ] && [ -f \"$1\" ] || { echo \"node: $* (in $PWD)\" >&2; exit 7; }\nexec " + exe + "\n"
	unix := tarGz(t, map[string]string{"node-v24.21.0-linux-x64/bin/": "", "node-v24.21.0-linux-x64/bin/node": fakeNode, "node-v24.21.0-linux-x64/LICENSE": "l"}, nil)
	mac := tarGz(t, map[string]string{"node-v24.21.0-darwin-arm64/bin/node": string(machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib"))}, nil)
	win := zipped(t, map[string]string{"node-v24.21.0-win-arm64/node.exe": string(exeBytes)})
	sums := strings.Repeat("0", 64) + "  node-v24.21.0-linux-arm64.tar.gz\n" + sha256Of(unix) + "  node-v24.21.0-linux-x64.tar.gz\n" + sha256Of(mac) + "  node-v24.21.0-darwin-arm64.tar.gz\n" + sha256Of(win) + "  node-v24.21.0-win-arm64.zip\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v24.21.0/SHASUMS256.txt":
			fmt.Fprint(w, sums)
		case "/v24.21.1/SHASUMS256.txt":
			fmt.Fprint(w, "\n")
		case "/v24.21.0/node-v24.21.0-linux-x64.tar.gz":
			w.Write(unix)
		case "/v24.21.0/node-v24.21.0-linux-arm64.tar.gz":
			w.Write(unix) // disagreeing with its published checksum
		case "/v24.21.0/node-v24.21.0-darwin-arm64.tar.gz":
			w.Write(mac)
		case "/v24.21.0/node-v24.21.0-win-arm64.zip":
			w.Write(win)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	saved := endpoints.NodeDist
	endpoints.NodeDist = srv.URL
	defer func() { endpoints.NodeDist = saved }()
	t.Setenv("PROBE_MODE", "file")
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	// npm records its call and lays the package down: its package.json
	// naming the bin, the script a copy of the fake plugin, a
	// dependency beside it.
	// npm lays links down under .bin, which the tree passes over; a
	// dependency laid down as a link, where NPM_FAKE_LINK is set, is
	// refused.
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\nmkdir -p node_modules/@o/p/bin node_modules/dep node_modules/.bin && printf '{\"bin\":{\"e\":\"bin/e.js\"}}' > node_modules/@o/p/package.json && cp " + exe + " node_modules/@o/p/bin/e.js && printf d > node_modules/dep/index.js && ln -s ../@o/p/bin/e.js node_modules/.bin/e && mkdir -p node_modules/dep/node_modules/.bin && ln -s ../../index.js node_modules/dep/node_modules/.bin/d\n[ -z \"$NPM_FAKE_LINK\" ] || ln -s dep node_modules/linked\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	platforms := []string{"linux/amd64", "darwin/arm64", "windows/arm64"}
	c := &catalog.Catalog{Toolchains: map[string]string{"node": "24.21.0"}, Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindNode, Package: "@o/p", Runtime: true, Script: "bin/e.js", Entrypoint: "e", Platforms: platforms}}}
	out := t.TempDir()
	if Host() != "linux/amd64" {
		t.Skip("the fixture's host tree is linux/amd64's")
	}
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms, out); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	if got := strings.TrimSpace(string(calls)); got != "install --ignore-scripts --omit=dev --no-audit --no-fund --loglevel=error" {
		t.Errorf("npm's call: %q", got)
	}
	for _, pl := range platforms {
		tree := TreeDir(out, pl)
		for _, f := range []string{"node", "app/node_modules/@o/p/bin/e.js", "app/node_modules/dep/index.js"} {
			if fi, err := os.Stat(filepath.Join(tree, filepath.FromSlash(f))); err != nil || fi.Size() == 0 {
				t.Errorf("%s: %s: %v", pl, f, err)
			}
		}
		if _, err := os.Stat(filepath.Join(tree, "node.exe")); err == nil {
			t.Errorf("%s: node.exe beside the runtime", pl)
		}
		// npm's links, at the top and nested under a dependency that
		// could not be hoisted, are passed over.
		for _, link := range []string{".bin/e", "dep/node_modules/.bin/d"} {
			if _, err := os.Lstat(filepath.Join(tree, "app", "node_modules", filepath.FromSlash(link))); err == nil {
				t.Errorf("%s: npm's link %s copied into the tree", pl, link)
			}
		}
	}
	// A binary disagreeing with the published checksum is refused.
	c.Plugins["a/b"].Platforms = []string{"linux/arm64"}
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{"linux/arm64"}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "nodejs.org publishes "+strings.Repeat("0", 64)) {
		t.Errorf("a binary disagreeing with the checksum: %v", err)
	}
	// A script the package's bin does not name is refused.
	c.Plugins["a/b"].Platforms, c.Plugins["a/b"].Script = platforms[:1], "bin/other.js"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "the recipe's script") {
		t.Errorf("a script the bin does not name: %v", err)
	}
	// A release whose checksums name no archive is refused.
	c.Plugins["a/b"].Script, c.Toolchains["node"] = "bin/e.js", "24.21.1"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "SHASUMS256.txt names no archive") {
		t.Errorf("checksums naming no archive: %v", err)
	}
	// A dependency laid down as a link is refused by name.
	c.Toolchains["node"] = "24.21.0"
	t.Setenv("NPM_FAKE_LINK", "1")
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "linked: a link among the package's files") {
		t.Errorf("a dependency laid down as a link: %v", err)
	}
}

// A compiled node build installs the npm package with bun, compiles
// per platform via bun build --compile, renames windows .exe outputs
// to the bare entrypoint name, and probes the host tree.
func TestBuildNode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bun is a shell script here")
	}
	exe := fakePlugin(t)
	t.Setenv("PROBE_MODE", "file")
	bin := t.TempDir()
	log := filepath.Join(bin, "log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + log + "\n" +
		"if [ \"$1\" = install ]; then\n" +
		"  mkdir -p node_modules/@o/p/bin\n" +
		"  printf '{\"bin\":{\"e\":\"bin/e\"},\"type\":\"module\"}' > node_modules/@o/p/package.json\n" +
		"  printf '#!/usr/bin/env node\\n' > node_modules/@o/p/bin/e\n" +
		"  exit 0\n" +
		"fi\n" +
		"target=\"\"; outfile=\"\"\n" +
		"while [ $# -gt 0 ]; do\n" +
		"  case \"$1\" in\n" +
		"    --target=*) target=\"${1#--target=}\" ;;\n" +
		"    --outfile) outfile=\"$2\"; shift ;;\n" +
		"  esac\n" +
		"  shift\n" +
		"done\n" +
		"case \"$target\" in\n" +
		"  *windows*) cp " + exe + " \"${outfile}.exe\" ;;\n" +
		"  *) cp " + exe + " \"$outfile\" ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(bin, "bun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	platforms := []string{Host(), "windows/amd64"}
	c := &catalog.Catalog{
		Toolchains: map[string]string{"bun": "1.4.2"},
		Plugins: map[string]*catalog.Plugin{
			"a/b": {Kind: catalog.KindNode, Package: "@o/p", Entrypoint: "e", Platforms: platforms},
		},
	}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms, out); err != nil {
		t.Fatal(err)
	}
	for _, pl := range platforms {
		tree := TreeDir(out, pl)
		if fi, err := os.Stat(filepath.Join(tree, "e")); err != nil || fi.Size() == 0 {
			t.Errorf("%s: missing compiled entrypoint: %v", pl, err)
		}
		if _, err := os.Stat(filepath.Join(tree, "e.exe")); err == nil {
			t.Errorf("%s: unexpected .exe left behind", pl)
		}
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 3 || lines[0] != "install --no-progress --ignore-scripts" {
		t.Errorf("bun calls = %q", lines)
	}
}

// The compiled node kind builds and probes a bun-compiled plugin on
// this host and cross-compiles to another platform (network: npm, bun).
// Runs where PBPLUGINS_LIVE is set.
func TestNodeCompiledLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	p := c.Plugins["bufbuild/es"]
	version := p.Versions[len(p.Versions)-1]
	other := "windows/amd64"
	if Host() == other {
		other = "linux/amd64"
	}
	platforms := []string{Host(), other}
	out := t.TempDir()
	if err := Build(context.Background(), c, "bufbuild/es", version, platforms, out); err != nil {
		t.Fatalf("bufbuild/es %s: %v", version, err)
	}
	for _, pl := range platforms {
		if fi, err := os.Stat(filepath.Join(TreeDir(out, pl), p.Entrypoint)); err != nil || fi.Size() == 0 {
			t.Errorf("bufbuild/es %s %s: %v", version, pl, err)
		}
	}
}

// Scanner errors on lines exceeding bufio.MaxScanTokenSize are surfaced
// by publishedSums and consoleScript rather than silently truncating.
func TestScannerErrors(t *testing.T) {
	longLine := strings.Repeat("a", 70*1024)
	validSum := strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Precede the overlong line with a valid entry so len(sums) > 0 and
		// only sc.Err() can catch the scanner truncation.
		fmt.Fprintf(w, "%s  valid.tar.gz\n%s  overlong.tar.gz\n", validSum, longLine)
	}))
	defer srv.Close()
	if _, err := publishedSums(context.Background(), srv.URL); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("publishedSums on >64KiB line = %v, want bufio.ErrTooLong", err)
	}

	app := t.TempDir()
	dist := filepath.Join(app, "pkg-1.0.0.dist-info")
	if err := os.MkdirAll(dist, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dist, "entry_points.txt"), []byte("[console_scripts]\n"+longLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := consoleScript(app, "pkg", "e"); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("consoleScript on >64KiB line = %v, want bufio.ErrTooLong", err)
	}
}

// The runtime node recipes build on this host at the versions the
// catalog holds, knit-ts for every platform and the rest for the
// host (network: the npm registry, nodejs.org; npm). Runs where
// PBPLUGINS_LIVE is set.
func TestNodeRuntimeLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	for _, name := range c.Names() {
		p := c.Plugins[name]
		if p.Kind != catalog.KindNode || !p.Runtime {
			continue
		}
		platforms := []string{Host()}
		if name == "bufbuild/knit-ts" {
			platforms = p.PlatformsOf()
		}
		for _, version := range p.Versions {
			out := t.TempDir()
			if err := Build(context.Background(), c, name, version, platforms, out); err != nil {
				t.Errorf("%s %s: %v", name, version, err)
				continue
			}
			built++
		}
	}
	if built < 2 {
		t.Errorf("%d runtime node plugin versions built, the catalog holding two at least", built)
	}
}

// The rust kind installs each rust plugin's crate on this host and
// lays its executable down (network: crates.io; cargo, with the musl
// target installed on linux). Runs where PBPLUGINS_LIVE is set.
func TestRustKindLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ plugin, version, entrypoint string }{
		{"connectrpc/rust", "v0.9.0", "protoc-gen-connect-rust"},
		{"anthropics/connect-rust", "v0.7.0", "protoc-gen-connect-rust"},
		{"anthropics/buffa", "v0.9.2", "protoc-gen-buffa"},
	} {
		out := t.TempDir()
		if err := Build(context.Background(), c, tc.plugin, tc.version, []string{Host()}, out); err != nil {
			t.Fatalf("%s %s: %v", tc.plugin, tc.version, err)
		}
		if fi, err := os.Stat(filepath.Join(TreeDir(out, Host()), tc.entrypoint)); err != nil || fi.Size() == 0 {
			t.Errorf("%s %s: the tree: %v", tc.plugin, tc.version, err)
		}
	}
}

// The bazel command carries the operating system's startup options
// first, the short output root on windows, then the build with its
// options and the target.
func TestBazelArgs(t *testing.T) {
	p := &catalog.Plugin{Target: "//t", Options: map[string]catalog.BazelOptions{
		"windows": {Startup: []string{"--noworkspace_rc"}, Build: []string{"--config=windows"}},
	}}
	if got := strings.Join(bazelArgs(p, "windows"), " "); got != "--noworkspace_rc --output_user_root=C:/b/out --host_jvm_args=-Djava.net.preferIPv4Stack=true build -c opt --config=windows //t" {
		t.Errorf("windows: %s", got)
	}
	if got := strings.Join(bazelArgs(p, "linux"), " "); got != "--host_jvm_args=-Djava.net.preferIPv4Stack=true build -c opt //t" {
		t.Errorf("linux: %s", got)
	}
	if got := strings.Join(bazelShutdownArgs(p, "windows"), " "); got != "--noworkspace_rc --output_user_root=C:/b/out --host_jvm_args=-Djava.net.preferIPv4Stack=true shutdown" {
		t.Errorf("windows shutdown: %s", got)
	}
	if got := strings.Join(bazelShutdownArgs(p, "linux"), " "); got != "--host_jvm_args=-Djava.net.preferIPv4Stack=true shutdown" {
		t.Errorf("linux shutdown: %s", got)
	}
}

func TestWindowsBazelLLVM(t *testing.T) {
	fullTools := func(root string) map[string]bool {
		return map[string]bool{
			root + `\bin\clang-cl.exe`: true,
			root + `\bin\lld-link.exe`: true,
			root + `\bin\llvm-lib.exe`: true,
		}
	}
	vs18 := `C:\Program Files\Microsoft Visual Studio\18\Enterprise`
	vs18X64 := vs18 + `\VC\Tools\Llvm\x64`
	vs18Arm64 := vs18 + `\VC\Tools\Llvm\ARM64`
	vs18Root := vs18 + `\VC\Tools\Llvm`

	// Existing BAZEL_LLVM (including quoted form) is never overridden.
	vsCalled := false
	got := windowsBazelLLVM("amd64", `"C:\custom\llvm"`, "", "", func(string) (string, error) {
		vsCalled = true
		return vs18, nil
	}, func(string) bool { return true })
	if got != "" || vsCalled {
		t.Fatalf("existing BAZEL_LLVM: got %q vsCalled=%v, want empty and no vswhere call", got, vsCalled)
	}

	// Empty quoted BAZEL_LLVM (`""`) is treated as unset.
	files := fullTools(vs18X64)
	var gotComp string
	got = windowsBazelLLVM("amd64", `""`, "", "", func(comp string) (string, error) {
		gotComp = comp
		return vs18 + "\\\r\n", nil
	}, func(p string) bool { return files[p] })
	if got != vs18X64 || gotComp != "Microsoft.VisualStudio.Component.VC.Tools.x86.x64" {
		t.Fatalf("vswhere amd64 with empty quoted BAZEL_LLVM: got=%q comp=%q", got, gotComp)
	}

	// Explicit quoted BAZEL_VC bypasses BAZEL_VS and vswhere, resolving ARM64 bundled LLVM.
	vsCalled = false
	files = fullTools(vs18Arm64)
	got = windowsBazelLLVM("arm64", "", `"`+vs18+`\VC\"`, `C:\other\vs`, func(string) (string, error) {
		vsCalled = true
		return "", nil
	}, func(p string) bool { return files[p] })
	if got != vs18Arm64 || vsCalled {
		t.Fatalf("BAZEL_VC arm64: got=%q vsCalled=%v", got, vsCalled)
	}

	// Explicit quoted BAZEL_VS (without BAZEL_VC) bypasses vswhere and resolves <BAZEL_VS>\VC\Tools\Llvm\x64.
	vsCalled = false
	files = fullTools(vs18X64)
	got = windowsBazelLLVM("amd64", "", "", `"`+vs18+`"`, func(string) (string, error) {
		vsCalled = true
		return `C:\different\vs`, nil
	}, func(p string) bool { return files[p] })
	if got != vs18X64 || vsCalled {
		t.Fatalf("BAZEL_VS amd64: got=%q vsCalled=%v", got, vsCalled)
	}

	// vswhere on arm64 queries the ARM64 VC tools component and falls back to VC\Tools\Llvm when arch subdir lacks tools.
	files = fullTools(vs18Root)
	got = windowsBazelLLVM("arm64", "", "", "", func(comp string) (string, error) {
		gotComp = comp
		return vs18, nil
	}, func(p string) bool { return files[p] })
	if got != vs18Root || gotComp != "Microsoft.VisualStudio.Component.VC.Tools.ARM64" {
		t.Fatalf("fallback root arm64: got=%q comp=%q", got, gotComp)
	}

	// Missing any of the three required LLVM binaries refuses the candidate.
	for _, missing := range []string{`clang-cl.exe`, `lld-link.exe`, `llvm-lib.exe`} {
		partial := fullTools(vs18X64)
		delete(partial, vs18X64+`\bin\`+missing)
		got = windowsBazelLLVM("amd64", "", vs18+`\VC`, "", nil, func(p string) bool { return partial[p] })
		if got != "" {
			t.Fatalf("missing %s: got %q, want empty", missing, got)
		}
	}

	// vswhere failure returns empty cleanly.
	got = windowsBazelLLVM("amd64", "", "", "", func(string) (string, error) {
		return "", fmt.Errorf("not installed")
	}, func(string) bool { return true })
	if got != "" {
		t.Fatalf("vswhere error: got %q, want empty", got)
	}

	// Non-windows bazelEnv never sets BAZEL_LLVM.
	env := bazelEnv(context.Background(), "linux", "amd64")
	if !slices.Equal(env, []string{"BAZELISK_SKIP_WRAPPER=true"}) {
		t.Fatalf("linux bazelEnv: %v", env)
	}
}

// bundleEntry hands bun a script whose extension it bundles: a bin
// with one is handed as is, an extensionless one through a copy
// beside it, `.cjs` by default and `.mjs` for a package of type
// module, so its relative requires still resolve.
func TestBundleEntry(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "cli"), []byte("#!/usr/bin/env node\nrequire('./lib')\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "cli.js"), []byte("x"), 0o755)
	if got, err := bundleEntry(filepath.Join(dir, "cli.js"), "module"); err != nil || got != filepath.Join(dir, "cli.js") {
		t.Errorf("a script with an extension: %q %v", got, err)
	}
	got, err := bundleEntry(filepath.Join(dir, "cli"), "")
	if err != nil || got != filepath.Join(dir, "cli.cjs") {
		t.Fatalf("extensionless: %q %v", got, err)
	}
	if b, _ := os.ReadFile(got); string(b) != "#!/usr/bin/env node\nrequire('./lib')\n" {
		t.Errorf("the copy's bytes: %q", b)
	}
	if got, err := bundleEntry(filepath.Join(dir, "cli"), "module"); err != nil || got != filepath.Join(dir, "cli.mjs") {
		t.Errorf("type module: %q %v", got, err)
	}
}

// fakePlugin builds testdata/fakeplugin once per test binary: a
// plugin answering as PROBE_MODE says.
func fakePlugin(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "fakeplugin")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	// Static, as a tree's entrypoint is held to be on linux.
	cmd := exec.Command("go", "build", "-o", exe, "./testdata/fakeplugin")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake plugin: %v\n%s", err, out)
	}
	return exe
}

// modeScript wraps the fake plugin in a script setting its mode, the
// executable then bare-named as a tree's entrypoint is.
func modeScript(t *testing.T, dir, name, exe, mode string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	var body string
	if runtime.GOOS == "windows" {
		p += ".cmd"
		body = "@echo off\r\nset PROBE_MODE=" + mode + "\r\n\"" + exe + "\"\r\n"
	} else {
		body = "#!/bin/sh\nPROBE_MODE=" + mode + " exec " + exe + "\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Probe holds a built executable to the plugin protocol: a response
// with a file passes; nothing written, bytes no response parses
// from, a non-zero exit, an error of the plugin's own, and an empty
// response from a plugin not marked silent are refused; a silent
// plugin's response holding no file but its features passes, and
// nothing written is refused silent or not.
func TestProbe(t *testing.T) {
	exe := fakePlugin(t)
	dir := t.TempDir()
	ctx := context.Background()
	for _, c := range []struct {
		mode      string
		parameter string
		silent    bool
		want      string
	}{
		{"file", "", false, ""}, {"file", "", true, ""}, {"error", "", false, "answered the probe with an error: go_package missing"}, {"error", "", true, "answered the probe with an error"},
		{"features", "", false, "no file"}, {"features", "", true, ""}, {"empty", "", false, "wrote nothing"}, {"empty", "", true, "wrote nothing"},
		{"garbage", "", false, "no plugin response"}, {"exit3", "", false, "exit status 3: boom"},
		{"parameter", "", false, "parameter p=1 required"}, {"parameter", "p=1", false, ""},
	} {
		err := Probe(ctx, modeScript(t, dir, c.mode, exe, c.mode), c.parameter, c.silent)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s silent=%v: %v, want %q", c.mode, c.silent, err, c.want)
		}
	}
	// The executable itself, bare-named as a tree's entrypoint, starts
	// on every host (windows through a copy under .exe).
	bare := filepath.Join(dir, "protoc-gen-bare")
	if err := copyFile(exe, bare); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROBE_MODE", "file")
	if err := Probe(ctx, bare, "", false); err != nil {
		t.Errorf("a bare-named executable: %v", err)
	}
}

// probeTree probes the host's tree alone: a build of other platforms
// is handed on unprobed, a build including the host's is held.
func TestProbeTree(t *testing.T) {
	exe := fakePlugin(t)
	out := t.TempDir()
	p := &catalog.Plugin{Entrypoint: "protoc-gen-x"}
	other := "linux/arm64"
	if Host() == other {
		other = "linux/amd64"
	}
	if err := probeTree(context.Background(), p, []string{other}, out); err != nil {
		t.Errorf("no host tree: %v", err)
	}
	if err := probeTree(context.Background(), p, []string{other, Host()}, out); err == nil {
		t.Error("a missing host tree probed as fine")
	}
	t.Setenv("PROBE_MODE", "empty")
	if err := copyFile(exe, filepath.Join(TreeDir(out, Host()), p.Entrypoint)); err != nil {
		t.Fatal(err)
	}
	if err := probeTree(context.Background(), p, []string{Host()}, out); err == nil || !strings.Contains(err.Error(), "wrote nothing") {
		t.Errorf("an empty answer: %v", err)
	}
	t.Setenv("PROBE_MODE", "file")
	if err := probeTree(context.Background(), p, []string{Host()}, out); err != nil {
		t.Errorf("a file answered: %v", err)
	}
}

// Build holds what a kind built to the probe: a kind whose tree
// answers nothing fails the build, one whose tree answers with a
// file passes, and a build of no host platform is handed on as the
// kind made it.
func TestBuildProbes(t *testing.T) {
	exe := fakePlugin(t)
	c := &catalog.Catalog{Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindGo, Entrypoint: "protoc-gen-x", Platforms: catalog.Platforms}}}
	saved := builders[catalog.KindGo]
	defer func() { builders[catalog.KindGo] = saved }()
	builders[catalog.KindGo] = func(_ context.Context, _ *catalog.Catalog, _ string, p *catalog.Plugin, _ string, platforms []string, out string) error {
		for _, pl := range platforms {
			if err := copyFile(exe, filepath.Join(TreeDir(out, pl), p.Entrypoint)); err != nil {
				return err
			}
		}
		return nil
	}
	other := "linux/arm64"
	if Host() == other {
		other = "linux/amd64"
	}
	t.Setenv("PROBE_MODE", "empty")
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "wrote nothing") {
		t.Errorf("a tree answering nothing built: %v", err)
	}
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{other}, t.TempDir()); err != nil {
		t.Errorf("no host tree, yet refused: %v", err)
	}
	t.Setenv("PROBE_MODE", "file")
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host(), other}, t.TempDir()); err != nil {
		t.Errorf("a tree answering a file refused: %v", err)
	}
	// The recipe's parameter reaches the probe's request: a plugin
	// answering nothing without it is refused where the recipe names
	// none, built where it does.
	t.Setenv("PROBE_MODE", "parameter")
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "parameter p=1 required") {
		t.Errorf("a plugin needing a parameter built without one: %v", err)
	}
	c.Plugins["a/b"].Parameter = "p=1"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{Host()}, t.TempDir()); err != nil {
		t.Errorf("the recipe's parameter not carried: %v", err)
	}
}

// A go recipe's tags reach the build as one -tags argument, and none
// where it has none.
func TestGoBuildArgs(t *testing.T) {
	if got := strings.Join(goBuildArgs(nil, "o", "m/p"), " "); got != "build -trimpath -ldflags=-s -w -buildid= -o o m/p" {
		t.Errorf("no tags: %q", got)
	}
	if got := strings.Join(goBuildArgs([]string{"a", "b"}, "o", "m/p"), " "); got != "build -trimpath -ldflags=-s -w -buildid= -o o -tags a,b m/p" {
		t.Errorf("tags: %q", got)
	}
}

// A python build fetches uv and the host's standalone interpreter at
// their published checksums into the cache, installs the package
// for each platform under app/ by uv, writes the launcher from the
// console script the package names, lays the platform's interpreter
// down as python/bin/python3 with no link left, holds the darwin
// tree, and probes the host's tree as the image runs it; uv here a
// script laying a package down, the host's interpreter a script
// holding its arguments and answering as the fake plugin.
func TestBuildPython(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uv and the interpreter are shell scripts here")
	}
	if Host() != "linux/amd64" {
		t.Skip("the fixture's host is linux/amd64")
	}
	exe := fakePlugin(t)
	exeBytes, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	savedCache := toolCache
	toolCache = t.TempDir()
	defer func() { toolCache = savedCache }()
	t.Setenv("PROBE_MODE", "file")
	// The host's interpreter holds the image's argv: isolated, the
	// launcher relative to the tree, present.
	fakePython := "#!/bin/sh\n[ \"$1\" = -I ] && [ \"$2\" = app/e.py ] && [ -f \"$2\" ] || { echo \"python: $* (in $PWD)\" >&2; exit 7; }\nexec " + exe + "\n"
	// The build's bin/ holds scripts beside the interpreter (pip's,
	// pydoc's) and links to it, all dropped.
	// The build's share/ and include/ are not the runtime's; terminfo
	// holds names differing by case alone, which a folding host
	// cannot lay side by side.
	host := tarGz(t, map[string]string{"python/bin/python3.13": fakePython, "python/bin/pip3.13": "#!/bin/sh\n", "python/bin/python3.13-config": "#!/bin/sh\n", "python/lib/python3.13/os.py": "o", "python/lib/libpython3.13.so": "l", "python/share/": "", "python/share/terminfo/h/hp2621": "t", "python/include/": "", "python/include/python3.13/Python.h": "h"}, map[string]string{"python/bin/python3": "python3.13", "python/bin/python": "python3.13", "python/bin/pip3": "pip3.13", "python/lib/libpython3.so": "libpython3.13.so", "python/share/terminfo/2/2621a": "../h/hp2621", "python/share/terminfo/2/2621A": "../h/hp2621"})
	darwinInterp := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "rpath:@executable_path/../lib")
	// A library of the build bound through the interpreter's own
	// location, as an extension module binding a bundled library is.
	darwinLib := machoLoading(macho.CpuArm64, "/usr/lib/libSystem.B.dylib", "@executable_path/../lib/libz.dylib")
	binary.LittleEndian.PutUint32(darwinLib[12:], uint32(macho.TypeDylib))
	mac := tarGz(t, map[string]string{"python/bin/python3.13": string(darwinInterp), "python/lib/libpython3.13.dylib": string(darwinLib)}, map[string]string{"python/bin/python3": "python3.13"})
	win := tarGz(t, map[string]string{"python/python.exe": string(exeBytes), "python/pythonw.exe": string(exeBytes), "python/python313.dll": "d", "python/python3.dll": "d", "python/vcruntime140.dll": "v", "python/Lib/os.py": "o", "python/DLLs/_x.pyd": "x"}, nil)
	release, tag := "3.13.16+20261001", "20261001"
	archive := func(pl string) string { return pythonArchive(release, pl) }
	sums := sha256Of(host) + "  " + archive("linux/amd64") + "\n" + strings.Repeat("0", 64) + "  " + archive("linux/arm64") + "\n" + sha256Of(mac) + "  " + archive("darwin/arm64") + "\n" + sha256Of(win) + "  " + archive("windows/arm64") + "\n"
	log := filepath.Join(t.TempDir(), "log")
	// uv records its call and whether a UV_ variable reached it, and
	// lays the package down under --target: a distribution naming the
	// console script with an extras suffix, its module beside, a
	// script under bin/ with the host's shebang, and a dependency
	// sorting before it naming the same script; under
	// FAKE_UV_NOENTRY the package's script named is another.
	fakeUv := "#!/bin/sh\nprintf '%s uvenv=%s\\n' \"$*\" \"$UV_INDEX_URL\" >> " + log + "\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --target ]; then out=$2; fi; shift; done\nmkdir -p \"$out/P.x-1.0.0.dist-info\" \"$out/a-1.0.0.dist-info\" \"$out/pmod\" \"$out/bin\" && printf '[console_scripts]\\n%s = pmod:main [extra]\\n' \"${FAKE_UV_NOENTRY:-e}\" > \"$out/P.x-1.0.0.dist-info/entry_points.txt\" && printf '[console_scripts]\\ne = other:main\\n' > \"$out/a-1.0.0.dist-info/entry_points.txt\" && printf 'def main(): pass\\n' > \"$out/pmod/__init__.py\" && printf '#!/host/python3\\n' > \"$out/bin/e\"\n"
	uvTar := tarGz(t, map[string]string{"uv-x86_64-unknown-linux-gnu/uv": fakeUv}, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + tag + "/SHA256SUMS":
			fmt.Fprint(w, sums)
		case "/" + tag + "/" + archive("linux/amd64"):
			w.Write(host)
		case "/" + tag + "/" + archive("linux/arm64"):
			w.Write(host) // disagreeing with its published checksum
		case "/" + tag + "/" + archive("darwin/arm64"):
			w.Write(mac)
		case "/" + tag + "/" + archive("windows/arm64"):
			w.Write(win)
		case "/00000000/SHA256SUMS":
			fmt.Fprint(w, "\n")
		case "/11111111/SHA256SUMS":
			fmt.Fprint(w, "deadbeef  cpython-x.tar.gz\n")
		case "/0.12.22/uv-x86_64-unknown-linux-gnu.tar.gz":
			w.Write(uvTar)
		case "/0.12.22/uv-x86_64-unknown-linux-gnu.tar.gz.sha256":
			fmt.Fprint(w, sha256Of(uvTar)+"  uv-x86_64-unknown-linux-gnu.tar.gz\n")
		case "/0.0.1/uv-x86_64-unknown-linux-gnu.tar.gz":
			w.Write(uvTar)
		case "/0.0.1/uv-x86_64-unknown-linux-gnu.tar.gz.sha256":
			fmt.Fprint(w, strings.Repeat("0", 64)+"  uv-x86_64-unknown-linux-gnu.tar.gz\n")
		case "/p-x/1.0.0/json":
			if !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
				http.Error(w, "missing user-agent", http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"urls":[{"upload_time_iso_8601":"2026-09-04T17:23:32.427553+02:00"},{"upload_time_iso_8601":"2026-09-04T15:23:30.096206Z"},{"upload_time_iso_8601":""}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	savedPy, savedUv, savedPyPI, savedIndex := endpoints.PythonStandalone, endpoints.Uv, endpoints.PyPI, endpoints.PyPISimple
	endpoints.PythonStandalone, endpoints.Uv, endpoints.PyPI, endpoints.PyPISimple = srv.URL, srv.URL, srv.URL, srv.URL+"/simple"
	defer func() {
		endpoints.PythonStandalone, endpoints.Uv, endpoints.PyPI, endpoints.PyPISimple = savedPy, savedUv, savedPyPI, savedIndex
	}()
	// A UV_ variable of the host's does not reach uv, in any case.
	t.Setenv("UV_INDEX_URL", "https://planted.example/simple")
	t.Setenv("uv_extra_index_url", "https://planted.example/simple")
	for _, kv := range environWithout("UV_") {
		if strings.HasPrefix(strings.ToLower(kv), "uv_") {
			t.Errorf("a UV_ variable kept: %s", kv)
		}
	}
	platforms := []string{"linux/amd64", "darwin/arm64", "windows/arm64"}
	// The package's name as the project spells it; its wheel's
	// distribution directory spells it as a legacy wheel does.
	c := &catalog.Catalog{Toolchains: map[string]string{"python": release, "uv": "0.12.22"}, Plugins: map[string]*catalog.Plugin{"a/b": {Kind: catalog.KindPython, Pypi: "p-x", Entrypoint: "e", Platforms: platforms}}}
	out := t.TempDir()
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms, out); err != nil {
		t.Fatal(err)
	}
	hostPython := filepath.Join(toolCache, "python", release, "linux-amd64", sha256Of(host), "python", "bin", "python3.13")
	calls, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != len(platforms) {
		t.Fatalf("uv's calls: %q", lines)
	}
	for i, pl := range platforms {
		tree := TreeDir(out, pl)
		want := "pip install --no-config --default-index " + srv.URL + "/simple --exclude-newer 2026-09-04T16:23:32Z --python " + hostPython + " --python-platform " + pythonTriple(pl) + " --python-version 3.13.16 --only-binary :all: --no-cache --target " + filepath.Join(tree, "app") + " p-x==1.0.0 uvenv="
		if lines[i] != want {
			t.Errorf("%s: uv's call %q, wanted %q", pl, lines[i], want)
		}
		launcher, err := os.ReadFile(filepath.Join(tree, "app", "e.py"))
		if err != nil || !strings.Contains(string(launcher), `importlib.import_module("pmod")`) || !strings.Contains(string(launcher), `"main".split(".")`) {
			t.Errorf("%s: the launcher: %q %v", pl, launcher, err)
		}
		if fi, err := os.Lstat(filepath.Join(tree, "python", "bin", "python3")); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: the interpreter: %v %v", pl, fi, err)
		}
		// The scripts uv wrote under app/bin are gone, the build's
		// share/ and include/ never laid down.
		for _, gone := range []string{"app/bin", "python/share", "python/include"} {
			if _, err := os.Stat(filepath.Join(tree, filepath.FromSlash(gone))); err == nil {
				t.Errorf("%s: %s in the tree", pl, gone)
			}
		}
		filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type()&fs.ModeSymlink != 0 {
				t.Errorf("%s: a link in the tree: %s", pl, p)
			}
			return nil
		})
	}
	// The host's bin/ holds the interpreter alone; the windows tree
	// holds it under bin/ with its libraries and the path file, the
	// build's own layout gone.
	if entries, err := os.ReadDir(filepath.Join(TreeDir(out, "linux/amd64"), "python", "bin")); err != nil || len(entries) != 1 || entries[0].Name() != "python3" {
		t.Errorf("the host's bin/: %v %v", entries, err)
	}
	winBin := filepath.Join(TreeDir(out, "windows/arm64"), "python", "bin")
	for _, f := range []string{"python3", "python313.dll", "python3.dll", "vcruntime140.dll"} {
		if _, err := os.Stat(filepath.Join(winBin, f)); err != nil {
			t.Errorf("the windows tree's bin/%s: %v", f, err)
		}
	}
	if pth, err := os.ReadFile(filepath.Join(winBin, "python3._pth")); err != nil || string(pth) != "../Lib\n../DLLs\n" {
		t.Errorf("the windows tree's path file: %q %v", pth, err)
	}
	for _, f := range []string{"python.exe", "pythonw.exe", "python313.dll"} {
		if _, err := os.Stat(filepath.Join(TreeDir(out, "windows/arm64"), "python", f)); err == nil {
			t.Errorf("the windows tree's %s left at the root", f)
		}
	}
	// uv and the host's interpreter are kept under the cache.
	if _, err := os.Stat(filepath.Join(toolCache, "uv", "0.12.22", "linux-amd64", sha256Of(uvTar), "uv")); err != nil {
		t.Errorf("uv in the cache: %v", err)
	}
	if _, err := os.Stat(hostPython); err != nil {
		t.Errorf("the host's interpreter in the cache: %v", err)
	}
	// An interpreter disagreeing with the published checksum is refused.
	c.Plugins["a/b"].Platforms = []string{"linux/arm64"}
	if err := Build(context.Background(), c, "a/b", "v1.0.0", []string{"linux/arm64"}, t.TempDir()); err == nil || !strings.Contains(err.Error(), "python-build-standalone publishes "+strings.Repeat("0", 64)) {
		t.Errorf("an interpreter disagreeing with the checksum: %v", err)
	}
	// A package whose console scripts name no entrypoint is refused.
	c.Plugins["a/b"].Platforms = platforms[:1]
	t.Setenv("FAKE_UV_NOENTRY", "other")
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "console scripts name no e") {
		t.Errorf("a package naming no entrypoint: %v", err)
	}
	t.Setenv("FAKE_UV_NOENTRY", "")
	// A uv disagreeing with the sha256 published beside it is refused.
	c.Toolchains["uv"] = "0.0.1"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "uv's release publishes") {
		t.Errorf("a uv disagreeing with its checksum: %v", err)
	}
	// A release whose checksums name no archive is refused.
	c.Toolchains["uv"], c.Toolchains["python"] = "0.12.22", "3.13.16+00000000"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), "SHA256SUMS names no archive") {
		t.Errorf("checksums naming no archive: %v", err)
	}
	// A checksum line of another shape is refused whole.
	c.Toolchains["python"] = "3.13.16+11111111"
	if err := Build(context.Background(), c, "a/b", "v1.0.0", platforms[:1], t.TempDir()); err == nil || !strings.Contains(err.Error(), `"deadbeef  cpython-x.tar.gz" is no sha256 and a name`) {
		t.Errorf("a checksum of another shape: %v", err)
	}
}

func TestPypiReleaseCutoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("User-Agent"), "pb-plugins") {
			http.Error(w, "missing user-agent", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/pkg/1.0.0/json":
			fmt.Fprint(w, `{"urls":[{"upload_time_iso_8601":""},{"upload_time_iso_8601":"2026-09-04T17:23:32.427553+02:00"},{"upload_time_iso_8601":"2026-09-04T15:23:30.096206Z"}]}`)
		case "/pkg/bad-json/json":
			fmt.Fprint(w, `{not-json`)
		case "/pkg/bad-time/json":
			fmt.Fprint(w, `{"urls":[{"upload_time_iso_8601":"not-a-timestamp"}]}`)
		case "/pkg/empty/json":
			fmt.Fprint(w, `{"urls":[{"upload_time_iso_8601":""}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	saved := endpoints.PyPI
	endpoints.PyPI = srv.URL
	defer func() { endpoints.PyPI = saved }()

	ctx := context.Background()
	got, err := pypiReleaseCutoff(ctx, "pkg", "1.0.0")
	if err != nil || got != "2026-09-04T16:23:32Z" {
		t.Fatalf("pypiReleaseCutoff = %q, %v; want 2026-09-04T16:23:32Z", got, err)
	}
	for _, ver := range []string{"missing", "bad-json", "bad-time", "empty"} {
		if _, err := pypiReleaseCutoff(ctx, "pkg", ver); err == nil {
			t.Errorf("expected error for %s, got nil", ver)
		}
	}
}

// The python recipes build on this host at the versions the catalog
// holds, bufbuild/py for every platform and the rest for the host
// (network: PyPI, python-build-standalone's and uv's releases). Runs
// where PBPLUGINS_LIVE is set.
func TestPythonKindLive(t *testing.T) {
	if os.Getenv("PBPLUGINS_LIVE") == "" {
		t.Skip("PBPLUGINS_LIVE unset")
	}
	c, err := catalog.Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	built := 0
	for _, name := range c.Names() {
		p := c.Plugins[name]
		if p.Kind != catalog.KindPython {
			continue
		}
		platforms := []string{Host()}
		if name == "bufbuild/py" {
			platforms = p.PlatformsOf()
		}
		for _, version := range p.Versions {
			out := t.TempDir()
			if err := Build(context.Background(), c, name, version, platforms, out); err != nil {
				t.Errorf("%s %s: %v", name, version, err)
				continue
			}
			for _, pl := range platforms {
				if fi, err := os.Stat(filepath.Join(TreeDir(out, pl), "python", "bin", "python3")); err != nil || fi.Size() == 0 {
					t.Errorf("%s %s %s: the interpreter: %v", name, version, pl, err)
				}
			}
			built++
		}
	}
	if built < 3 {
		t.Errorf("%d python plugin versions built, the catalog holding three at least", built)
	}
}
