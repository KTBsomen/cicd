package actions

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"gosrc/logger"
	"gosrc/parser"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// githubAPIBaseURL is the base GitHub REST API URL (overridable in tests).
var githubAPIBaseURL = "https://api.github.com"

const maxCachedReleases = 5

type GitHubAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	ContentType        string `json:"content_type"`
	UpdatedAt          string `json:"updated_at"`
	URL                string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type GitHubRelease struct {
	TagName         string        `json:"tag_name"`
	Name            string        `json:"name"`
	TargetCommitish string        `json:"target_commitish"`
	Draft           bool          `json:"draft"`
	Prerelease      bool          `json:"prerelease"`
	HTMLURL         string        `json:"html_url"`
	Assets          []GitHubAsset `json:"assets"`
}

type ReleaseResolution struct {
	TagName     string
	ReleaseHash string
	Asset       *GitHubAsset
	StagedPath  string
	BinaryPath  string
	IsArchive   bool
}

// ParseGitHubOwnerRepo extracts owner and repo from a GitHub HTTPS or SSH repository URL.
func ParseGitHubOwnerRepo(repoURL string) (string, string, bool) {
	cleaned := strings.TrimSpace(repoURL)
	cleaned = strings.TrimSuffix(cleaned, ".git")
	cleaned = strings.TrimSuffix(cleaned, "/")

	if strings.HasPrefix(cleaned, "git@github.com:") {
		rest := strings.TrimPrefix(cleaned, "git@github.com:")
		parts := strings.Split(rest, "/")
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1], true
		}
		return "", "", false
	}

	u, err := url.Parse(cleaned)
	if err != nil {
		return "", "", false
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// newGitHubClient builds an HTTP client that strips Authorization on cross-host redirects
// (needed because GitHub asset downloads 302-redirect to S3/objects.githubusercontent.com).
func newGitHubClient(timeout time.Duration, initialHost string) *http.Client {
	return &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if initialHost != "" && !strings.EqualFold(req.URL.Host, initialHost) {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

// FetchGitHubRelease queries GitHub's Releases API for either the latest release or a specific tag.
func FetchGitHubRelease(ctx context.Context, repoURL, token, tag string) (*GitHubRelease, error) {
	owner, repo, ok := ParseGitHubOwnerRepo(repoURL)
	if !ok {
		return nil, fmt.Errorf("unsupported GitHub repository URL: %s", repoURL)
	}

	base := strings.TrimRight(githubAPIBaseURL, "/")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/latest", base, url.PathEscape(owner), url.PathEscape(repo))
	if tag != "" && !strings.EqualFold(tag, "latest") {
		endpoint = fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", base, url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(tag))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "cicd-orchestrator")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := newGitHubClient(20*time.Second, req.URL.Host)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("github release lookup failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github release API returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel GitHubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("failed to parse github release JSON: %w", err)
	}
	return &rel, nil
}

// ComputeReleaseHash produces a deterministic SHA-256 hash identifying a specific release asset upload.
func ComputeReleaseHash(tag string, asset *GitHubAsset) string {
	if asset == nil {
		return ""
	}
	payload := fmt.Sprintf("%s:%d:%s:%d:%s", tag, asset.ID, asset.UpdatedAt, asset.Size, asset.Name)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// ComputeReleaseSnapshotHash produces a deterministic SHA-256 hash across all assets in a release.
// Used at the gateway when dispatching to a potentially mixed-architecture fleet.
func ComputeReleaseSnapshotHash(release *GitHubRelease) string {
	if release == nil {
		return ""
	}
	assets := make([]GitHubAsset, len(release.Assets))
	copy(assets, release.Assets)
	sort.Slice(assets, func(i, j int) bool {
		return assets[i].Name < assets[j].Name
	})
	var b strings.Builder
	b.WriteString(release.TagName)
	for _, a := range assets {
		fmt.Fprintf(&b, "|%d:%s:%s:%d", a.ID, a.Name, a.UpdatedAt, a.Size)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// ResolveExplicitAssetPattern returns the configured asset pattern or reads .cicd/asset if present.
func ResolveExplicitAssetPattern(cfg *parser.Config, codebasePath string) string {
	if cfg != nil && strings.TrimSpace(cfg.ReleaseAsset) != "" {
		return strings.TrimSpace(cfg.ReleaseAsset)
	}
	if cfg != nil && cfg.ServiceDir != "" {
		if assetFile, ok := ResolveProjectCicdFile(cfg, "asset"); ok {
			if data, err := os.ReadFile(assetFile); err == nil {
				if line := strings.TrimSpace(string(data)); line != "" {
					return line
				}
			}
		}
	}
	if codebasePath != "" {
		data, err := os.ReadFile(filepath.Join(codebasePath, ".cicd", "asset"))
		if err == nil {
			line := strings.TrimSpace(string(data))
			if line != "" {
				return line
			}
		}
	}
	return ""
}

// IsReleaseModeEnabled returns true when a project is configured to fetch release binaries.
func IsReleaseModeEnabled(cfg *parser.Config, codebasePath string) bool {
	if cfg == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(cfg.DeployMode), "release") {
		return true
	}
	return ResolveExplicitAssetPattern(cfg, codebasePath) != ""
}

// ExpandAssetPattern replaces {{os}} and {{arch}} placeholders in an asset pattern.
func ExpandAssetPattern(pattern, targetOS, targetArch string) string {
	r := strings.NewReplacer(
		"{{os}}", targetOS,
		"{{OS}}", targetOS,
		"{{arch}}", targetArch,
		"{{ARCH}}", targetArch,
	)
	return r.Replace(strings.TrimSpace(pattern))
}

// SelectReleaseAsset chooses the matching binary asset using:
// 1. Explicit pattern (project config or .cicd/asset)
// 2. Smart filename filtering & OS/arch scoring
// 3. ELF header (magic bytes) inspection fallback via HTTP Range probe
func SelectReleaseAsset(ctx context.Context, release *GitHubRelease, explicitPattern, codebasePath, token, targetOS, targetArch string) (*GitHubAsset, error) {
	if release == nil {
		return nil, fmt.Errorf("release is nil")
	}
	if len(release.Assets) == 0 {
		return nil, fmt.Errorf("release '%s' has no uploaded assets", release.TagName)
	}

	if explicitPattern == "" && codebasePath != "" {
		if data, err := os.ReadFile(filepath.Join(codebasePath, ".cicd", "asset")); err == nil {
			explicitPattern = strings.TrimSpace(string(data))
		}
	}

	// Priority 1: Explicit pattern or exact asset name
	if explicitPattern != "" {
		expanded := ExpandAssetPattern(explicitPattern, targetOS, targetArch)
		var matches []GitHubAsset
		for _, a := range release.Assets {
			if a.Name == expanded {
				copyA := a
				return &copyA, nil
			}
		}
		for _, a := range release.Assets {
			if ok, _ := filepath.Match(expanded, a.Name); ok {
				matches = append(matches, a)
			}
		}
		if len(matches) == 1 {
			copyA := matches[0]
			return &copyA, nil
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("asset pattern '%s' matched multiple files in '%s': %s", expanded, release.TagName, joinAssetNames(matches))
		}
		return nil, fmt.Errorf("asset '%s' not found in release '%s' (available: %s)", expanded, release.TagName, joinAssetNames(release.Assets))
	}

	// Priority 2: Filter non-binaries & wrong OSes, then score by OS/arch tokens
	candidates := filterCandidateAssets(release.Assets, targetOS)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no compatible binary assets found in release '%s' for %s/%s (available: %s)",
			release.TagName, targetOS, targetArch, joinAssetNames(release.Assets))
	}
	if len(candidates) == 1 {
		copyA := candidates[0]
		return &copyA, nil
	}

	if winner, ok := scoreAssetCandidates(candidates, targetOS, targetArch); ok {
		return winner, nil
	}

	// Priority 3: ELF magic-byte probe fallback on Linux when filenames are ambiguous
	if targetOS == "linux" {
		var elfMatches []GitHubAsset
		for _, a := range candidates {
			if isTarballName(a.Name) {
				continue
			}
			matched, err := probeAssetMatchesELF(ctx, &a, token, targetArch)
			if err == nil && matched {
				elfMatches = append(elfMatches, a)
			}
		}
		if len(elfMatches) == 1 {
			copyA := elfMatches[0]
			return &copyA, nil
		}
		if len(elfMatches) > 1 {
			return nil, fmt.Errorf("multiple %s/%s binaries found in release '%s': %s — please select one in Release Asset settings",
				targetOS, targetArch, release.TagName, joinAssetNames(elfMatches))
		}
	}

	return nil, fmt.Errorf("could not uniquely identify binary for %s/%s in release '%s' (candidates: %s) — please set Release Asset",
		targetOS, targetArch, release.TagName, joinAssetNames(candidates))
}

func filterCandidateAssets(assets []GitHubAsset, targetOS string) []GitHubAsset {
	skipExts := []string{
		".txt", ".sha256", ".sha512", ".md5", ".sig", ".asc", ".pem",
		".md", ".json", ".yml", ".yaml", ".toml", ".xml",
		".deb", ".rpm", ".apk", ".dmg", ".msi", ".pkg", ".appimage", ".exe",
	}
	wrongOSTokens := []string{"windows", "win32", "win64", "darwin", "macos", "osx", "freebsd", "openbsd", "netbsd", "android"}
	if targetOS == "windows" {
		wrongOSTokens = []string{"linux", "darwin", "macos", "osx", "freebsd", "openbsd", "netbsd"}
	} else if targetOS == "darwin" {
		wrongOSTokens = []string{"linux", "windows", "win32", "win64", "freebsd"}
	}

	var out []GitHubAsset
	for _, a := range assets {
		lower := strings.ToLower(a.Name)
		skip := false
		for _, ext := range skipExts {
			if ext == ".exe" && targetOS == "windows" {
				continue
			}
			if strings.HasSuffix(lower, ext) {
				skip = true
				break
			}
		}
		if skip || strings.HasSuffix(lower, ".zip") && targetOS == "linux" {
			continue
		}
		tokens := splitTokens(lower)
		for _, badOS := range wrongOSTokens {
			if containsToken(tokens, badOS) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, a)
		}
	}
	return out
}

func scoreAssetCandidates(candidates []GitHubAsset, targetOS, targetArch string) (*GitHubAsset, bool) {
	archAliases := map[string][]string{
		"amd64": {"amd64", "x86_64", "x64"},
		"arm64": {"arm64", "aarch64"},
		"arm":   {"armv7", "armv7l", "armhf", "armv6", "arm"},
		"386":   {"386", "i386", "i686", "x86"},
	}

	type scored struct {
		asset GitHubAsset
		score int
	}

	var scoredList []scored
	for _, a := range candidates {
		tokens := splitTokens(strings.ToLower(a.Name))
		score := 0

		// Reject explicit mismatching architectures
		otherArch := false
		for archKey, aliases := range archAliases {
			if archKey == targetArch {
				continue
			}
			for _, alias := range aliases {
				if containsToken(tokens, alias) {
					otherArch = true
					break
				}
			}
			if otherArch {
				break
			}
		}
		if otherArch {
			continue
		}

		if containsToken(tokens, targetOS) {
			score += 10
		}
		for _, alias := range archAliases[targetArch] {
			if containsToken(tokens, alias) {
				score += 20
				break
			}
		}
		if !isTarballName(a.Name) {
			score += 2 // slightly prefer raw binary over tarball if both exist for same target
		}
		if score >= 20 {
			scoredList = append(scoredList, scored{asset: a, score: score})
		}
	}

	if len(scoredList) == 0 {
		return nil, false
	}

	sort.Slice(scoredList, func(i, j int) bool {
		return scoredList[i].score > scoredList[j].score
	})

	if len(scoredList) == 1 || scoredList[0].score > scoredList[1].score {
		winner := scoredList[0].asset
		return &winner, true
	}
	return nil, false
}

func probeAssetMatchesELF(ctx context.Context, asset *GitHubAsset, token, targetArch string) (bool, error) {
	downloadURL := resolveAssetDownloadURL(asset, token)
	if downloadURL == "" {
		return false, fmt.Errorf("missing download URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Range", "bytes=0-63")
	req.Header.Set("User-Agent", "cicd-orchestrator")
	if token != "" && downloadURL == asset.URL {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := newGitHubClient(15*time.Second, req.URL.Host)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, fmt.Errorf("probe HTTP %d", resp.StatusCode)
	}

	buf := make([]byte, 64)
	n, _ := io.ReadFull(resp.Body, buf)
	if n < 20 {
		return false, fmt.Errorf("header too short (%d bytes)", n)
	}

	arch, isELF, err := parseELFHeaderArch(buf[:n])
	if err != nil || !isELF {
		return false, err
	}
	return arch == targetArch, nil
}

// parseELFHeaderArch inspects the 20-byte ELF header directly so 64-byte Range probes work
// without needing section headers at the end of the file.
func parseELFHeaderArch(header []byte) (goArch string, isELF bool, err error) {
	if len(header) < 20 {
		return "", false, fmt.Errorf("insufficient bytes")
	}
	if header[0] != 0x7f || header[1] != 'E' || header[2] != 'L' || header[3] != 'F' {
		return "", false, nil
	}

	var order binary.ByteOrder
	switch elf.Data(header[elf.EI_DATA]) {
	case elf.ELFDATA2LSB:
		order = binary.LittleEndian
	case elf.ELFDATA2MSB:
		order = binary.BigEndian
	default:
		return "", true, fmt.Errorf("unknown ELF endianness: %d", header[elf.EI_DATA])
	}

	machine := elf.Machine(order.Uint16(header[18:20]))
	switch machine {
	case elf.EM_X86_64:
		return "amd64", true, nil
	case elf.EM_AARCH64:
		return "arm64", true, nil
	case elf.EM_ARM:
		return "arm", true, nil
	case elf.EM_386:
		return "386", true, nil
	default:
		return fmt.Sprintf("unknown(%d)", machine), true, nil
	}
}

// VerifyELFFile checks that a downloaded binary matches the target Linux architecture (if ELF).
func VerifyELFFile(filePath, targetOS, targetArch string) error {
	if targetOS != "linux" {
		return nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 64)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return err
	}
	if n >= 2 && buf[0] == '#' && buf[1] == '!' {
		return nil // Shell/script executable
	}
	arch, isELF, err := parseELFHeaderArch(buf[:n])
	if err != nil {
		return err
	}
	if !isELF {
		return fmt.Errorf("downloaded file '%s' is not a Linux ELF executable", filepath.Base(filePath))
	}
	if arch != targetArch {
		return fmt.Errorf("downloaded binary '%s' is for '%s', expected '%s'", filepath.Base(filePath), arch, targetArch)
	}
	return nil
}

// StageReleaseAsset downloads the selected asset into .cicdlog/releases/<releaseHash>/ and prunes old caches.
func StageReleaseAsset(ctx context.Context, cfg *parser.Config, release *GitHubRelease, asset *GitHubAsset, releaseHash string) (stagedPath string, isArchive bool, err error) {
	if releaseHash == "" {
		releaseHash = ComputeReleaseHash(release.TagName, asset)
	}

	cacheRoot := filepath.Join(cfg.ServiceDir, ".cicdlog", "releases")
	releaseDir := filepath.Join(cacheRoot, releaseHash)
	if err := os.MkdirAll(releaseDir, 0755); err != nil {
		return "", false, fmt.Errorf("failed to create release cache dir: %w", err)
	}

	stagedPath = filepath.Join(releaseDir, filepath.Base(asset.Name))
	isArchive = isTarballName(asset.Name)

	// Reuse cached file if already downloaded and non-empty
	if info, statErr := os.Stat(stagedPath); statErr == nil && info.Size() > 0 {
		if !isArchive {
			if vErr := VerifyELFFile(stagedPath, runtime.GOOS, runtime.GOARCH); vErr == nil {
				logger.Info(fmt.Sprintf("♻️  Reusing cached release asset '%s' (%s)", asset.Name, truncHash(releaseHash)), cfg)
				return stagedPath, isArchive, nil
			}
			_ = os.Remove(stagedPath)
		} else {
			logger.Info(fmt.Sprintf("♻️  Reusing cached release archive '%s' (%s)", asset.Name, truncHash(releaseHash)), cfg)
			return stagedPath, isArchive, nil
		}
	}

	downloadURL := resolveAssetDownloadURL(asset, cfg.GitPassword)
	if downloadURL == "" {
		return "", false, fmt.Errorf("asset '%s' has no download URL", asset.Name)
	}

	logger.Info(fmt.Sprintf("📥 Downloading release asset '%s' (tag: %s, hash: %s)...", asset.Name, release.TagName, truncHash(releaseHash)), cfg)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("User-Agent", "cicd-orchestrator")
	if cfg.GitPassword != "" && downloadURL == asset.URL {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+cfg.GitPassword)
	}

	client := newGitHubClient(5*time.Minute, req.URL.Host)
	resp, err := client.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("failed downloading release asset: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", false, fmt.Errorf("asset download returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	tmpPath := stagedPath + ".tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return "", false, err
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return "", false, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return "", false, closeErr
	}

	if err := os.Rename(tmpPath, stagedPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", false, err
	}

	if !isArchive {
		if err := VerifyELFFile(stagedPath, runtime.GOOS, runtime.GOARCH); err != nil {
			_ = os.Remove(stagedPath)
			return "", false, err
		}
		_ = os.Chmod(stagedPath, 0755)
	}

	pruneReleaseCache(cacheRoot, maxCachedReleases, releaseHash)
	logger.Info(fmt.Sprintf("✅ Staged release asset '%s' (%s)", asset.Name, truncHash(releaseHash)), cfg)
	return stagedPath, isArchive, nil
}

// RestoreCachedRelease looks up a locally cached release binary/archive by releaseHash for instant rollback.
func RestoreCachedRelease(cfg *parser.Config, codebasePath, releaseHash string) (string, bool, error) {
	if releaseHash == "" {
		return "", false, nil
	}
	releaseDir := filepath.Join(cfg.ServiceDir, ".cicdlog", "releases", releaseHash)
	entries, err := os.ReadDir(releaseDir)
	if err != nil {
		return "", false, nil
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		stagedPath := filepath.Join(releaseDir, entry.Name())
		isArchive := isTarballName(entry.Name())
		dest, err := PlaceStagedBinary(cfg, codebasePath, stagedPath, entry.Name(), isArchive)
		if err != nil {
			return "", false, err
		}
		return dest, true, nil
	}
	return "", false, nil
}

// PlaceStagedBinary safely places a staged binary (or extracts a .tar.gz archive) into codebasePath.
func PlaceStagedBinary(cfg *parser.Config, codebasePath, stagedPath, assetName string, isArchive bool) (string, error) {
	if isArchive {
		if err := extractTarGzSafely(stagedPath, codebasePath); err != nil {
			return "", fmt.Errorf("failed extracting release archive: %w", err)
		}
		chownCodebaseIfPossible(cfg, codebasePath)
		if cfg.BinaryPath != "" {
			dest, err := safeJoinUnder(codebasePath, cfg.BinaryPath)
			if err != nil {
				return "", err
			}
			_ = os.Chmod(dest, 0755)
			return dest, nil
		}
		return codebasePath, nil
	}

	relTarget := filepath.Base(assetName)
	if strings.TrimSpace(cfg.BinaryPath) != "" {
		relTarget = strings.TrimSpace(cfg.BinaryPath)
	}
	destPath, err := safeJoinUnder(codebasePath, relTarget)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return "", err
	}

	// Copy via temp file + rename so replacement is atomic
	tmpDest := destPath + ".new"
	src, err := os.Open(stagedPath)
	if err != nil {
		return "", err
	}
	defer src.Close()

	dst, err := os.OpenFile(tmpDest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		_ = os.Remove(tmpDest)
		return "", err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmpDest)
		return "", err
	}
	if err := os.Rename(tmpDest, destPath); err != nil {
		_ = os.Remove(tmpDest)
		return "", err
	}
	_ = os.Chmod(destPath, 0755)

	if u, err := user.Lookup(cfg.ServiceUser); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		_ = os.Chown(destPath, uid, gid)
	}

	return destPath, nil
}

