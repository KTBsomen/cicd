package actions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const DefaultSelfRepoURL = "https://github.com/KTBsomen/cicd"

type SelfUpdateOptions struct {
	RepoURL        string
	TargetTag      string
	CurrentVersion string
	TargetPath     string
	Token          string
	Force          bool
}

type SelfUpdateResult struct {
	Updated    bool   `json:"updated"`
	OldVersion string `json:"old_version"`
	NewVersion string `json:"new_version"`
	AssetName  string `json:"asset_name"`
	BinaryPath string `json:"binary_path"`
}

// CheckLatestSelfRelease queries GitHub for the latest CICD release tag without downloading.
func CheckLatestSelfRelease(ctx context.Context, repoURL, token, tag string) (*GitHubRelease, error) {
	if strings.TrimSpace(repoURL) == "" {
		repoURL = DefaultSelfRepoURL
	}
	return FetchGitHubRelease(ctx, repoURL, token, tag)
}

// SelfUpdate fetches the matching CICD binary from GitHub Releases and atomically replaces the executable.
func SelfUpdate(ctx context.Context, opts SelfUpdateOptions) (*SelfUpdateResult, error) {
	repoURL := strings.TrimSpace(opts.RepoURL)
	if repoURL == "" {
		repoURL = DefaultSelfRepoURL
	}

	targetPath := strings.TrimSpace(opts.TargetPath)
	if targetPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("failed to resolve current executable path: %w", err)
		}
		if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
			exe = resolved
		}
		targetPath = exe
	}

	rel, err := FetchGitHubRelease(ctx, repoURL, opts.Token, opts.TargetTag)
	if err != nil {
		return nil, err
	}

	curNorm := normalizeVersionTag(opts.CurrentVersion)
	newNorm := normalizeVersionTag(rel.TagName)
	if !opts.Force && curNorm != "" && curNorm != "dev" && newNorm != "" && curNorm == newNorm {
		return &SelfUpdateResult{
			Updated:    false,
			OldVersion: opts.CurrentVersion,
			NewVersion: rel.TagName,
			BinaryPath: targetPath,
		}, nil
	}

	pattern := "cicd-{{os}}-{{arch}}"
	if runtime.GOOS == "windows" {
		pattern += ".exe"
	}
	asset, err := SelectReleaseAsset(ctx, rel, pattern, "", opts.Token, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		// Fallback to generic auto/ELF selection if release uses custom asset naming
		asset, err = SelectReleaseAsset(ctx, rel, "", "", opts.Token, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			return nil, err
		}
	}

	downloadURL := resolveAssetDownloadURL(asset, opts.Token)
	if downloadURL == "" {
		return nil, fmt.Errorf("release asset '%s' has no download URL", asset.Name)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "cicd-orchestrator")
	if opts.Token != "" && downloadURL == asset.URL {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+opts.Token)
	}

	client := newGitHubClient(5*time.Minute, req.URL.Host)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed downloading binary: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("binary download returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	// Stage in the same directory as targetPath so os.Rename is atomic (no EXDEV across mounts).
	tmpPath := targetPath + ".new"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return nil, fmt.Errorf("failed creating staged binary at %s: %w (try running with sudo)", tmpPath, err)
	}
	n, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return nil, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return nil, closeErr
	}
	if n == 0 {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("downloaded binary is empty")
	}

	if isTarballName(asset.Name) {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("expected raw binary for self-update, got archive '%s'", asset.Name)
	}

	if err := VerifyELFFile(tmpPath, runtime.GOOS, runtime.GOARCH); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	_ = os.Chmod(tmpPath, 0755)

	if err := replaceBinaryAtomically(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("failed replacing binary at %s: %w (try running with sudo)", targetPath, err)
	}

	return &SelfUpdateResult{
		Updated:    true,
		OldVersion: opts.CurrentVersion,
		NewVersion: rel.TagName,
		AssetName:  asset.Name,
		BinaryPath: targetPath,
	}, nil
}

func replaceBinaryAtomically(newPath, targetPath string) error {
	if runtime.GOOS == "windows" {
		oldBackup := targetPath + ".old"
		_ = os.Remove(oldBackup)
		if _, err := os.Stat(targetPath); err == nil {
			if err := os.Rename(targetPath, oldBackup); err != nil {
				return err
			}
		}
		if err := os.Rename(newPath, targetPath); err != nil {
			_ = os.Rename(oldBackup, targetPath)
			return err
		}
		return nil
	}
	return os.Rename(newPath, targetPath)
}

func normalizeVersionTag(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	return v
}

