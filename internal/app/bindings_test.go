package app

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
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
