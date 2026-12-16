package sentry_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const inAppProgram = `package main

import (
	"encoding/json"
	"os"
	"sync"

	"example.com/app/pkg"
	"example.com/local"
	"example.com/workspace"
	"github.com/getsentry/sentry-go"
	"github.com/google/go-cmp/cmp"
)

func main() {
	pkg.Call(func() {
		local.Call(func() {
			workspace.Call(func() {
				new(sync.Once).Do(func() {
					cmp.Equal(0, 0, cmp.FilterPath(printInApp, cmp.Ignore()))
				})
			})
		})
	})
}

func printInApp(cmp.Path) bool {
	inApp := map[string]bool{}
	for _, frame := range sentry.NewStacktrace().Frames {
		inApp[frame.Module] = frame.InApp
	}
	if err := json.NewEncoder(os.Stdout).Encode(inApp); err != nil {
		panic(err)
	}
	return true
}
`

// Build standalone binaries across Go build modes because a go test binary's
// module metadata, stack layout, and GOROOT environment differ from deployed apps.
func TestStacktraceApplicationBinary(t *testing.T) {
	t.Parallel()

	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	goMod, err := os.ReadFile("go.mod")
	if err != nil {
		t.Fatal(err)
	}
	goSum, err := os.ReadFile("go.sum")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	for name, content := range map[string]string{
		// Starting from the SDK's go.mod keeps the Go and dependency versions in sync.
		"go.mod": strings.Replace(string(goMod), "module github.com/getsentry/sentry-go", "module example.com/app", 1) + `
require (
	example.com/local v0.0.0
	github.com/getsentry/sentry-go v0.0.0
)

replace (
	example.com/local => ./local
	github.com/getsentry/sentry-go => ` + strconv.Quote(root) + `
)
`,
		"go.sum":                 string(goSum),
		"main.go":                inAppProgram,
		"pkg/pkg.go":             "package pkg\n\nfunc Call(f func()) { f() }\n",
		"local/go.mod":           "module example.com/local\n",
		"local/local.go":         "package local\n\nfunc Call(f func()) { f() }\n",
		"workspace/go.mod":       "module example.com/workspace\n",
		"workspace/workspace.go": "package workspace\n\nfunc Call(f func()) { f() }\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	runGo := func(t *testing.T, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOFLAGS=", "GOROOT=", "GOWORK=")
		cmd.Stderr = t.Output()
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go %s: %v", strings.Join(args, " "), err)
		}
		return out
	}
	runGo(t, "work", "init", ".", "./workspace")

	tests := map[string]struct {
		args           []string
		wantApp        bool
		wantDependency bool
	}{
		"plain":                       {args: []string{"."}, wantApp: true, wantDependency: true},
		"trimpath":                    {args: []string{"-trimpath", "."}, wantApp: true},
		"trimpath single file":        {args: []string{"-trimpath", "main.go"}, wantApp: true},
		"trimpath without build info": {args: []string{"-trimpath", "-ldflags=-X=runtime.modinfo=", "."}},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var got map[string]bool
			if err := json.Unmarshal(runGo(t, append([]string{"run"}, tt.args...)...), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{
				"main":                         tt.wantApp,
				"example.com/app/pkg":          tt.wantApp,
				"example.com/local":            tt.wantApp,
				"example.com/workspace":        tt.wantApp,
				"github.com/google/go-cmp/cmp": tt.wantDependency,
				"sync":                         false,
			}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("InApp by module mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
