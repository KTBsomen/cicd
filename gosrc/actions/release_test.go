package actions

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"gosrc/parser"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeFakeELFHeader(machine elf.Machine) []byte {
	buf := make([]byte, 64)
	buf[0] = 0x7f
	buf[1] = 'E'
	buf[2] = 'L'
	buf[3] = 'F'
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = 1
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(machine))
	return buf
}

func TestParseGitHubOwnerRepo(t *testing.T) {
	tests := []struct {
		url   string
		owner string
		repo  string
		ok    bool
	}{
		{"https://github.com/KTBsomen/cicd", "KTBsomen", "cicd", true},
		{"https://github.com/KTBsomen/cicd.git", "KTBsomen", "cicd", true},
		{"https://github.com/KTBsomen/cicd/", "KTBsomen", "cicd", true},
		{"git@github.com:KTBsomen/cicd.git", "KTBsomen", "cicd", true},
		{"https://gitlab.com/user/repo", "", "", false},
	}
	for _, tc := range tests {
		o, r, ok := ParseGitHubOwnerRepo(tc.url)
		if ok != tc.ok || o != tc.owner || r != tc.repo {
			t.Fatalf("ParseGitHubOwnerRepo(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.url, o, r, ok, tc.owner, tc.repo, tc.ok)
		}
	}
}

func TestComputeReleaseHashChangesOnAssetReplacement(t *testing.T) {
	a1 := &GitHubAsset{ID: 101, Name: "app-linux-amd64", Size: 1024, UpdatedAt: "2026-12-26T10:00:00Z"}
	a2 := &GitHubAsset{ID: 102, Name: "app-linux-amd64", Size: 1024, UpdatedAt: "2026-12-26T10:05:00Z"}

	h1 := ComputeReleaseHash("latest", a1)
	h2 := ComputeReleaseHash("latest", a2)
	if h1 == "" || h2 == "" || h1 == h2 {
		t.Fatalf("expected distinct non-empty hashes on asset replacement, got %q and %q", h1, h2)
	}
}

func TestSelectReleaseAsset_ExplicitAndAutoAndELF(t *testing.T) {
	ctx := context.Background()

	t.Run("Explicit pattern with os/arch template", func(t *testing.T) {
		rel := &GitHubRelease{
			TagName: "v1.0.0",
			Assets: []GitHubAsset{
				{Name: "srv-linux-amd64"},
				{Name: "srv-linux-arm64"},
				{Name: "checksums.txt"},
			},
		}
		a, err := SelectReleaseAsset(ctx, rel, "srv-{{os}}-{{arch}}", "", "", "linux", "arm64")
		if err != nil || a.Name != "srv-linux-arm64" {
			t.Fatalf("expected srv-linux-arm64, got %+v (err=%v)", a, err)
		}
	})

	t.Run("Repo .cicd/asset file override", func(t *testing.T) {
		codebase := t.TempDir()
		_ = os.MkdirAll(filepath.Join(codebase, ".cicd"), 0755)
		_ = os.WriteFile(filepath.Join(codebase, ".cicd", "asset"), []byte("worker-bin\n"), 0644)

		rel := &GitHubRelease{
			TagName: "v1.0.0",
			Assets:  []GitHubAsset{{Name: "api-bin"}, {Name: "worker-bin"}},
		}
		a, err := SelectReleaseAsset(ctx, rel, "", codebase, "", "linux", "amd64")
		if err != nil || a.Name != "worker-bin" {
			t.Fatalf("expected worker-bin via .cicd/asset, got %+v (err=%v)", a, err)
		}
	})

	t.Run("Auto filename match skips metadata and wrong OS", func(t *testing.T) {
		rel := &GitHubRelease{
			TagName: "v2.0.0",
			Assets: []GitHubAsset{
				{Name: "app-windows-amd64.exe"},
				{Name: "app-darwin-arm64"},
				{Name: "app-x86_64-linux"},
				{Name: "app-aarch64-linux"},
				{Name: "SHA256SUMS.txt"},
			},
		}
		a, err := SelectReleaseAsset(ctx, rel, "", "", "", "linux", "amd64")
		if err != nil || a.Name != "app-x86_64-linux" {
			t.Fatalf("expected app-x86_64-linux, got %+v (err=%v)", a, err)
		}
	})

	t.Run("Single binary fallback ignores arbitrary name", func(t *testing.T) {
		rel := &GitHubRelease{
			TagName: "v1.0.0",
			Assets:  []GitHubAsset{{Name: "my-custom-rust-daemon"}, {Name: "checksums.txt"}},
		}
		a, err := SelectReleaseAsset(ctx, rel, "", "", "", "linux", "amd64")
		if err != nil || a.Name != "my-custom-rust-daemon" {
			t.Fatalf("expected my-custom-rust-daemon, got %+v (err=%v)", a, err)
		}
	})

	t.Run("ELF Range probe disambiguates arbitrary filenames", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bin_a":
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(makeFakeELFHeader(elf.EM_AARCH64))
			case "/bin_b":
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(makeFakeELFHeader(elf.EM_X86_64))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		rel := &GitHubRelease{
			TagName: "v1.0.0",
			Assets: []GitHubAsset{
				{Name: "build_alpha", BrowserDownloadURL: srv.URL + "/bin_a"},
				{Name: "build_beta", BrowserDownloadURL: srv.URL + "/bin_b"},
			},
		}
		a, err := SelectReleaseAsset(ctx, rel, "", "", "", "linux", "amd64")
		if err != nil || a.Name != "build_beta" {
			t.Fatalf("expected build_beta (x86_64 ELF), got %+v (err=%v)", a, err)
		}

		aArm, err := SelectReleaseAsset(ctx, rel, "", "", "", "linux", "arm64")
		if err != nil || aArm.Name != "build_alpha" {
			t.Fatalf("expected build_alpha (aarch64 ELF), got %+v (err=%v)", aArm, err)
		}
	})

	t.Run("Multiple same-arch ELF binaries fail clearly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(makeFakeELFHeader(elf.EM_X86_64))
		}))
		defer srv.Close()

		rel := &GitHubRelease{
			TagName: "v1.0.0",
			Assets: []GitHubAsset{
				{Name: "api", BrowserDownloadURL: srv.URL + "/api"},
				{Name: "worker", BrowserDownloadURL: srv.URL + "/worker"},
			},
		}
		_, err := SelectReleaseAsset(ctx, rel, "", "", "", "linux", "amd64")
		if err == nil || !strings.Contains(err.Error(), "api, worker") {
			t.Fatalf("expected ambiguity error listing api and worker, got: %v", err)
		}
	})
}

