package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPath_Precedence_ForcefieldConfig(t *testing.T) {
	isolateHome(t)

	// Create workspace config
	wsDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(wsDir); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(wsDir, ".forcefield"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, ".forcefield", "config.yaml"), []byte("model:\n  provider: ws\n  name: m\n"), 0o644)

	// Set FORCEFIELD_DIR
	envDir := t.TempDir()
	t.Setenv("FORCEFIELD_DIR", envDir)
	_ = os.WriteFile(filepath.Join(envDir, "config.yaml"), []byte("model:\n  provider: dir\n  name: m\n"), 0o644)

	// Set FORCEFIELD_CONFIG (Highest priority)
	customCfg := filepath.Join(t.TempDir(), "custom.yaml")
	_ = os.WriteFile(customCfg, []byte("model:\n  provider: custom\n  name: m\n"), 0o644)
	t.Setenv("FORCEFIELD_CONFIG", customCfg)

	p, err := Path()
	if err != nil {
		t.Fatalf("Path() error = %v", err)
	}
	if filepath.Clean(p) != filepath.Clean(customCfg) {
		t.Errorf("Path() = %q, want %q (FORCEFIELD_CONFIG precedence)", p, customCfg)
	}
}

func TestPath_Precedence_ForcefieldDir(t *testing.T) {
	isolateHome(t)

	// Create workspace config
	wsDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(wsDir); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Join(wsDir, ".forcefield"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, ".forcefield", "config.yaml"), []byte("model:\n  provider: ws\n  name: m\n"), 0o644)

	// Set FORCEFIELD_DIR (beats workspace config)
	envDir := t.TempDir()
	t.Setenv("FORCEFIELD_DIR", envDir)
	want := filepath.Join(envDir, "config.yaml")

	p, err := Path()
	if err != nil {
		t.Fatalf("Path() error = %v", err)
	}
	if filepath.Clean(p) != filepath.Clean(want) {
		t.Errorf("Path() = %q, want %q (FORCEFIELD_DIR precedence)", p, want)
	}
}

func TestPath_Precedence_WorkspaceConfig(t *testing.T) {
	isolateHome(t)

	wsDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(wsDir); err != nil {
		t.Fatal(err)
	}

	cfgDir := filepath.Join(wsDir, ".forcefield")
	_ = os.MkdirAll(cfgDir, 0o755)
	want := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(want, []byte("model:\n  provider: ws\n  name: m\n"), 0o644)
	if resolved, err := filepath.EvalSymlinks(want); err == nil {
		want = resolved
	}

	p, err := Path()
	if err != nil {
		t.Fatalf("Path() error = %v", err)
	}
	if filepath.Clean(p) != filepath.Clean(want) {
		t.Errorf("Path() = %q, want %q (Workspace .forcefield/config.yaml precedence)", p, want)
	}
}

func TestPath_Precedence_NestedWorkspaceDiscovery(t *testing.T) {
	isolateHome(t)

	// Top-level workspace directory with .forcefield/config.yaml
	wsRoot := t.TempDir()
	cfgDir := filepath.Join(wsRoot, ".forcefield")
	_ = os.MkdirAll(cfgDir, 0o755)
	want := filepath.Join(cfgDir, "config.yaml")
	_ = os.WriteFile(want, []byte("model:\n  provider: root\n  name: m\n"), 0o644)
	if resolved, err := filepath.EvalSymlinks(want); err == nil {
		want = resolved
	}

	// Deeply nested subfolder
	nestedSubDir := filepath.Join(wsRoot, "pkg", "sub", "deep")
	_ = os.MkdirAll(nestedSubDir, 0o755)

	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(nestedSubDir); err != nil {
		t.Fatal(err)
	}

	p, err := Path()
	if err != nil {
		t.Fatalf("Path() error = %v", err)
	}
	if filepath.Clean(p) != filepath.Clean(want) {
		t.Errorf("Path() in nested dir = %q, want %q (discovered from parent workspace)", p, want)
	}
}

func TestPath_Precedence_HomeFallback(t *testing.T) {
	home := isolateHome(t)

	// In an empty directory without any .forcefield/config.yaml
	emptyDir := t.TempDir()
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWd) }()
	if err := os.Chdir(emptyDir); err != nil {
		t.Fatal(err)
	}

	want := filepath.Join(home, ".forcefield", "config.yaml")
	p, err := Path()
	if err != nil {
		t.Fatalf("Path() error = %v", err)
	}
	if filepath.Clean(p) != filepath.Clean(want) {
		t.Errorf("Path() = %q, want %q (fallback to home ~/.forcefield/config.yaml)", p, want)
	}
}
