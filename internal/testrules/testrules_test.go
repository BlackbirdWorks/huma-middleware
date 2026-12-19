package testrules_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/huma-middleware/internal/testrules"
)

const (
	srcClient = "package p\n\ntype Client struct{}\n\nfunc (Client) Close() {}\n" +
		"\nfunc Client_Close() {}\n\nfunc New() {}\n"
	srcDotImport = "package p_test\n\nimport . \"testing\"\n\nfunc TestNew(tb *T) {\n\ttb.Parallel()\n" +
		"\tfor range 1 {\n\t\ttb.Run(\"x\", nil)\n\t}\n}\n"
	srcOtherT = testHead + "func TestNew(t *testing.T) {\n\tvar f *testing.T\n\tf.Parallel()\n" +
		"\tfor range 1 {\n\t\tf.Run(\"x\", nil)\n\t}\n}\n"
	badGo       = "package"
	whyParallel = "p_test.go: TestNew: does not call t.Parallel() and is not listed as serial"
	whyTable    = "p_test.go: TestNew: not a table test: no range loop whose body calls t.Run"
)

// renamedHelper is a file of the testhelpers tree with a renamed import: allowed there.
const renamedHelper = "package h_test\n\nimport ht \"net/http/httptest\"\n\nfunc helper() { _ = ht.NewRecorder() }\n"

const serverKey = "p_test.go:httptest.NewServer"

const (
	srcName    = "p.go"
	testName   = "p_test.go"
	srcNew     = "package p\n\nfunc New() {}\n"
	testHead   = "package p_test\n\nimport \"testing\"\n\n"
	tableBody  = "\tfor range 1 {\n\t\tt.Run(\"x\", nil)\n\t}\n}\n"
	passTest   = testHead + "func TestNew(t *testing.T) {\n\tt.Parallel()\n" + tableBody
	serialTest = testHead + "func TestNew(t *testing.T) {\n" + tableBody
)

const (
	reasonAllocs = "AllocsPerRun panics in parallel tests"
	reasonLogger = "sets the process wide default logger"
	reasonTotal  = "the allocations of the middleware as a whole, pinned in one serial test"
)

