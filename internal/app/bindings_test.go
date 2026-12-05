package app

import (
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// bindingsFunctions reads every generated app binding under frontend/bindings
// and returns the exported binding function names it declares.
func bindingsFunctions(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..", "frontend", "bindings")
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("frontend bindings not found at %s: %v", root, err)
	}

	decl := regexp.MustCompile(`(?m)^export function ([A-Za-z0-9_]+)\(`)
	found := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "app.js" {
			return nil
		}
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, m := range decl.FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk bindings: %v", err)
	}
	if len(found) == 0 {
		t.Fatal("no exported binding functions found; did `wails3 generate bindings` run?")
	}
	return found
}

// boundMethodNames returns the exported *App methods that Wails exposes to the
// frontend. The lifecycle methods are handled by the binding engine itself and
// never appear in the generated module, so they are excluded here for the same
// reason the generator excludes them (internal/generator/collect/service.go).
func boundMethodNames() []string {
	internal := map[string]bool{
		"ServiceName":     true,
		"ServiceStartup":  true,
		"ServiceShutdown": true,
		"ServeHTTP":       true,
	}
	appType := reflect.TypeOf(&App{})
	var names []string
	for i := 0; i < appType.NumMethod(); i++ {
		name := appType.Method(i).Name
		if internal[name] || !appType.Method(i).IsExported() {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MGT-036: the committed bindings must match the exported App methods. A rename
// or a new method that is not followed by `wails3 generate bindings` leaves the
// frontend calling a function that no longer exists, and the failure only shows
// up as a dead button at runtime.
func TestCommittedBindingsMatchAppMethods(t *testing.T) {
	bound := bindingsFunctions(t)
	methods := boundMethodNames()
	if len(methods) == 0 {
		t.Fatal("no exported App methods found")
	}

	var missing []string
	for _, name := range methods {
		if _, ok := bound[name]; !ok {
			missing = append(missing, name)
		}
	}

	known := make(map[string]bool, len(methods))
	for _, name := range methods {
		known[name] = true
	}
	var stale []string
	for name, path := range bound {
		if !known[name] {
			stale = append(stale, name+" ("+path+")")
		}
	}
	sort.Strings(stale)

	if len(missing) > 0 || len(stale) > 0 {
		var b strings.Builder
		b.WriteString("committed frontend bindings are out of date; run `wails3 generate bindings` and commit the result\n")
		if len(missing) > 0 {
			b.WriteString("App methods with no binding function:\n  " + strings.Join(missing, "\n  ") + "\n")
		}
		if len(stale) > 0 {
			b.WriteString("binding functions with no App method:\n  " + strings.Join(stale, "\n  ") + "\n")
		}
		t.Fatal(b.String())
	}
}

// fnvID is the method id Wails derives at call time: FNV-1a of
// "<import path>.<Type>.<Method>".
func fnvID(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// TestBindingIDsMatchRuntimeIDs compares the ids the generated file calls by with
// the ids Wails computes from this package. TestCommittedBindingsMatchAppMethods
// only checks names, so a rename followed by a regenerate that changed a
// receiver or import path would keep every name in place while every id shifted;
// the frontend would then call a function that exists by name and fails at
// runtime with no build error.
func TestBindingIDsMatchRuntimeIDs(t *testing.T) {
	path := filepath.Join("..", "..", "frontend", "bindings", "market-terminal", "internal", "app", "app.js")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read bindings: %v", err)
	}

	re := regexp.MustCompile(`\$Call\.ByID\((\d+)`)
	matches := re.FindAllStringSubmatch(string(raw), -1)
	if len(matches) == 0 {
		t.Fatal("no ByID calls in the bindings; the pattern missed the file")
	}

	ptrType := reflect.TypeOf(&App{})
	namedType := ptrType.Elem()
	pkgPath := namedType.PkgPath()
	want := map[uint32]string{}
	for i := 0; i < ptrType.NumMethod(); i++ {
		name := ptrType.Method(i).Name
		want[fnvID(fmt.Sprintf("%s.%s.%s", pkgPath, namedType.Name(), name))] = name
	}
	if len(want) == 0 {
		t.Fatal("no methods reflected off App")
	}

	for _, m := range matches {
		id, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil {
			t.Fatalf("binding id %q is not a uint32: %v", m[1], err)
		}
		if _, ok := want[uint32(id)]; !ok {
			t.Fatalf("binding id %s matches no method of %s.%s; regenerate the bindings", m[1], pkgPath, namedType.Name())
		}
	}
}
