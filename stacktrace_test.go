package sentry

import (
	"encoding/json"
	"errors"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func NewStacktraceForTest() *Stacktrace {
	return NewStacktrace()
}

type StacktraceTestHelper struct{}

func (StacktraceTestHelper) NewStacktrace() *Stacktrace {
	return NewStacktrace()
}

func BenchmarkNewStacktrace(b *testing.B) {
	for b.Loop() {
		Trace()
	}
}

func TestSplitQualifiedFunctionName(t *testing.T) {
	tests := []struct {
		in  string
		pkg string
		fun string
	}{
		{"", "", ""},
		{"runtime.Callers", "runtime", "Callers"},
		{"main.main.func1", "main", "main.func1"},
		{
			"github.com/getsentry/sentry-go.Init",
			"github.com/getsentry/sentry-go",
			"Init",
		},
		{
			"github.com/getsentry/sentry-go.(*Hub).Flush",
			"github.com/getsentry/sentry-go",
			"(*Hub).Flush",
		},
		{
			"github.com/getsentry/sentry-go.Test.func2.1.1",
			"github.com/getsentry/sentry-go",
			"Test.func2.1.1",
		},
		{
			"github.com/getsentry/confusing%2epkg%2ewith%2edots.Test.func1",
			"github.com/getsentry/confusing%2epkg%2ewith%2edots",
			"Test.func1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			pkg, fun := splitQualifiedFunctionName(tt.in)
			if diff := cmp.Diff(tt.pkg, pkg); diff != "" {
				t.Errorf("Package name mismatch (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tt.fun, fun); diff != "" {
				t.Errorf("Function name mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCreateFrames(t *testing.T) {
	tests := []struct {
		in  []runtime.Frame
		out []Frame
	}{
		// sanity check
		{},
		// filter out go internals and SDK internals; "sentry-go_test" is
		// considered outside of the SDK and thus included (useful for testing)
		{
			in: []runtime.Frame{
				{
					Function: "runtime.goexit",
					File:     "/goroot/src/runtime/asm_amd64.s",
				},
				{
					Function: "testing.tRunner",
					File:     "/goroot/src/testing/testing.go",
				},
				{
					Function: "github.com/getsentry/sentry-go_test.TestNewStacktrace.func1",
					File:     "/somewhere/sentry/sentry-go/stacktrace_external_test.go",
				},
				{
					Function: "github.com/getsentry/sentry-go.StacktraceTestHelper.NewStacktrace",
					File:     "/somewhere/sentry/sentry-go/stacktrace_test.go",
				},
				{
					Function: "github.com/getsentry/sentry-go.NewStacktrace",
					File:     "/somewhere/sentry/sentry-go/stacktrace.go",
				},
			},
			out: []Frame{
				{
					Function: "TestNewStacktrace.func1",
					Module:   "github.com/getsentry/sentry-go_test",
					AbsPath:  "/somewhere/sentry/sentry-go/stacktrace_external_test.go",
					InApp:    true,
				},
			},
		},
		// filter out integrations; SDK subpackages
		{
			in: []runtime.Frame{
				{
					Function: "github.com/getsentry/sentry-go/http/integration.Example.Integration",
					File:     "/somewhere/sentry/sentry-go/http/integration/integration.go",
				},
				{
					Function: "github.com/getsentry/sentry-go/http.(*Handler).Handle",
					File:     "/somewhere/sentry/sentry-go/http/sentryhttp.go",
				},
				{
					Function: "main.main",
					File:     "/somewhere/example.com/pkg/main.go",
				},
			},
			out: []Frame{
				{
					Function: "main",
					Module:   "main",
					AbsPath:  "/somewhere/example.com/pkg/main.go",
					InApp:    true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run("", func(t *testing.T) {
			got := createFrames(tt.in)
			if diff := cmp.Diff(tt.out, got); diff != "" {
				t.Errorf("filterFrames() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestExtractXErrorsPC(t *testing.T) {
	// This ensures that extractXErrorsPC does not break code that doesn't use
	// golang.org/x/xerrors. For tests that check that it works on the
	// appropriate type of errors, see stacktrace_external_test.go.
	if got := extractXErrorsPC(errors.New("test")); got != nil {
		t.Errorf("got %#v, want nil", got)
	}
}

func TestEventWithExceptionStacktraceMarshalJSON(t *testing.T) {
	event := NewEvent()
	event.Exception = []Exception{
		{
			Stacktrace: &Stacktrace{
				Frames: []Frame{
					{
						Function:    "gofunc",
						Symbol:      "gosym",
						Module:      "gopkg/gopath",
						Filename:    "foo.go",
						AbsPath:     "/something/foo.go",
						Lineno:      35,
						Colno:       72,
						PreContext:  []string{"pre", "context"},
						ContextLine: "contextline",
						PostContext: []string{"post", "context"},
						InApp:       true,
						Vars: map[string]any{
							"foostr": "bar",
							"fooint": 25,
						},
					},
					{
						Symbol:          "nativesym",
						Package:         "my.dylib",
						InstructionAddr: "0xabcd0010",
						AddrMode:        "abs",
						SymbolAddr:      "0xabcd0000",
						ImageAddr:       "0xabc00000",
						Platform:        "native",
						StackStart:      false,
					},
				},
			},
		},
	}

	got, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"sdk":{},"user":{},` +
		`"exception":[{"stacktrace":{"frames":[` +
		`{"function":"gofunc",` +
		`"symbol":"gosym",` +
		`"module":"gopkg/gopath",` +
		`"filename":"foo.go",` +
		`"abs_path":"/something/foo.go",` +
		`"lineno":35,` +
		`"colno":72,` +
		`"pre_context":["pre","context"],` +
		`"context_line":"contextline",` +
		`"post_context":["post","context"],` +
		`"in_app":true,` +
		`"vars":{"fooint":25,"foostr":"bar"}` +
		`},{` +
		`"symbol":"nativesym",` +
		`"in_app":false,` +
		`"package":"my.dylib",` +
		`"instruction_addr":"0xabcd0010",` +
		`"addr_mode":"abs",` +
		`"symbol_addr":"0xabcd0000",` +
		`"image_addr":"0xabc00000",` +
		`"platform":"native"` +
		`}]}}]}`

	if diff := cmp.Diff(want, string(got)); diff != "" {
		t.Errorf("Event mismatch (-want +got):\n%s", diff)
	}
}

func TestFilterCompilerGeneratedSymbols(t *testing.T) {
	tests := []struct {
		symbol              string
		expectedPackageName string
	}{
		{"type:.eq.[9]debug/elf.intName", ""},
		{"type:.hash.debug/elf.ProgHeader", ""},
		{"type:.eq.runtime._panic", ""},
		{"type:.hash.struct { runtime.gList; runtime.n int32 }", ""},
		{"go:(*struct { sync.Mutex; math/big.table [64]math/big", ""},
		{"go.uber.org/zap/buffer.(*Buffer).AppendString", "go.uber.org/zap/buffer"},
	}

	for _, tt := range tests {
		t.Run(tt.symbol, func(t *testing.T) {
			packageName := packageName(tt.symbol)
			if diff := cmp.Diff(tt.expectedPackageName, packageName); diff != "" {
				t.Errorf("Package name mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func Test_cleanupFunctionNamePrefix(t *testing.T) {
	cases := map[string]struct {
		f    []Frame
		want []Frame
	}{
		"SimpleCase": {
			f: []Frame{
				{Function: "main.main"},
				{Function: "main.main.func1"},
			},
			want: []Frame{
				{Function: "main.main"},
				{Function: "func1"},
			},
		},
		"MultipleLevels": {
			f: []Frame{
				{Function: "main.main"},
				{Function: "main.main.func1"},
				{Function: "main.main.func1.func2"},
			},
			want: []Frame{
				{Function: "main.main"},
				{Function: "func1"},
				{Function: "func2"},
			},
		},
		"PrefixWithRun": {
			f: []Frame{
				{Function: "Run.main"},
				{Function: "Run.main.func1"},
			},
			want: []Frame{
				{Function: "Run.main"},
				{Function: "func1"},
			},
		},
		"NoPrefixMatch": {
			f: []Frame{
				{Function: "main.main"},
				{Function: "main.handler"},
			},
			want: []Frame{
				{Function: "main.main"},
				{Function: "main.handler"},
			},
		},
		"SingleFrame": {
			f: []Frame{
				{Function: "main.main"},
			},
			want: []Frame{
				{Function: "main.main"},
			},
		},
		"ComplexPrefix": {
			f: []Frame{
				{Function: "app.package.Run"},
				{Function: "app.package.Run.Logger.func1"},
			},
			want: []Frame{
				{Function: "app.package.Run"},
				{Function: "Logger.func1"},
			},
		},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			got := cleanupFunctionNamePrefix(tt.f)
			assertEqual(t, got, tt.want)
		})
	}
}

func TestSetInAppFrameTrimpath(t *testing.T) {
	origGoRoot := goRoot
	t.Cleanup(func() {
		goRoot = origGoRoot
	})

	tests := map[string]struct {
		root  string
		frame Frame
		want  bool
	}{
		"empty goRoot marks app module in-app": {
			root: "",
			frame: Frame{
				Module:  "github.com/example/app",
				AbsPath: "github.com/example/app/main.go",
			},
			want: true,
		},
		"empty goRoot marks main in-app": {
			root: "",
			frame: Frame{
				Module:  "main",
				AbsPath: "main.go",
			},
			want: true,
		},
		"empty goRoot marks third-party module in-app": {
			root: "",
			frame: Frame{
				Module:  "github.com/pkg/errors",
				AbsPath: "github.com/pkg/errors/errors.go",
			},
			want: true,
		},
		"empty goRoot excludes stdlib": {
			root: "",
			frame: Frame{
				Module:  "net/http",
				AbsPath: "net/http/server.go",
			},
			want: false,
		},
		"non-empty goRoot excludes trimpath stdlib": {
			root: "/usr/local/go",
			frame: Frame{
				Module:  "net/http",
				AbsPath: "net/http/server.go",
			},
			want: false,
		},
		"non-empty goRoot excludes GOROOT prefix": {
			root: "/usr/local/go",
			frame: Frame{
				Module:  "net/http",
				AbsPath: "/usr/local/go/src/net/http/server.go",
			},
			want: false,
		},
		"empty goRoot excludes vendor": {
			root: "",
			frame: Frame{
				Module:  "github.com/example/app/vendor/pkg",
				AbsPath: "github.com/example/app/vendor/pkg/file.go",
			},
			want: false,
		},
		"empty goRoot excludes third_party": {
			root: "",
			frame: Frame{
				Module:  "github.com/example/app/third_party/pkg",
				AbsPath: "github.com/example/app/third_party/pkg/file.go",
			},
			want: false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			goRoot = tt.root
			frame := tt.frame
			setInAppFrame(&frame)
			if diff := cmp.Diff(tt.want, frame.InApp); diff != "" {
				t.Errorf("InApp mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSetInAppFrameWithInfo(t *testing.T) {
	dotlessBI := buildModuleInfo{
		available:      true,
		mainPath:       "myapp",
		nonDotDepPaths: []string{"internaldep"},
	}

	tests := map[string]struct {
		root  string
		bi    buildModuleInfo
		frame Frame
		want  bool
	}{
		"dotless main module root": {
			root:  "",
			bi:    dotlessBI,
			frame: Frame{Module: "myapp", AbsPath: "myapp/app.go"},
			want:  true,
		},
		"dotless main module subpackage": {
			root:  "",
			bi:    dotlessBI,
			frame: Frame{Module: "myapp/handler", AbsPath: "myapp/handler/api.go"},
			want:  true,
		},
		"dotless main module test package": {
			root:  "",
			bi:    dotlessBI,
			frame: Frame{Module: "myapp_test", AbsPath: "myapp/app_test.go"},
			want:  true,
		},
		"dotless dependency module": {
			root:  "",
			bi:    dotlessBI,
			frame: Frame{Module: "internaldep/sub", AbsPath: "internaldep/sub/file.go"},
			want:  true,
		},
		"dotless prefix mismatch is stdlib": {
			root:  "",
			bi:    dotlessBI,
			frame: Frame{Module: "myapp2", AbsPath: "myapp2/file.go"},
			want:  false,
		},
		"stdlib internal package": {
			root:  "/usr/local/go",
			bi:    dotlessBI,
			frame: Frame{Module: "internal/poll", AbsPath: "internal/poll/fd.go"},
			want:  false,
		},
		"unavailable build info keeps non-goroot app in-app": {
			root:  "",
			bi:    buildModuleInfo{},
			frame: Frame{Module: "main", AbsPath: "main.go"},
			want:  true,
		},
		"unavailable build info respects GOROOT prefix": {
			root:  "/usr/local/go",
			bi:    buildModuleInfo{},
			frame: Frame{Module: "net/http", AbsPath: "/usr/local/go/src/net/http/server.go"},
			want:  false,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			frame := tt.frame
			setInAppFrameWithInfo(&frame, tt.root, tt.bi)
			if diff := cmp.Diff(tt.want, frame.InApp); diff != "" {
				t.Errorf("InApp mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