// repoRules are the allow-lists of this repository, each entry with its reason.
func repoRules() testrules.Rules {
	serial := map[string]string{
		"middleware/logging/options_test.go:TestWithLogger":      reasonLogger,
		"middleware/accesslog/options_test.go:TestWithLogger":    reasonLogger,
		"middleware/tracing/options_test.go:TestWithLogger":      reasonLogger,
		"middleware/tracing/options_test.go:TestWithPropagators": "sets the process wide propagator",
	}
	names := map[string]string{
		"middleware/tracing:TestDifferential": "one corpus through Handler and through the otelhttp handler it replaced: every span and metric equal",
		"middleware:TestStack":        "cross-package: the handlers stacked in front of one router",
		"middleware:TestInterfaces":   "cross-package: Flush, deadline, ReadFrom, Hijack through each wrapper",
		"middleware:TestLogs":         "cross-package: request logger and access log together, both orders",
		"middleware:TestCombined":     "cross-package: every middleware in one chain",
		"middleware:TestOrders":       "cross-package: metrics, access log, compression, etag in each order",
		"middleware:TestNewContext":   "cross-package: every middleware on a logging.NewContext context",
		"middleware:TestAborts":       "cross-package: panic after hijack, client that goes away",
		"middleware:TestChainEquiv":   "cross-package: the full server chain, every record, span and metric as before",
		"middleware:TestSlots":        "cross-package: the slots of the request state of logging, one user each",
		"middleware:TestReadme":       "cross-package: the README snippets mirror the compiled examples",
		"middleware:TestCORSChain":    "cross-package: CORS and nosniff with recovery, etag, compression, metrics",
		"middleware:TestCommit":       "cross-package: every way of committing headers, real server",
		"middleware:TestCommitEarly":  "cross-package: 103 then the final response over both protocols",
		"middleware:TestCommitHijack": "cross-package: hijack through the wrappers, none on HTTP/2",
		"middleware:TestCommitIfaces": "cross-package: optional interfaces of the writer, bare and wrapped",
		"middleware:TestCommitPanics": "cross-package: recovered panic with the recovery on either side",
		"middleware:TestCommitStacks": "cross-package: the chain in three orders through a real server",

		"middleware:TestAuditRecoveryWrappers": "cross-package: each wrapper of the library inside and outside recovery",
		"middleware:TestAuditStarted":          "cross-package: an operation that sends nothing does not start the response",
		"middleware:TestAuditSharedState":      "cross-package: 1000 requests, no value shared between responses",
		"middleware:TestAuditSharedStateHuma":  "cross-package: the same on the huma chain with the compressor",

		"middleware:TestWrapperProtocols":    "cross-package: interfaces, flush and deadlines of every wrapper",
		"middleware:TestWrapperTruth":        "cross-package: status and size recorded, recovery on either side",
		"middleware:TestWrapperHostileInput": "cross-package: control bytes in the access log fields",
		"middleware:TestWrapperPanicHeaders": "cross-package: metrics, CORS and nosniff around a recovered panic",
		"middleware:TestWrapperHumaStream":   "cross-package: a flushed gzip stream through the huma forms of the wrappers",
	}
	all := []string{
		"accesslog",
		"cleanpath",
		"compression",
		"etag",
		"logging",
		"metrics",
		"recovery",
		"tracing",
		"cors",
		"nosniff",
	}
	for _, pkg := range all {
		names["middleware/"+pkg+":TestAllocs"] = reasonTotal
	}
	serial["middleware/cleanpath/cleanpath_test.go:TestAllocs"] = reasonAllocs
	for _, pkg := range []string{
		"accesslog", "compression", "cors", "etag", "logging", "metrics", "nosniff", "recovery", "tracing",
	} {
		serial["middleware/"+pkg+"/allocs_test.go:TestAllocs"] = reasonAllocs
	}

	servers := map[string]string{
		"middleware/recovery/example_test.go:httptest.NewServer": "an Example has no testing.TB for the helper; it shows " +
			"the hijack on a real connection",
	}

	const viaWrap = "an optional method of the wrapper, the rows of TestCtxSlot_Wrap and TestSlot_Wrap call it"
	untested := map[string]string{}
	for _, m := range []string{
		"Context_AppendHeader", "Context_BodyWriter", "Context_SetHeader", "Context_SetStatus", "Context_WithContext",
		"CtxSlot_Finish", "Slot_Finish",
	} {
		untested["internal/commitwriter:"+m] = viaWrap
	}

	return testrules.Rules{Serial: serial, Names: names, Servers: servers, Untested: untested}
}

type checkCase struct {
	files   map[string]string
	rules   testrules.Rules
	name    string
	want    []string
	repo    bool
	wantErr bool
	missing bool
}

// styleCases are the cases of the table and parallel rules.
func styleCases() []checkCase {
	return []checkCase{
		{
			name:  "violations come sorted",
			files: map[string]string{srcName: srcNew, testName: testHead + "func TestNew(t *testing.T) {}\n"},
			want: []string{
				whyParallel,
				whyTable,
			},
		},
		{name: "this repository", repo: true, rules: repoRules()},
		{name: "a directory that is missing", files: map[string]string{"": ""}, wantErr: true, missing: true},
		{
			name: "hidden and generated directories are skipped",
			files: map[string]string{srcName: srcNew, testName: passTest, ".git/x.go": badGo, "bin/y.go": badGo,
				"coverage/z.go": badGo, "notes.txt": "not go"},
		},
		{
			name: "receivers of every shape",
			files: map[string]string{
				srcName: "package p\n\nfunc New() {}\n\ntype G[T any] struct{}\n\ntype H[K, V any] struct{}\n\n" +
					"type V struct{}\n\nfunc (*G[T]) Do() {}\n\nfunc (H[K, V]) Do() {}\n\nfunc (V) Do() {}\n\nfunc (v (V)) Go() {}\n",
				testName: passTest + "\n" + namedFunc(
					"TestG_Do",
				) + "\n" + namedFunc(
					"TestH_Do",
				) + "\n" + namedFunc(
					"TestV_Do",
				) +
					"\n" + namedFunc(
					"TestV_Go",
				),
			},
		},
		{
			name: "functions that are not tests",
			files: map[string]string{srcName: srcNew, testName: passTest + "\nfunc TestNoParams() {}\n\n" +
				"func TestValue(t testing.T) {}\n\nfunc TestBench(b *testing.B) {}\n\nfunc TestPlain(t *int) {}\n\n" +
				"func TestMain(m *testing.M) {}\n"},
		},
		{name: "a file that does not parse", files: map[string]string{srcName: badGo}, wantErr: true},
		{name: "clean", files: map[string]string{srcName: srcNew, testName: passTest}},
		{
			name: "not a table",
			files: map[string]string{
				srcName:  srcNew,
				testName: testHead + "func TestNew(t *testing.T) { t.Parallel() }\n",
			},
			want: []string{whyTable},
		},
	}
}

