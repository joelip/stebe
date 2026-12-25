package xcodehost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scheme(product string) string {
	return `<Scheme><LaunchAction><BuildableProductRunnable><BuildableReference BuildableName="` + product + `"/></BuildableProductRunnable></LaunchAction></Scheme>`
}

func TestFindAppScheme(t *testing.T) {
	project := filepath.Join(t.TempDir(), "Shop.xcodeproj")
	schemes := filepath.Join(project, "xcshareddata", "xcschemes")
	write(t, filepath.Join(schemes, "ShopTests.xcscheme"), scheme("ShopTests.xctest"))
	write(t, filepath.Join(schemes, "Store.xcscheme"), scheme("Store.app"))

	got, err := findAppScheme(t.Context(), project, "Shop")
	if err != nil || got.name != "Store" {
		t.Errorf("only app scheme: %+v, %v", got, err)
	}
	write(t, filepath.Join(schemes, "Admin.xcscheme"), scheme("Admin.app"))
	if _, err = findAppScheme(t.Context(), project, "Shop"); err == nil || !strings.Contains(err.Error(), "Admin, Store") {
		t.Errorf("ambiguous schemes: %v", err)
	}
	write(t, filepath.Join(schemes, "Shop.xcscheme"), scheme("Shop.app"))
	if got, err = findAppScheme(t.Context(), project, "Shop"); err != nil || got.name != "Shop" {
		t.Errorf("scheme named like the project: %+v, %v", got, err)
	}
}

func TestWorkspaceThatListsTheProjectIsUsed(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "App", "Shop.xcodeproj")
	write(t, filepath.Join(project, "xcshareddata", "xcschemes", "Shop.xcscheme"), scheme("Shop.app"))
	workspace := filepath.Join(dir, "App", "Shop.xcworkspace")
	write(t, filepath.Join(workspace, "contents.xcworkspacedata"), `<Workspace><FileRef location="group:Shop.xcodeproj"/></Workspace>`)

	if got := workspaceFor(project); got != workspace {
		t.Errorf("workspaceFor = %q, want %q", got, workspace)
	}
	if got := savedAppSchemes(workspace); len(got) != 1 || got[0].name != "Shop" {
		t.Errorf("schemes = %+v", got)
	}
}

func TestErrorLines(t *testing.T) {
	if got := errorLines([]byte("note: x\nA.swift:1: error: no such module\nwarning: y")); got != "A.swift:1: error: no such module" {
		t.Errorf("errorLines = %q", got)
	}
}