func TestFetchStagePlaceAndRestoreRelease(t *testing.T) {
	var authSentToS3 bool
	s3Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			authSentToS3 = true
		}
		_, _ = w.Write(makeFakeELFHeader(elf.EM_X86_64))
	}))
	defer s3Srv.Close()

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/KTBsomen/demo/releases/latest":
			if r.Header.Get("Authorization") != "Bearer secret-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(GitHubRelease{
				TagName: "v1.2.3",
				Assets: []GitHubAsset{
					{
						ID:        999,
						Name:      "demo-linux-amd64",
						Size:      64,
						UpdatedAt: "2026-12-26T20:00:00Z",
						URL:       apiSrv.URL + "/assets/999",
					},
				},
			})
		case "/assets/999":
			http.Redirect(w, r, s3Srv.URL+"/signed-blob", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	origBase := githubAPIBaseURL
	githubAPIBaseURL = apiSrv.URL
	defer func() { githubAPIBaseURL = origBase }()

	serviceDir := t.TempDir()
	codebase := filepath.Join(serviceDir, "codebase")
	_ = os.MkdirAll(codebase, 0755)

	cfg := &parser.Config{
		ServiceDir:  serviceDir,
		RepoURL:     "https://github.com/KTBsomen/demo",
		GitPassword: "secret-tok",
		BinaryPath:  "target/release/demo",
	}

	ctx := context.Background()
	rel, err := FetchGitHubRelease(ctx, cfg.RepoURL, cfg.GitPassword, "")
	if err != nil || rel.TagName != "v1.2.3" {
		t.Fatalf("FetchGitHubRelease failed: %v", err)
	}

	asset, err := SelectReleaseAsset(ctx, rel, "", codebase, cfg.GitPassword, "linux", "amd64")
	if err != nil {
		t.Fatalf("SelectReleaseAsset failed: %v", err)
	}

	relHash := ComputeReleaseHash(rel.TagName, asset)
	staged, isArch, err := StageReleaseAsset(ctx, cfg, rel, asset, relHash)
	if err != nil || isArch {
		t.Fatalf("StageReleaseAsset failed: staged=%q isArch=%v err=%v", staged, isArch, err)
	}
	if authSentToS3 {
		t.Fatal("Authorization header leaked across host redirect to S3")
	}

	dest, err := PlaceStagedBinary(cfg, codebase, staged, asset.Name, isArch)
	if err != nil {
		t.Fatalf("PlaceStagedBinary failed: %v", err)
	}
	expectedDest := filepath.Join(codebase, "target", "release", "demo")
	if dest != expectedDest {
		t.Fatalf("expected binary at %q, got %q", expectedDest, dest)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("placed binary missing: %v", err)
	}

	// Simulate rollback after codebase clean: RestoreCachedRelease should restore without GitHub
	_ = os.RemoveAll(codebase)
	_ = os.MkdirAll(codebase, 0755)
	restored, ok, err := RestoreCachedRelease(cfg, codebase, relHash)
	if err != nil || !ok || restored != expectedDest {
		t.Fatalf("RestoreCachedRelease failed: restored=%q ok=%v err=%v", restored, ok, err)
	}

	// Traversal guard check
	badCfg := *cfg
	badCfg.BinaryPath = "../../outside"
	if _, err := PlaceStagedBinary(&badCfg, codebase, staged, asset.Name, false); err == nil {
		t.Fatal("expected path traversal rejection for BinaryPath=../../outside")
	}
}