func extractTarGzSafely(archivePath, destRoot string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	// Inspect entries first to detect if everything is nested under a single top-level directory
	type tarEntry struct {
		header *tar.Header
		data   []byte
	}
	tr := tar.NewReader(gzr)
	topDirs := make(map[string]bool)
	hasRootCicd := false
	var entries []tarEntry

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(hdr.Name)), "./")
		if clean == "" || clean == "." {
			continue
		}
		if strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
			return fmt.Errorf("unsafe path in archive: %s", hdr.Name)
		}
		parts := strings.Split(clean, "/")
		if parts[0] == ".cicd" {
			hasRootCicd = true
		}
		if len(parts) > 1 || hdr.Typeflag == tar.TypeDir {
			topDirs[parts[0]] = true
		} else {
			topDirs[""] = true
		}

		var content []byte
		if hdr.Typeflag == tar.TypeReg {
			content, err = io.ReadAll(tr)
			if err != nil {
				return err
			}
		}
		entries = append(entries, tarEntry{header: hdr, data: content})
	}

	stripPrefix := ""
	if !hasRootCicd && len(topDirs) == 1 {
		for k := range topDirs {
			if k != "" {
				stripPrefix = k + "/"
			}
		}
	}

	for _, e := range entries {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(e.header.Name)), "./")
		if stripPrefix != "" {
			if clean == strings.TrimSuffix(stripPrefix, "/") {
				continue
			}
			clean = strings.TrimPrefix(clean, stripPrefix)
		}
		if clean == "" || clean == "." {
			continue
		}
		targetPath, err := safeJoinUnder(destRoot, clean)
		if err != nil {
			return err
		}

		switch e.header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
				return err
			}
			mode := os.FileMode(e.header.Mode) & 0777
			if mode == 0 {
				mode = 0644
			}
			if err := os.WriteFile(targetPath, e.data, mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func safeJoinUnder(baseDir, relPath string) (string, error) {
	cleanBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return "", err
	}
	norm := strings.TrimLeft(strings.ReplaceAll(relPath, "\\", "/"), "/")
	target := filepath.Join(cleanBase, filepath.FromSlash(norm))
	targetAbs, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return "", err
	}
	prefix := cleanBase + string(filepath.Separator)
	if targetAbs != cleanBase && !strings.HasPrefix(targetAbs, prefix) {
		return "", fmt.Errorf("security violation: path '%s' escapes codebase directory", relPath)
	}
	return targetAbs, nil
}