// symbolCases are the cases of the name and exported function rules, and of the walk.
func symbolCases() []checkCase {
	return []checkCase{
		{
			name:  "serial and listed",
			files: map[string]string{srcName: srcNew, testName: serialTest},
			rules: testrules.Rules{Serial: map[string]string{"p_test.go:TestNew": "global state"}},
		},
		{
			name:  "serial and not listed",
			files: map[string]string{srcName: srcNew, testName: serialTest},
			want:  []string{whyParallel},
		},
		{
			name:  "a name that is no symbol",
			files: map[string]string{srcName: srcNew, testName: passTest + "\n" + namedFunc("TestEverythingWorks")},
			want: []string{
				"p_test.go: TestEverythingWorks: not the name of an exported symbol of the package (TestNew, TestType_Method)",
			},
		},
		{
			name:  "a name that is listed",
			files: map[string]string{srcName: srcNew, testName: passTest + "\n" + namedFunc("TestStack")},
			rules: testrules.Rules{Names: map[string]string{".:TestStack": "cross-package"}},
		},
		{
			name: "an exported method without a test",
			files: map[string]string{
				srcName:  "package p\n\ntype T struct{}\n\nfunc (*T) Do() {}\n\nfunc New() {}\n",
				testName: passTest,
			},
			want: []string{".: T_Do: exported function or method without a Test function of that name"},
		},
		{
			name: "an unexported method is not asked for",
			files: map[string]string{
				srcName:  "package p\n\ntype T struct{}\n\nfunc (*T) do() {}\n\nfunc New() {}\n",
				testName: passTest,
			},
		},
		{
			name: "an internal test may name an unexported symbol",
			files: map[string]string{
				srcName: srcNew + "\nfunc helper() {}\n", testName: passTest,
				"i_test.go": "package p\n\nimport \"testing\"\n\n" + namedFunc("TestHelper"),
			},
		},
		{
			name: "test support needs no test per exported function",
			files: map[string]string{
				srcName: srcNew, testName: passTest,
				"testhelpers/h/h.go": "package h\n\nfunc Start() {}\n",
			},
		},
		{
			name:  "an allow-list entry that matches nothing",
			files: map[string]string{srcName: srcNew, testName: passTest},
			rules: testrules.Rules{Untested: map[string]string{".:Gone": "left over"}},
			want:  []string{"allow-list: .:Gone: the untested entry matches nothing: remove it"},
		},
		{
			name:  "a listed untested function",
			files: map[string]string{srcName: srcNew + "\nfunc Extra() {}\n", testName: passTest},
			rules: testrules.Rules{Untested: map[string]string{".:Extra": "trivial"}},
		},
	}
}

// shapeCases are the cases of what the checker reads: which directories, which functions, which parameters.
func shapeCases() []checkCase {
	return []checkCase{
		{
			name:  "testdata is skipped",
			files: map[string]string{srcName: srcNew, testName: passTest, "testdata/broken.go": badGo},
		},
		{
			name: "a function and a method with one test name",
			files: map[string]string{
				srcName:  srcClient,
				testName: passTest + "\n" + namedFunc("TestClient_Close"),
			},
			want: []string{
				".: Client_Close: ambiguous: a function and a method (or two methods) map to the same test name",
			},
		},
		{
			name:  "an entry without a reason",
			files: map[string]string{srcName: srcNew + "\nfunc Extra() {}\n", testName: passTest},
			rules: testrules.Rules{Untested: map[string]string{".:Extra": " "}},
			want:  []string{"allow-list: .:Extra: the untested entry has no reason"},
		},
		{
			name:  "a lower case letter after Test is no test",
			files: map[string]string{srcName: srcNew, testName: passTest + "\nfunc Testfixture(t *testing.T) {}\n"},
		},
		{
			name: "a dot-imported T and another parameter name",
			files: map[string]string{
				srcName:  srcNew,
				testName: srcDotImport,
			},
		},
		{
			name: "run and parallel on something else than the test parameter",
			files: map[string]string{
				srcName:  srcNew,
				testName: srcOtherT,
			},
			want: []string{
				whyParallel,
				whyTable,
			},
		},
		{
			name:  "a blank parameter cannot run anything",
			files: map[string]string{srcName: srcNew, testName: testHead + "func TestNew(_ *testing.T) {}\n"},
			want: []string{
				whyParallel,
				whyTable,
			},
		},
		{
			name: "a parameter of another type",
			files: map[string]string{
				srcName:  srcNew,
				testName: passTest + "\nfunc TestOther(t *int) {}\n\nfunc TestSlice(t *[]int) {}\n",
			},
		},
	}
}