func TestExtractTarGzSafely(t *testing.T) {
	t.Run("Strips single wrapper dir and preserves .cicd", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)

		files := []struct {
			name string
			body string
			mode int64
		}{
			{"myapp-v1.0/.cicd/run.sh", "#!/bin/bash\n./myapp\n", 0755},
			{"myapp-v1.0/myapp", "binary-bytes", 0755},
		}
		for _, f := range files {
			_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte(f.body))
		}
		_ = tw.Close()
		_ = gz.Close()

		tmpDir := t.TempDir()
		tgz := filepath.Join(tmpDir, "app.tar.gz")
		_ = os.WriteFile(tgz, buf.Bytes(), 0644)

		dest := filepath.Join(tmpDir, "codebase")
		_ = os.MkdirAll(dest, 0755)
		if err := extractTarGzSafely(tgz, dest); err != nil {
			t.Fatalf("extractTarGzSafely failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, ".cicd", "run.sh")); err != nil {
			t.Fatalf("expected stripped .cicd/run.sh, got: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dest, "myapp")); err != nil {
			t.Fatalf("expected stripped myapp, got: %v", err)
		}
	})

	t.Run("Rejects Zip-Slip traversal", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := "evil"
		_ = tw.WriteHeader(&tar.Header{Name: "../escape.sh", Mode: 0755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
		_ = tw.Close()
		_ = gz.Close()

		tmpDir := t.TempDir()
		tgz := filepath.Join(tmpDir, "bad.tar.gz")
		_ = os.WriteFile(tgz, buf.Bytes(), 0644)

		dest := filepath.Join(tmpDir, "codebase")
		_ = os.MkdirAll(dest, 0755)
		if err := extractTarGzSafely(tgz, dest); err == nil {
			t.Fatal("expected Zip-Slip traversal error, got nil")
		}
	})
}

