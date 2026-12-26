package actions

import (
	"gosrc/parser"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNormalizeSubdirAndSharedPaths(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"server", "server"},
		{"/server/", ""}, // wait: absolute /server/ should fail!
	}
	_ = valid

	if got, err := NormalizeSubdir("server"); err != nil || got != "server" {
		t.Fatalf("NormalizeSubdir(server) = (%q, %v)", got, err)
	}
	if got, err := NormalizeSubdir("./apps/api/"); err != nil || got != "apps/api" {
		t.Fatalf("NormalizeSubdir(./apps/api/) = (%q, %v)", got, err)
	}
	if got, err := NormalizeSubdir(`backend\rust`); err != nil || got != "backend/rust" {
		t.Fatalf("NormalizeSubdir(backend\\rust) = (%q, %v)", got, err)
	}

	for _, bad := range []string{"/etc", `C:\server`, "../outside", "server/../../etc", "bad\x00path"} {
		if _, err := NormalizeSubdir(bad); err == nil {
			t.Fatalf("expected error for invalid subdir %q", bad)
		}
	}

	shared, err := ParseSharedPaths(" shared, ./proto/ , shared , packages/common ")
	if err != nil {
		t.Fatalf("ParseSharedPaths failed: %v", err)
	}
	if len(shared) != 3 || shared[0] != "shared" || shared[1] != "proto" || shared[2] != "packages/common" {
		t.Fatalf("unexpected shared paths: %+v", shared)
	}
}

func TestResolveProjectWorkDirAndCicdFiles(t *testing.T) {
	serviceDir := t.TempDir()
	codebase := filepath.Join(serviceDir, "codebase")
	_ = os.MkdirAll(filepath.Join(codebase, ".cicd"), 0755)
	_ = os.MkdirAll(filepath.Join(codebase, "server", ".cicd"), 0755)
	_ = os.WriteFile(filepath.Join(codebase, "server", ".cicd", "run.sh"), []byte("#!/bin/bash\n"), 0755)
	_ = os.WriteFile(filepath.Join(codebase, ".cicd", "install.sh"), []byte("#!/bin/bash\n"), 0755)

	cfg := &parser.Config{ServiceDir: serviceDir, Subdir: "server"}
	workDir, err := ResolveProjectWorkDir(cfg)
	if err != nil {
		t.Fatalf("ResolveProjectWorkDir failed: %v", err)
	}
	if workDir != filepath.Join(codebase, "server") {
		t.Fatalf("expected workDir %s, got %s", filepath.Join(codebase, "server"), workDir)
	}

	runPath, ok := ResolveProjectCicdFile(cfg, "run.sh")
	if !ok || runPath != filepath.Join(codebase, "server", ".cicd", "run.sh") {
		t.Fatalf("expected server/.cicd/run.sh, got %q (ok=%v)", runPath, ok)
	}

	// Falls back to root .cicd/install.sh if not present under server/.cicd/
	instPath, ok := ResolveProjectCicdFile(cfg, "install.sh")
	if !ok || instPath != filepath.Join(codebase, ".cicd", "install.sh") {
		t.Fatalf("expected fallback root .cicd/install.sh, got %q (ok=%v)", instPath, ok)
	}
}

func TestShouldDeployForChangedFiles(t *testing.T) {
	if ShouldDeployForChangedFiles("server", "shared,proto", []string{"flutter/lib/main.dart", "flutter/pubspec.yaml"}) {
		t.Fatal("flutter-only changes should NOT trigger server deploy")
	}
	if ShouldDeployForChangedFiles("server", "", []string{"README.md", "flutter/android/build.gradle"}) {
		t.Fatal("README + flutter changes should NOT trigger server deploy")
	}
	if !ShouldDeployForChangedFiles("server", "", []string{"flutter/lib/main.dart", "server/src/main.rs"}) {
		t.Fatal("mixed push touching server/ MUST trigger deploy")
	}
	if !ShouldDeployForChangedFiles("server", "shared,proto", []string{"shared/types.go"}) {
		t.Fatal("shared/ change MUST trigger deploy")
	}
	if !ShouldDeployForChangedFiles("server", "", []string{"Cargo.toml"}) {
		t.Fatal("root config Cargo.toml change MUST trigger deploy")
	}
	if !ShouldDeployForChangedFiles("server", "", nil) {
		t.Fatal("empty changedFiles (e.g. truncated payload) should safely trigger deploy")
	}
}

func TestGitSparseCheckoutConeIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found in PATH")
	}

	tmp, err := os.MkdirTemp("", "cicd-sparse-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.Walk(tmp, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chmod(p, 0777)
			}
			return nil
		})
		_ = os.RemoveAll(tmp)
	})
	repoDir := filepath.Join(tmp, "monorepo")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
		}
	}

	_ = os.MkdirAll(filepath.Join(repoDir, "flutter", "lib"), 0755)
	_ = os.MkdirAll(filepath.Join(repoDir, "server", ".cicd"), 0755)
	_ = os.MkdirAll(filepath.Join(repoDir, "shared"), 0755)

	_ = os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[workspace]\n"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "flutter", "lib", "main.dart"), []byte("void main() {}"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "server", "main.rs"), []byte("fn main() {}"), 0644)
	_ = os.WriteFile(filepath.Join(repoDir, "server", ".cicd", "run.sh"), []byte("#!/bin/bash\n"), 0755)
	_ = os.WriteFile(filepath.Join(repoDir, "shared", "schema.json"), []byte("{}"), 0644)

	runGit(repoDir, "init", "-b", "main")
	runGit(repoDir, "config", "user.email", "test@example.com")
	runGit(repoDir, "config", "user.name", "Test")
	runGit(repoDir, "add", ".")
	runGit(repoDir, "commit", "-m", "initial monorepo")

	cfg := &parser.Config{
		Subdir:      "server",
		SharedPaths: "shared",
	}
	sparseDirs, err := BuildSparseCheckoutDirs(cfg)
	if err != nil {
		t.Fatalf("BuildSparseCheckoutDirs failed: %v", err)
	}

	args := append([]string{"sparse-checkout", "set", "--cone"}, sparseDirs...)
	runGit(repoDir, args...)

	// Root workspace file, server/, and shared/ MUST exist
	for _, mustExist := range []string{
		filepath.Join(repoDir, "Cargo.toml"),
		filepath.Join(repoDir, "server", "main.rs"),
		filepath.Join(repoDir, "server", ".cicd", "run.sh"),
		filepath.Join(repoDir, "shared", "schema.json"),
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("expected sparse-checked-out file %s to exist: %v", mustExist, err)
		}
	}

	// flutter/ MUST NOT exist on disk
	if _, err := os.Stat(filepath.Join(repoDir, "flutter")); !os.IsNotExist(err) {
		t.Fatalf("expected flutter/ to be excluded by sparse-checkout, got err=%v", err)
	}
}