// withImport is a test file that imports testing and imp, and has the passing table test and a helper with body.
func withImport(imp, body string) string {
	return "package p_test\n\nimport (\n\t\"testing\"\n\t" + imp + "\n)\n\n" +
		strings.TrimPrefix(passTest, testHead) + "\nfunc helper() {\n\t" + body + "\n}\n"
}

// importCases are the cases of the rule that a guarded package is imported under its own name.
func importCases() []checkCase {
	const (
		httptestPath = "net/http/httptest"
		serverCall   = "_ = httptest.NewServer(nil)"
		whyHow       = ": imported %s: import it as %s, so that the rule against test servers can see its calls"
	)

	why := func(path, how, name string) string {
		return "p_test.go: import " + path + fmt.Sprintf(whyHow, how, name)
	}

	return []checkCase{
		{
			name: "alias of httptest",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("ht \""+httptestPath+"\"", "_ = ht.NewServer(nil)"),
			},
			want: []string{why(httptestPath, "under the name ht", "httptest")},
		},
		{
			name: "dot import of httptest",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport(". \""+httptestPath+"\"", "_ = NewServer(nil)"),
			},
			want: []string{why(httptestPath, "with a dot", "httptest")},
		},
		{
			name: "alias of net",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("nn \"net\"", "_, _ = nn.Listen(\"tcp\", \"\")"),
			},
			want: []string{why("net", "under the name nn", "net")},
		},
		{
			name: "dot import of net",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport(". \"net\"", "_, _ = Listen(\"tcp\", \"\")"),
			},
			want: []string{why("net", "with a dot", "net")},
		},
		{
			name: "blank import",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("_ \""+httptestPath+"\"", "_ = 0"),
			},
		},
		{
			name: "the package name as the alias",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("httptest \""+httptestPath+"\"", "_ = httptest.NewRecorder()"),
			},
		},
		{
			name: "plain import and a server call",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("\""+httptestPath+"\"", serverCall),
			},
			want: []string{
				"p_test.go: httptest.NewServer: starts a server or listens itself: use testhelpers/httpserver",
			},
		},
		{
			name: "plain import and no server call",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("\""+httptestPath+"\"", "_ = httptest.NewRecorder()"),
			},
		},
		{
			name: "the testhelpers tree may rename the import",
			files: map[string]string{
				srcName:                   srcNew,
				testName:                  passTest,
				"testhelpers/h/h_test.go": renamedHelper,
			},
		},
	}
}

// spelledImportCases are the cases of imports whose path is a Go string literal that is not the plain quoted path.
func spelledImportCases() []checkCase {
	const (
		httptestPath = "net/http/httptest"
		serverCall   = "_ = httptest.NewServer(nil)"
		why          = "p_test.go: import " + httptestPath + ": imported under the name ht: import it as httptest, " +
			"so that the rule against test servers can see its calls"
	)

	return []checkCase{
		{
			name: "alias of an escaped httptest path",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport(`ht "\x6eet/http/httptest"`, "_ = ht.NewServer(nil)"),
			},
			want: []string{why},
		},
		{
			name: "alias of a raw string httptest path",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport("ht `"+httptestPath+"`", "_ = ht.NewServer(nil)"),
			},
			want: []string{why},
		},
		{
			name: "plain escaped import and a server call",
			files: map[string]string{
				srcName:  srcNew,
				testName: withImport(`"\x6eet/http/httptest"`, serverCall),
			},
			want: []string{
				"p_test.go: httptest.NewServer: starts a server or listens itself: use testhelpers/httpserver",
			},
		},
	}
}

