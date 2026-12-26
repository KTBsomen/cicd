package actions

import (
	"context"
	"debug/elf"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCleanupProjectDir(t *testing.T) {
	t.Run("Deletes valid nested deployment dir", func(t *testing.T) {
		root := t.TempDir()
		projDir := filepath.Join(root, "apps", "myapp-abc123")
		if err := os.MkdirAll(filepath.Join(projDir, "codebase"), 0755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(projDir, "codebase", "index.js"), []byte("console.log(1)"), 0644)

		if err := CleanupProjectDir(projDir, ""); err != nil {
			t.Fatalf("CleanupProjectDir failed: %v", err)
		}
		if _, err := os.Stat(projDir); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted", projDir)
		}
	})

	t.Run("Refuses empty and protected/shallow dirs", func(t *testing.T) {
		for _, bad := range []string{"", "/", "/home", "/var/www", "/etc", "/usr"} {
			if err := CleanupProjectDir(bad, ""); err == nil {
				t.Fatalf("expected CleanupProjectDir(%q) to refuse deletion", bad)
			}
		}
	})
}

func TestSelfUpdate(t *testing.T) {
	assetName := fmt.Sprintf("cicd-%s-%s", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		assetName += ".exe"
	}

	var newPayload []byte
	if runtime.GOOS == "linux" {
		switch runtime.GOARCH {
		case "arm64":
			newPayload = makeFakeELFHeader(elf.EM_AARCH64)
		case "arm":
			newPayload = makeFakeELFHeader(elf.EM_ARM)
		case "386":
			newPayload = makeFakeELFHeader(elf.EM_386)
		default:
			newPayload = makeFakeELFHeader(elf.EM_X86_64)
		}
	} else {
		newPayload = []byte("MZ-updated-cicd-binary-v2.0.0")
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/KTBsomen/cicd/releases/latest":
			_ = json.NewEncoder(w).Encode(GitHubRelease{
				TagName: "v2.0.0",
				Assets: []GitHubAsset{
					{
						ID:                 777,
						Name:               assetName,
						Size:               int64(len(newPayload)),
						BrowserDownloadURL: srv.URL + "/download/" + assetName,
					},
				},
			})
		case "/download/" + assetName:
			_, _ = w.Write(newPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origBase := githubAPIBaseURL
	githubAPIBaseURL = srv.URL
	defer func() { githubAPIBaseURL = origBase }()

	tmpDir := t.TempDir()
	binPath := filepath.Join(tmpDir, "cicd")
	if err := os.WriteFile(binPath, []byte("old-binary-v1.0.0"), 0755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Same version skips update
	resSame, err := SelfUpdate(ctx, SelfUpdateOptions{
		CurrentVersion: "v2.0.0",
		TargetPath:     binPath,
	})
	if err != nil {
		t.Fatalf("SelfUpdate same version failed: %v", err)
	}
	if resSame.Updated {
		t.Fatal("expected Updated=false when already on v2.0.0")
	}

	// 2. Older version downloads & replaces atomically
	resUpd, err := SelfUpdate(ctx, SelfUpdateOptions{
		CurrentVersion: "v1.0.0",
		TargetPath:     binPath,
	})
	if err != nil {
		t.Fatalf("SelfUpdate failed: %v", err)
	}
	if !resUpd.Updated || resUpd.NewVersion != "v2.0.0" {
		t.Fatalf("unexpected SelfUpdate result: %+v", resUpd)
	}

	got, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(newPayload) {
		t.Fatalf("binary content was not replaced cleanly")
	}
}

