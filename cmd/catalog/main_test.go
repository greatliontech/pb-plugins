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