// serverCases are the cases of the rule that test servers live in testhelpers.
func serverCases() []checkCase {
	const why = ": starts a server or listens itself: use testhelpers/httpserver"

	use := func(call string) string {
		return passTest + "\nfunc helper() {\n\t_ = " + call + "\n}\n"
	}

	return []checkCase{
		{
			name:  "new server",
			files: map[string]string{srcName: srcNew, testName: use("httptest.NewServer(nil)")},
			want:  []string{"p_test.go: httptest.NewServer" + why},
		},
		{
			name:  "new unstarted server",
			files: map[string]string{srcName: srcNew, testName: use("httptest.NewUnstartedServer(nil)")},
			want:  []string{"p_test.go: httptest.NewUnstartedServer" + why},
		},
		{
			name:  "new tls server",
			files: map[string]string{srcName: srcNew, testName: use("httptest.NewTLSServer(nil)")},
			want:  []string{"p_test.go: httptest.NewTLSServer" + why},
		},
		{
			name:  "listen",
			files: map[string]string{srcName: srcNew, testName: use("net.Listen(\"tcp\", \"\")")},
			want:  []string{"p_test.go: net.Listen" + why},
		},
		{
			name:  "listen tcp",
			files: map[string]string{srcName: srcNew, testName: use("net.ListenTCP(\"tcp\", nil)")},
			want:  []string{"p_test.go: net.ListenTCP" + why},
		},
		{
			name:  "a method of that name and a recorder are no server",
			files: map[string]string{srcName: srcNew, testName: use("srv.Listen() + httptest.NewRecorder()")},
		},
		{
			name:  "a file with a reason",
			files: map[string]string{srcName: srcNew, testName: use("httptest.NewServer(nil)")},
			rules: testrules.Rules{Servers: map[string]string{serverKey: "an example has no testing.TB"}},
		},
		{
			name:  "an entry without a reason",
			files: map[string]string{srcName: srcNew, testName: use("httptest.NewServer(nil)")},
			rules: testrules.Rules{Servers: map[string]string{serverKey: " "}},
			want:  []string{"allow-list: p_test.go:httptest.NewServer: the server entry has no reason"},
		},
		{
			name:  "an entry that matches nothing",
			files: map[string]string{srcName: srcNew, testName: passTest},
			rules: testrules.Rules{Servers: map[string]string{serverKey: "left over"}},
			want:  []string{"allow-list: p_test.go:httptest.NewServer: the server entry matches nothing: remove it"},
		},
		{
			name: "the testhelpers tree may start servers",
			files: map[string]string{
				srcName:                   srcNew,
				testName:                  passTest,
				"testhelpers/h/h_test.go": "package h_test\n\nimport \"net\"\n\nfunc helper() { _, _ = net.Listen(\"\", \"\") }\n",
			},
		},
	}
}

// TestCheck covers the checker on small packages, and on this repository.
func TestCheck(t *testing.T) {
	t.Parallel()

	tests := slices.Concat(
		styleCases(), symbolCases(), shapeCases(), serverCases(), importCases(), spelledImportCases(),
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tt.repo {
				dir = filepath.Join("..", "..")
			}
			if tt.missing {
				dir = filepath.Join(dir, "missing")
			}
			for name, src := range tt.files {
				if name == "" {
					continue
				}
				require.NoError(t, os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600))
			}
			got, err := testrules.Check(dir, tt.rules)
			if tt.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
			var lines []string
			for _, v := range got {
				lines = append(lines, v.String())
			}
			assert.Equal(t, tt.want, lines)
		})
	}
}

// namedFunc is a parallel table test of the name given.
func namedFunc(name string) string {
	return "func " + name + "(t *testing.T) {\n\tt.Parallel()\n" + tableBody
}

// TestViolation_String covers the text of a violation.
func TestViolation_String(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		v    testrules.Violation
		want string
	}{
		{
			name: "all fields",
			v:    testrules.Violation{File: "a_test.go", Func: "TestA", Why: "because"},
			want: "a_test.go: TestA: because",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, tt.v.String())
		})
	}
}