func chownCodebaseIfPossible(cfg *parser.Config, path string) {
	if u, err := user.Lookup(cfg.ServiceUser); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		chownRecursive(path, uid, gid)
	}
}

func resolveAssetDownloadURL(asset *GitHubAsset, token string) string {
	if asset == nil {
		return ""
	}
	if token != "" && asset.URL != "" {
		return asset.URL
	}
	if asset.BrowserDownloadURL != "" {
		return asset.BrowserDownloadURL
	}
	return asset.URL
}

func pruneReleaseCache(cacheRoot string, keep int, protectDir string) {
	if keep <= 0 {
		return
	}
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		return
	}
	type dirInfo struct {
		path    string
		modTime time.Time
	}
	var dirs []dirInfo
	for _, e := range entries {
		if !e.IsDir() || e.Name() == protectDir {
			continue
		}
		if info, err := e.Info(); err == nil {
			dirs = append(dirs, dirInfo{
				path:    filepath.Join(cacheRoot, e.Name()),
				modTime: info.ModTime(),
			})
		}
	}
	if len(dirs)+1 <= keep {
		return
	}
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].modTime.After(dirs[j].modTime)
	})
	for i := keep - 1; i < len(dirs); i++ {
		_ = os.RemoveAll(dirs[i].path)
	}
}

func isTarballName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz")
}

func splitTokens(s string) []string {
	normalized := strings.ReplaceAll(strings.ToLower(s), "x86_64", "amd64")
	return strings.FieldsFunc(normalized, func(r rune) bool {
		return r == '-' || r == '_' || r == '.' || r == ' '
	})
}

func containsToken(tokens []string, target string) bool {
	for _, t := range tokens {
		if t == target {
			return true
		}
	}
	return false
}

func joinAssetNames(assets []GitHubAsset) string {
	names := make([]string, 0, len(assets))
	for _, a := range assets {
		names = append(names, a.Name)
	}
	return strings.Join(names, ", ")
}
