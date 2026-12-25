package merge

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/protobuf-orm/protobuf-merge/internal/protoast"
)

// Run `go test ./internal/merge -update` to (re)generate the want.proto,
// want.err and want.strict golden files after an intentional behavior change,
// then review the diff.
var update = flag.Bool("update", false, "regenerate testdata want.proto, want.err and want.strict golden files")

const testdataDir = "../../testdata"

func casePath(name, file string) string { return filepath.Join(testdataDir, name, file) }

func readCase(t *testing.T, name string) (a, b []byte) {
	t.Helper()
	a, err := os.ReadFile(casePath(name, "a.proto"))
	if err != nil {
		t.Fatal(err)
	}
	b, err = os.ReadFile(casePath(name, "b.proto"))
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

// caseNames returns every testdata/<name> directory that has both inputs.
func caseNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(testdataDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(casePath(e.Name(), "a.proto")); err != nil {
			continue
		}
		if _, err := os.Stat(casePath(e.Name(), "b.proto")); err != nil {
			continue
		}
		names = append(names, e.Name())
	}
	return names
}

// wantRefusal returns the error a case expects, if it is one that is refused.
func wantRefusal(t *testing.T, name string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(casePath(name, "want.err"))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// TestGolden merges testdata/<case>/{a,b}.proto and compares the result against
// the checked-in want.proto. Each case is self-describing: read a.proto, b.proto
// and want.proto to see exactly what is merged and what comes out. A case with a
// want.err instead is a merge that is refused, and that is the error.
func TestGolden(t *testing.T) {
	for _, name := range caseNames(t) {
		t.Run(name, func(t *testing.T) {
			a, b := readCase(t, name)

			got, err := Merge("a.proto", a, "b.proto", b, Options{})
			if refusal, ok := wantRefusal(t, name); ok {
				if err == nil {
					t.Fatalf("Merge did not refuse; it wrote\n%s", got)
				}
				if *update {
					if err := os.WriteFile(casePath(name, "want.err"), []byte(err.Error()+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				} else if err.Error()+"\n" != refusal {
					t.Errorf("error != want.err\n--- got ---\n%v\n--- want ---\n%s", err, refusal)
				}
				// It is not for -strict to decide, so -strict says the same.
				if _, strict_err := Merge("a.proto", a, "b.proto", b, Options{Strict: true}); strict_err == nil || strict_err.Error() != err.Error() {
					t.Errorf("-strict says something else: %v", strict_err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}

			wantPath := casePath(name, "want.proto")
			if *update {
				if err := os.WriteFile(wantPath, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}

			want, err := os.ReadFile(wantPath)
			if err != nil {
				t.Fatalf("read want.proto (run `go test -update` to generate): %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("merged output != want.proto\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}

			// The merged output must always be valid, parseable proto.
			if _, err := protoast.Parse("want.proto", string(got)); err != nil {
				t.Errorf("merged output does not parse: %v", err)
			}

			// Re-applying the same overlay must change nothing (idempotent).
			again, err := Merge("a.proto", got, "b.proto", b, Options{})
			if err != nil {
				t.Errorf("re-merge errored: %v", err)
			} else if string(again) != string(got) {
				t.Errorf("merge is not idempotent\n--- once ---\n%s\n--- twice ---\n%s", got, again)
			}
		})
	}
}

// TestImportedRPCTypeNotRedefined verifies that when an rpc whose request or
// response is an imported message is overwritten, the imported message is not
// emitted as a local definition and the import clause is preserved. The inputs
// and expected output live in testdata/rpc-override-imported-type/.
func TestImportedRPCTypeNotRedefined(t *testing.T) {
	a, b := readCase(t, "rpc-override-imported-type")
	out, err := Merge("a.proto", a, "b.proto", b, Options{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got := string(out)

	// The import clause survives.
	if !strings.Contains(got, `import "other/types.proto";`) {
		t.Errorf("import clause was dropped:\n%s", got)
	}
	// The imported request is kept on the overwritten rpc (via `_`).
	if !strings.Contains(got, "rpc Get(other.GetRequest) returns (GetResult)") {
		t.Errorf("overwritten rpc does not keep the imported request:\n%s", got)
	}
	// Neither imported message is re-defined locally.
	for _, redef := range []string{"message GetRequest", "message GetResponse"} {
		if strings.Contains(got, redef) {
			t.Errorf("imported type was redefined (%q):\n%s", redef, got)
		}
	}
}

// TestStrictReports holds every case to what -strict says of it: the conflicts
// in its want.strict, or nothing where it has none. Where it says nothing the
// output is the same as without it.
func TestStrictReports(t *testing.T) {
	for _, name := range caseNames(t) {
		if _, refused := wantRefusal(t, name); refused {
			continue // TestGolden's
		}
		t.Run(name, func(t *testing.T) {
			a, b := readCase(t, name)
			out, err := Merge("a.proto", a, "b.proto", b, Options{Strict: true})
			got := ""
			if err != nil {
				got = err.Error() + "\n"
			}

			path := casePath(name, "want.strict")
			if *update {
				if got == "" {
					if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}

			want, read_err := os.ReadFile(path)
			if read_err != nil && !os.IsNotExist(read_err) {
				t.Fatal(read_err)
			}
			if got != string(want) {
				t.Errorf("-strict != want.strict\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
			if err != nil {
				return
			}
			plain, err := Merge("a.proto", a, "b.proto", b, Options{})
			if err != nil {
				t.Fatalf("Merge: %v", err)
			}
			if string(out) != string(plain) {
				t.Errorf("-strict changed the output\n--- strict ---\n%s\n--- plain ---\n%s", out, plain)
			}
		})
	}
}

// TestStrict checks which testdata cases -strict accepts and which it rejects.
func TestStrict(t *testing.T) {
	// Overlay incompatibly redefines a base element: -strict must fail.
	mustError := []string{"override-field", "option-value-conflict"}
	// Pure additions and explicit `_` overrides are intentional: -strict allows them.
	mustPass := []string{"add-field", "two-messages", "field-underscore", "rpc-override-response", "message-option-merge"}

	for _, name := range mustError {
		t.Run("reject/"+name, func(t *testing.T) {
			a, b := readCase(t, name)
			if _, err := Merge("a.proto", a, "b.proto", b, Options{Strict: true}); err == nil {
				t.Errorf("expected -strict to reject %q", name)
			}
		})
	}
	for _, name := range mustPass {
		t.Run("allow/"+name, func(t *testing.T) {
			a, b := readCase(t, name)
			if _, err := Merge("a.proto", a, "b.proto", b, Options{Strict: true}); err != nil {
				t.Errorf("expected -strict to allow %q, got: %v", name, err)
			}
		})
	}
}

// TestMessageOptionIsMergedNotDropped is the case that was silently wrong: an
// overlay adding an index to an option the base already declares lost the
// index, and -strict said nothing. The inputs and output are in
// testdata/message-option-merge/.
func TestMessageOptionIsMergedNotDropped(t *testing.T) {
	a, b := readCase(t, "message-option-merge")
	out, err := Merge("a.proto", a, "b.proto", b, Options{Strict: true})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got := string(out)

	for _, want := range []string{`name: "slug"`, `name: "idp"`, "list: {size: 20}", "rpc: {get: {}}"} {
		if !strings.Contains(got, want) {
			t.Errorf("merged option lost %q:\n%s", want, got)
		}
	}
	// The entry the overlay restated is there once.
	if n := strings.Count(got, `name: "slug"`); n != 1 {
		t.Errorf("slug index appears %d times:\n%s", n, got)
	}
	if n := strings.Count(got, "option (orm.message)"); n != 1 {
		t.Errorf("option appears %d times:\n%s", n, got)
	}
}

// TestAnOptionValueBothSetKeepsTheBase: the base's value is kept, as it always
// was, and the difference is a conflict now rather than nothing at all.
func TestAnOptionValueBothSetKeepsTheBase(t *testing.T) {
	a, b := readCase(t, "option-value-conflict")
	out, err := Merge("a.proto", a, "b.proto", b, Options{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	got := string(out)
	if !strings.Contains(got, "option deprecated = false;") || !strings.Contains(got, "get: {disabled: false}") {
		t.Errorf("base's values were not kept:\n%s", got)
	}

	_, err = Merge("a.proto", a, "b.proto", b, Options{Strict: true})
	if err == nil {
		t.Fatal("expected -strict to report the differing values")
	}
	for _, want := range []string{"Foo option deprecated", "Foo option (orm.message).rpc.get.disabled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("-strict error does not name %q:\n%v", want, err)
		}
	}
}
