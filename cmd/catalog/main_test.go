package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/greatliontech/pb-plugins/internal/pipeline"
)

func TestPlanPluginsFlag(t *testing.T) {
	var buf bytes.Buffer
	if err := runTo(context.Background(), []string{"plan", "--catalog", "../..", "--all", "--plugins", "protocolbuffers/cpp,grpc/web", "--json"}, &buf); err != nil {
		t.Fatalf("plan --all --plugins valid: %v", err)
	}
	var got pipeline.Plan
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal plan JSON: %v\nraw: %s", err, buf.String())
	}
	if !got.Any {
		t.Fatal("expected plan.Any == true")
	}
	if len(got.Cross.Include) != 0 {
		t.Fatalf("cross = %+v, want empty", got.Cross.Include)
	}
	if len(got.Builds.Include) != 2 || got.Builds.Include[0].Plugin != "grpc/web" || got.Builds.Include[1].Plugin != "protocolbuffers/cpp" {
		t.Fatalf("builds = %+v, want [grpc/web, protocolbuffers/cpp] in catalog order", got.Builds.Include)
	}
	if len(got.Trees.Include) != 10 {
		t.Fatalf("trees count = %d, want 10 (5 platforms each for grpc/web and protocolbuffers/cpp)", len(got.Trees.Include))
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "trailing comma",
			args:    []string{"plan", "--catalog", "../..", "--all", "--plugins", "grpc/web,"},
			wantErr: "empty plugin name",
		},
		{
			name:    "whitespace only",
			args:    []string{"plan", "--catalog", "../..", "--all", "--plugins", " "},
			wantErr: "empty plugin name",
		},
		{
			name:    "unknown plugin",
			args:    []string{"plan", "--catalog", "../..", "--all", "--plugins", "does/not-exist"},
			wantErr: "unknown plugin",
		},
		{
			name:    "unexpected positional arg",
			args:    []string{"plan", "--catalog", "../..", "--all", "--plugins", "grpc/web", "protocolbuffers/cpp"},
			wantErr: "no positional arguments",
		},
	} {
		buf.Reset()
		err := runTo(context.Background(), tc.args, &buf)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestCLIFlagIsolationAndParsing(t *testing.T) {
	var buf bytes.Buffer

	// No command lists all 9 subcommands.
	err := runTo(context.Background(), nil, &buf)
	if err == nil {
		t.Fatal("empty args succeeded")
	}
	for _, sub := range []string{"check", "plan", "tree", "publish", "bump", "toolchain", "target", "sdk", "jdk"} {
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("missing subcommand %q in usage error %q", sub, err.Error())
		}
	}

	// Subcommand toolchain queries bun and node pins cleanly (including after --).
	buf.Reset()
	if err := runTo(context.Background(), []string{"toolchain", "--catalog", "../..", "--", "bun"}, &buf); err != nil {
		t.Fatalf("toolchain -- bun: %v", err)
	}
	if got := strings.TrimSpace(buf.String()); got == "" {
		t.Fatal("toolchain bun printed empty string")
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"unknown command", []string{"bogus"}, `unknown command "bogus"`},
		{"check rejects foreign flag", []string{"check", "--catalog", "../..", "--force"}, "flag provided but not defined"},
		{"bump rejects foreign flag", []string{"bump", "--catalog", "../..", "--all"}, "flag provided but not defined"},
		{"plan rejects foreign flag", []string{"plan", "--catalog", "../..", "--force"}, "flag provided but not defined"},
		{"tree rejects foreign flag", []string{"tree", "--catalog", "../..", "--json"}, "flag provided but not defined"},
		{"toolchain rejects foreign flag", []string{"toolchain", "--catalog", "../..", "--all", "bun"}, "flag provided but not defined"},
		{"check rejects positional arg", []string{"check", "--catalog", "../..", "extra"}, "check takes no positional arguments"},
		{"bump rejects positional arg", []string{"bump", "--catalog", "../..", "extra"}, "bump takes no positional arguments"},
		{"double-dash stops flag parsing on check", []string{"check", "--catalog", "../..", "--", "--force"}, "check takes no positional arguments: [--force]"},
		{"double-dash stops flag parsing on plan", []string{"plan", "--catalog", "../..", "--", "--all"}, "no positional arguments"},
		{"double-dash consumed as flag value", []string{"plan", "--catalog", "../..", "--plugins", "--"}, `unknown plugin "--"`},
	} {
		buf.Reset()
		err := runTo(context.Background(), tc.args, &buf)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: got %v, want substring %q", tc.name, err, tc.wantErr)
		}
	}
}
