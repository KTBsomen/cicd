package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"gosrc/database"
	"gosrc/logger"
	"gosrc/parser"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// EnsureDependencies checks for essential system tools (like git) and installs them if missing.
func EnsureDependencies() error {
	if _, err := exec.LookPath("git"); err == nil {
		return nil
	}
	logger.Info("Git not found. Attempting automatic installation...", nil)
	if _, err := os.Stat("/usr/bin/apt-get"); err == nil {
		exec.Command("apt-get", "update", "-y").Run()
		return exec.Command("apt-get", "install", "-y", "git").Run()
	} else if _, err := os.Stat("/usr/bin/yum"); err == nil {
		return exec.Command("yum", "install", "-y", "git").Run()
	} else if runtime.GOOS == "windows" {
		return exec.Command("choco", "install", "git", "-y").Run()
	} else if runtime.GOOS == "darwin" {
		return exec.Command("brew", "install", "git").Run()
	} else if _, err := os.Stat("/usr/bin/dnf"); err == nil {
		return exec.Command("dnf", "install", "-y", "git").Run()
	} else if _, err := os.Stat("/usr/bin/pacman"); err == nil {
		return exec.Command("pacman", "-S", "--noconfirm", "git").Run()
	}
	return fmt.Errorf("git is missing and no supported package manager found")
}

// SetupProjectFolder handles the one-time root-level directory setup and ownership transfer.
func SetupProjectFolder(cfg *parser.Config) error {
	path := cfg.ServiceDir
	if !isValidUsername(cfg.ServiceUser) {
		return fmt.Errorf("invalid service username: '%s'", cfg.ServiceUser)
	}
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		logger.Info(fmt.Sprintf("User '%s' not found. Creating...", cfg.ServiceUser), cfg)
		createCmd := exec.Command("useradd", "--system", "--shell", "/usr/sbin/nologin", "-m", cfg.ServiceUser)
		if err := createCmd.Run(); err != nil {
			return fmt.Errorf("failed to create user '%s': %v", cfg.ServiceUser, err)
		}
		u, err = user.Lookup(cfg.ServiceUser)
		if err != nil {
			return fmt.Errorf("user creation succeeded but lookup failed: %v", err)
		}
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("failed to create directory: %v", err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	chownRecursive(path, uid, gid)

	testPath := filepath.Join(path, ".cicdlog")
	testCmd := exec.Command("sudo", "-u", cfg.ServiceUser, "mkdir", "-p", testPath)
	if err := testCmd.Run(); err != nil {
		parentDir := filepath.Dir(path)
		if err := exec.Command("chmod", "+x", parentDir).Run(); err == nil {
			if err := exec.Command("sudo", "-u", cfg.ServiceUser, "mkdir", "-p", testPath).Run(); err == nil {
				logger.Info(fmt.Sprintf("🛠️  Auto-fixed traversal permissions for %s", parentDir), cfg)
			} else {
				return fmt.Errorf("user '%s' cannot write to %s", cfg.ServiceUser, path)
			}
		}
	}
	os.Chown(filepath.Join(path, ".cicdlog"), uid, gid)
	logger.Info(fmt.Sprintf("✅ Project folder prepared at %s for user %s", path, cfg.ServiceUser), cfg)
	return nil
}

// CleanupProjectDir safely deletes a project's deployment directory and sudoers entry.
func CleanupProjectDir(serviceDir, serviceUser string) error {
	if serviceUser != "" {
		_ = RemoveSudoPrivileges(serviceUser)
	}

	trimmed := strings.TrimSpace(serviceDir)
	if trimmed == "" {
		return fmt.Errorf("empty service directory")
	}

	clean := filepath.Clean(trimmed)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return fmt.Errorf("invalid service directory %q: %w", serviceDir, err)
	}

	// Refuse shallow or protected system paths so a bad DB row can never wipe / or /home
	vol := filepath.VolumeName(abs)
	noVol := strings.TrimRight(strings.TrimPrefix(filepath.ToSlash(abs), filepath.ToSlash(vol)), "/")
	if noVol == "" {
		noVol = "/"
	}
	protected := map[string]bool{
		"/": true, "/home": true, "/var": true, "/var/www": true,
		"/etc": true, "/usr": true, "/bin": true, "/sbin": true, "/root": true,
		"/tmp": true, "/opt": true, "/srv": true,
	}
	if protected[strings.ToLower(noVol)] {
		return fmt.Errorf("refusing to delete protected directory: %s", abs)
	}
	// Require at least 2 path components beyond root/volume (e.g. /home/app-abc123)
	rel := strings.Trim(noVol, "/")
	parts := strings.Split(rel, "/")
	if rel == "" || len(parts) < 2 {
		return fmt.Errorf("refusing to delete shallow directory: %s", abs)
	}

	if err := os.RemoveAll(abs); err != nil {
		return fmt.Errorf("failed to remove project directory %s: %w", abs, err)
	}
	return nil
}

// GrantSudoPrivileges creates a temporary sudoers entry that grants NOPASSWD: ALL
// for the service user for the duration of install.sh execution.
// The entry is removed immediately after the script completes (via defer).
// We intentionally grant ALL here (not just the whitelist) because install scripts
// legitimately need broad access: package managers, version managers (n, nvm),
// and any tools they download at runtime. The whitelist is too restrictive for install time.
func GrantSudoPrivileges(username string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	content := fmt.Sprintf("%s ALL=(ALL) NOPASSWD: ALL\n", username)
	sudoersPath := fmt.Sprintf("/etc/sudoers.d/%s", username)
	return os.WriteFile(sudoersPath, []byte(content), 0440)
}

func RemoveSudoPrivileges(username string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return os.Remove(fmt.Sprintf("/etc/sudoers.d/%s", username))
}

func GetFileHash(filePath string) (string, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

func RunAsUser(cfg *parser.Config, command string, args ...string) error {
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		return err
	}
	uidInt, _ := strconv.Atoi(u.Uid)
	gidInt, _ := strconv.Atoi(u.Gid)
	cmd := exec.Command(command, args...)
	cmd.Dir = cfg.ServiceDir
	cmd.Env = append(os.Environ(), "HOME="+u.HomeDir, "USER="+u.Username)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	setPlatformAttributes(cmd, uint32(uidInt), uint32(gidInt))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("command '%s %v' failed: %v", command, args, err)
	}
	return nil
}

// RunAsUserWithContext runs a command with a context timeout (EC-7)
func RunAsUserWithContext(ctx context.Context, cfg *parser.Config, command string, args ...string) error {
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		return err
	}
	uidInt, _ := strconv.Atoi(u.Uid)
	gidInt, _ := strconv.Atoi(u.Gid)
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = cfg.ServiceDir
	cmd.Env = append(os.Environ(), "HOME="+u.HomeDir, "USER="+u.Username)
	setPlatformAttributes(cmd, uint32(uidInt), uint32(gidInt))

	output, err := cmd.CombinedOutput()
	if err != nil {
		outStr := strings.TrimSpace(string(output))
		if cfg.GitPassword != "" {
			outStr = strings.ReplaceAll(outStr, cfg.GitPassword, "****")
		}
		return fmt.Errorf("command '%s %v' failed: %v (output: %s)", command, args, err, outStr)
	}
	return nil
}

// RunHealthCheckWithEnv runs a health check script with CICD env vars injected.
// This allows health.sh to use $CICD_SERVICE_NAME, $CICD_PORT, etc. to decide
// what to check (critical for shared .cicd dirs serving multiple services).
func RunHealthCheckWithEnv(ctx context.Context, cfg *parser.Config, scriptPath string) error {
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		return err
	}
	uidInt, _ := strconv.Atoi(u.Uid)
	gidInt, _ := strconv.Atoi(u.Gid)
	workDir, wErr := ResolveProjectWorkDir(cfg)
	if wErr != nil {
		workDir = filepath.Join(cfg.ServiceDir, "codebase")
	}
	cmd := exec.CommandContext(ctx, "bash", scriptPath)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"HOME="+u.HomeDir,
		"USER="+u.Username,
		"CICD_PORT="+fmt.Sprintf("%d", cfg.Webhook),
		"CICD_SERVICE_NAME="+cfg.ServiceName,
		"CICD_SERVICE_DIR="+cfg.ServiceDir,
		"CICD_CODEBASE_DIR="+filepath.Join(cfg.ServiceDir, "codebase"),
		"CICD_WORK_DIR="+workDir,
		"CICD_LOG_DIR="+filepath.Join(cfg.ServiceDir, ".cicdlog"),
		"CICD_PID_FILE="+filepath.Join(cfg.ServiceDir, ".cicdlog", "app.pid"),
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	setPlatformAttributes(cmd, uint32(uidInt), uint32(gidInt))
	return cmd.Run()
}

// ═══════════════════════════════════════════════════════
//  F12 — Disk Space Check
// ═══════════════════════════════════════════════════════

// checkDiskSpace is implemented in platform-specific files (executor_linux.go, executor_windows.go)

// ═══════════════════════════════════════════════════════
//  F6 — Per-project deploy timeout
// ═══════════════════════════════════════════════════════

func getDeployTimeout(cfg *parser.Config, globalSecs int) time.Duration {
	// Check for per-project override: .cicd/timeout
	if timeoutFile, ok := ResolveProjectCicdFile(cfg, "timeout"); ok {
		if data, err := os.ReadFile(timeoutFile); err == nil {
			if secs, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && secs > 0 {
				return time.Duration(secs) * time.Second
			}
		}
	}
	if globalSecs <= 0 {
		globalSecs = 1800
	}
	return time.Duration(globalSecs) * time.Second
}

// ═══════════════════════════════════════════════════════
//  F11 — Visual Log Separators
// ═══════════════════════════════════════════════════════

func writeSeparator(f *os.File, title, service string) {
	line := "══════════════════════════════════════════════════════════"
	ts := time.Now().Format("2006-01-02 15:04:05")
	fmt.Fprintf(f, "\n%s\n  %s  │  %s  │  %s\n%s\n\n", line, title, service, ts, line)
}

// ═══════════════════════════════════════════════════════
//  SyncRepo — EC-2, EC-7, EC-15
// ═══════════════════════════════════════════════════════

func SyncRepo(cfg *parser.Config, commitHash string) error {
	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")

	// F12: Disk space check
	if err := checkDiskSpace(cfg.ServiceDir); err != nil {
		Notify(cfg, "🚨 Disk Space Critical", fmt.Sprintf("Deployment aborted for '%s': %v", cfg.ServiceName, err))
		return err
	}

	u, _ := user.Lookup(cfg.ServiceUser)
	if u != nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		chownRecursive(cfg.ServiceDir, uid, gid)
	}

	if _, err := os.Stat(codebasePath); os.IsNotExist(err) {
		os.MkdirAll(codebasePath, 0755)
		if u != nil {
			uid, _ := strconv.Atoi(u.Uid)
			gid, _ := strconv.Atoi(u.Gid)
			os.Chown(codebasePath, uid, gid)
		}
	}

	// Safe directory fix
	RunAsUser(cfg, "git", "config", "--global", "--add", "safe.directory", codebasePath)

	// Prepare authenticated URL
	repoURL := cfg.RepoURL
	if cfg.GitUsername != "" && cfg.GitPassword != "" {
		if after, ok := strings.CutPrefix(repoURL, "https://"); ok {
			repoURL = "https://" + cfg.GitUsername + ":" + url.QueryEscape(cfg.GitPassword) + "@" + after
		}
	}

	// EC-7: 10-minute timeout for git operations
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if _, err := os.Stat(filepath.Join(codebasePath, ".git")); os.IsNotExist(err) {
		logger.Info("Cloning repository into codebase/...", cfg)
		// Clean any previous partial/failed clone files in codebase directory
		os.RemoveAll(codebasePath)
		os.MkdirAll(codebasePath, 0755)
		if u != nil {
			uid, _ := strconv.Atoi(u.Uid)
			gid, _ := strconv.Atoi(u.Gid)
			os.Chown(codebasePath, uid, gid)
		}

		oldDir := cfg.ServiceDir
		cfg.ServiceDir = codebasePath
		branchToClone := cfg.Branch
		if branchToClone == "" {
			branchToClone = "main"
		}

		sparseDirs, sparseErr := BuildSparseCheckoutDirs(cfg)
		if sparseErr != nil {
			cfg.ServiceDir = oldDir
			return sparseErr
		}

		var err error
		if len(sparseDirs) > 0 {
			logger.Info(fmt.Sprintf("📂 Sparse cloning monorepo paths: %s", strings.Join(sparseDirs, ", ")), cfg)
			err = RunAsUserWithContext(ctx, cfg, "git", "clone", "--filter=blob:none", "--sparse", "--branch", branchToClone, repoURL, ".")
			if err != nil {
				logger.Warn(fmt.Sprintf("⚠️  sparse clone --branch %s failed: %v. Retrying standard clone...", branchToClone, err), cfg)
				err = RunAsUserWithContext(ctx, cfg, "git", "clone", "--branch", branchToClone, repoURL, ".")
			}
		} else {
			err = RunAsUserWithContext(ctx, cfg, "git", "clone", "--branch", branchToClone, repoURL, ".")
		}
		if err != nil {
			logger.Warn(fmt.Sprintf("⚠️  git clone --branch %s failed: %v. Retrying default branch clone...", branchToClone, err), cfg)
			err = RunAsUserWithContext(ctx, cfg, "git", "clone", repoURL, ".")
		}
		if err == nil && len(sparseDirs) > 0 {
			if spErr := applySparseCheckout(ctx, cfg, codebasePath, sparseDirs); spErr != nil {
				cfg.ServiceDir = oldDir
				return spErr
			}
		}
		if err == nil && commitHash != "" {
			_ = RunAsUserWithContext(ctx, cfg, "git", "checkout", commitHash)
		}
		cfg.ServiceDir = oldDir
		if err != nil {
			return fmt.Errorf("git clone failed: %v", err)
		}
		return nil
	}

	// For existing repo: update remote URL with current credentials
	oldDir := cfg.ServiceDir
	cfg.ServiceDir = codebasePath
	defer func() { cfg.ServiceDir = oldDir }()

	_ = RunAsUserWithContext(ctx, cfg, "git", "remote", "set-url", "origin", repoURL)

	sparseDirs, sparseErr := BuildSparseCheckoutDirs(cfg)
	if sparseErr != nil {
		return sparseErr
	}
	if len(sparseDirs) > 0 {
		if spErr := applySparseCheckout(ctx, cfg, codebasePath, sparseDirs); spErr != nil {
			return spErr
		}
	} else if _, statErr := os.Stat(filepath.Join(codebasePath, ".git", "info", "sparse-checkout")); statErr == nil {
		_ = RunAsUserWithContext(ctx, cfg, "git", "sparse-checkout", "disable")
	}

	branchToFetch := cfg.Branch
	if branchToFetch == "" {
		branchToFetch = "main"
	}

	logger.Info(fmt.Sprintf("🧹 Syncing repository for branch '%s'...", branchToFetch), cfg)

	// Reset local changes
	_ = RunAsUserWithContext(ctx, cfg, "git", "reset", "--hard", "HEAD")

	// Fetch latest from origin
	if err := RunAsUserWithContext(ctx, cfg, "git", "fetch", "origin", branchToFetch); err != nil {
		logger.Warn(fmt.Sprintf("⚠️ git fetch origin %s returned error: %v. Retrying full fetch...", branchToFetch, err), cfg)
		if errFetch := RunAsUserWithContext(ctx, cfg, "git", "fetch", "--all"); errFetch != nil {
			return fmt.Errorf("git fetch failed: %v", errFetch)
		}
	}

	// Reset to target commit or branch tip
	target := "origin/" + branchToFetch
	if commitHash != "" {
		target = commitHash
	}

	if err := RunAsUserWithContext(ctx, cfg, "git", "reset", "--hard", target); err != nil {
		logger.Warn(fmt.Sprintf("⚠️ git reset --hard %s failed: %v. Falling back to origin/%s...", target, err, branchToFetch), cfg)
		if errFallback := RunAsUserWithContext(ctx, cfg, "git", "reset", "--hard", "origin/"+branchToFetch); errFallback != nil {
			return fmt.Errorf("git reset failed: %v", errFallback)
		}
	}

	logger.Info(fmt.Sprintf("✅ Repository synced successfully to %s", target), cfg)
	return nil
}

// applySparseCheckout configures cone-mode sparse checkout (keeping root files + target dirs).
func applySparseCheckout(ctx context.Context, cfg *parser.Config, codebasePath string, sparseDirs []string) error {
	oldDir := cfg.ServiceDir
	cfg.ServiceDir = codebasePath
	defer func() { cfg.ServiceDir = oldDir }()

	args := append([]string{"sparse-checkout", "set", "--cone"}, sparseDirs...)
	if err := RunAsUserWithContext(ctx, cfg, "git", args...); err != nil {
		// Fallback for older Git versions that require explicit init --cone first
		if initErr := RunAsUserWithContext(ctx, cfg, "git", "sparse-checkout", "init", "--cone"); initErr != nil {
			return fmt.Errorf("git sparse-checkout init failed: %w", initErr)
		}
		setArgs := append([]string{"sparse-checkout", "set"}, sparseDirs...)
		if setErr := RunAsUserWithContext(ctx, cfg, "git", setArgs...); setErr != nil {
			return fmt.Errorf("git sparse-checkout set failed: %w", setErr)
		}
	}
	return nil
}

// ═══════════════════════════════════════════════════════
//  RunDeployment — F6, F11, F8
// ═══════════════════════════════════════════════════════

func RunDeployment(cfg *parser.Config) error {
	originalDir := cfg.ServiceDir
	codebasePath := filepath.Join(originalDir, "codebase")
	workDir, err := ResolveProjectWorkDir(cfg)
	if err != nil {
		return err
	}
	logDir := filepath.Join(originalDir, ".cicdlog")
	logPath := filepath.Join(logDir, "deploy.log")

	// F10: Rotate log if needed
	logger.RotateLogIfNeeded(logPath)

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		return fmt.Errorf("failed to open project log: %v", err)
	}
	defer logFile.Close()

	// Get deploy timeout
	timeout := getDeployTimeout(cfg, cfg.DeployTimeout)

	// 1. Run Install Script (if exists and changed)
	installScript, installExists := ResolveProjectCicdFile(cfg, "install.sh")
	if installExists {
		currentHash, _ := GetFileHash(installScript)
		hashFile := filepath.Join(logDir, "install.hash")
		lastHash, _ := os.ReadFile(hashFile)

		if string(lastHash) == currentHash && !cfg.SkipInstallHash {
			logger.Info("⏩ install.sh hasn't changed. Skipping build step.", cfg)
		} else {
			// F11: Write INSTALL separator
			writeSeparator(logFile, "📦 INSTALL PHASE", cfg.ServiceName)
			if err := GrantSudoPrivileges(cfg.ServiceUser); err != nil {
				logger.Error(fmt.Sprintf("⚠️ JIT Sudo failed: %v", err), cfg)
			} else {
				defer RemoveSudoPrivileges(cfg.ServiceUser)
				logger.Info("🔑 Using ASKPASS + JIT NOPASSWD sudo for install.sh", cfg)
			}
			// Determine sudo authentication strategy BEFORE building env so that
			// SUDO_ASKPASS is set correctly in the child process environment.
			askPassValue := "" // will be set below for both strategies
			if cfg.SudoPass != "" {

				// Strategy A: real password via askpass.sh helper.
				// install.sh must use `sudo -A` to pick up SUDO_ASKPASS.
				askPassPath := filepath.Join(logDir, "askpass.sh")
				helperContent := fmt.Sprintf("#!/bin/bash\necho '%s'\n", cfg.SudoPass)
				if err := os.WriteFile(askPassPath, []byte(helperContent), 0700); err != nil {
					logger.Error(fmt.Sprintf("⚠️ Failed to write askpass helper: %v", err), cfg)
				} else {
					// Chown to the service user so sudo can execute it as that user
					if su, err := user.Lookup(cfg.ServiceUser); err == nil {
						uid, _ := strconv.Atoi(su.Uid)
						gid, _ := strconv.Atoi(su.Gid)
						os.Chown(askPassPath, uid, gid)
					}
					defer os.Remove(askPassPath)
					askPassValue = askPassPath
					logger.Info("🔑 Using SudoPass via ASKPASS helper for install.sh", cfg)
				}
			} else {
				// Strategy B: JIT NOPASSWD entry in /etc/sudoers.d/.
				// We still need a dummy askpass so `sudo -A` doesn't fail with
				// "no askpass program specified" before sudo even checks sudoers.
				// For NOPASSWD entries sudo never uses the password output.
				dummyPath := filepath.Join(logDir, "askpass_nopass.sh")
				if err := os.WriteFile(dummyPath, []byte("#!/bin/bash\necho ''\n"), 0755); err == nil {
					defer os.Remove(dummyPath)
					askPassValue = dummyPath
				}

			}

			// Build env AFTER askpass is ready so SUDO_ASKPASS has the correct value.
			env := append(os.Environ(),
				"DEBIAN_FRONTEND=noninteractive",
				"UCF_FORCE_CONFNEW=1",
				"PYTHONUNBUFFERED=1",
				"CICD_PORT="+fmt.Sprintf("%d", cfg.Webhook),
				"CICD_LOG_DIR="+logDir,
				"CICD_PID_FILE="+filepath.Join(logDir, "app.pid"),
				"CICD_SERVICE_NAME=" + cfg.ServiceName,
				"CICD_SERVICE_DIR=" + cfg.ServiceDir,
				"CICD_CODEBASE_DIR=" + codebasePath,
				"CICD_WORK_DIR=" + workDir,
				"CICD_BINARY_PATH=" + cfg.BinaryFullPath,
				"CICD_RELEASE_TAG="+cfg.ReleaseTag,
				"CICD_RELEASE_HASH="+cfg.ReleaseHash,
			)
			// Only set SUDO_ASKPASS when using the askpass helper strategy.
			// For JIT NOPASSWD mode, leaving it unset avoids breaking `sudo -A`.
			if askPassValue != "" {
				env = append(env, "SUDO_ASKPASS="+askPassValue)
			}

			logger.Info(fmt.Sprintf("📋 Config for this deployment: %s", cfg.String()), cfg)

			os.Chmod(installScript, 0755)

			// Patch the install script to inject set -e / set -o pipefail if missing.
			// This ensures command failures inside install.sh cause a non-zero exit,
			// so the executor correctly reports deployment failure instead of success.
			patchedScript := filepath.Join(logDir, "install_patched.sh")
			scriptToRun, _ := patchShellScript(installScript, patchedScript)
			if scriptToRun == patchedScript {
				defer os.Remove(patchedScript)
				logger.Info("🩹 install.sh patched: injected set -e + set -o pipefail", cfg)
			}

			// F6: Run with timeout via context
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			cmd := exec.CommandContext(ctx, "bash", scriptToRun)

			cmd.Dir = workDir
			cmd.Stdout = logFile
			cmd.Stderr = logFile
			cmd.Env = env

			u, _ := user.Lookup(cfg.ServiceUser)
			if u != nil {
				uid, _ := strconv.Atoi(u.Uid)
				gid, _ := strconv.Atoi(u.Gid)
				setPlatformAttributes(cmd, uint32(uid), uint32(gid))
				// Set HOME and USER so scripts resolve ~/ to the service user's
				// home directory, not /root (which is inherited from the root process).
				cmd.Env = append(cmd.Env, "HOME="+u.HomeDir, "USER="+u.Username)
			}

			prepareProcessGroup(cmd)

			if err := cmd.Run(); err != nil {
				if ctx.Err() == context.DeadlineExceeded {
					writeSeparator(logFile, "⏰ TIMEOUT — install.sh killed", cfg.ServiceName)
					logger.Error(fmt.Sprintf("⏰ install.sh exceeded timeout (%v)", timeout), cfg)
					sendNotification(cfg, fmt.Sprintf("⏰ TIMEOUT: install.sh for '%s' exceeded %v", cfg.ServiceName, timeout))
					return fmt.Errorf("install.sh timed out after %v", timeout)
				}
				return fmt.Errorf("install.sh failed: %v (Check .cicdlog/deploy.log)", err)
			}

			os.WriteFile(hashFile, []byte(currentHash), 0644)
			writeSeparator(logFile, "✅ INSTALL COMPLETE", cfg.ServiceName)
			logger.Info("✅ install.sh executed and hash updated", cfg)
		}
	} else {
		logger.Warn("⏩ install.sh not found. Skipping build step.", cfg)
	}

	// 2. Start the application
	writeSeparator(logFile, "🚀 RUN PHASE", cfg.ServiceName)
	logger.Info("⚙️  Launching app via internal Go Process Engine...", cfg)
	if err := StartAppProcess(cfg); err != nil {
		return fmt.Errorf("process start failed: %v", err)
	}

	logger.Info("🚀 Application is now LIVE and managed by Go!", cfg)
	return nil
}

// ═══════════════════════════════════════════════════════
//  F4 — Rollback to Any Commit (and Release Snapshot)
// ═══════════════════════════════════════════════════════

func RollbackToCommit(cfg *parser.Config, commitHash string) error {
	projectID, _ := database.GetProjectIDByDir(cfg.ServiceDir)
	releaseTag := cfg.ReleaseTag
	releaseHash := cfg.ReleaseHash
	if projectID > 0 && releaseTag == "" && releaseHash == "" {
		if t, h, err := database.GetReleaseForCommit(projectID, commitHash, ""); err == nil {
			releaseTag = t
			releaseHash = h
		}
	}
	return RollbackToDeployment(cfg, commitHash, releaseTag, releaseHash)
}

// RollbackToDeployment restores both the target Git commit and its matching release binary.
func RollbackToDeployment(cfg *parser.Config, commitHash, releaseTag, releaseHash string) error {
	Notify(cfg, "⏪ Manual Rollback", fmt.Sprintf("Initiating rollback for service '%s' to commit %s", cfg.ServiceName, truncHash(commitHash)))
	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")
	logPath := filepath.Join(cfg.ServiceDir, ".cicdlog", "deploy.log")
	logFile, _ := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if logFile != nil {
		writeSeparator(logFile, "⏪ ROLLBACK TO "+truncHash(commitHash), cfg.ServiceName)
		logFile.Close()
	}

	// Update deploy status
	projectID, _ := database.GetProjectIDByDir(cfg.ServiceDir)
	database.SetDeployStatusByDir(cfg.ServiceDir, "deploying")

	// 1. Stop current process
	StopAppProcess(cfg.ServiceDir)

	// 2. Git operations with timeout
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	oldDir := cfg.ServiceDir
	cfg.ServiceDir = codebasePath

	// EC-15: Unshallow if needed for old commits
	RunAsUserWithContext(ctx, cfg, "git", "fetch", "--unshallow")
	RunAsUserWithContext(ctx, cfg, "git", "fetch", "origin")
	RunAsUserWithContext(ctx, cfg, "git", "checkout", commitHash)

	// EC-11: Full clean for rollback only (removes node_modules etc.)
	// EC-14: Only clean if install.sh differs
	hashFile := filepath.Join(oldDir, ".cicdlog", "install.hash")
	cfg.ServiceDir = oldDir
	installFile, _ := ResolveProjectCicdFile(cfg, "install.sh")
	newInstallHash, _ := GetFileHash(installFile)
	oldInstallHash, _ := os.ReadFile(hashFile)

	if string(oldInstallHash) != newInstallHash {
		logger.Info("🧹 install.sh differs — running full clean for rollback", cfg)
		cfg.ServiceDir = codebasePath
		RunAsUserWithContext(ctx, cfg, "git", "clean", "-fdx")
		cfg.ServiceDir = oldDir
		os.Remove(hashFile) // Force reinstall
	}

	// 2b. Restore matching release binary (local cache first, then GitHub Release tag)
	cfg.ReleaseTag = releaseTag
	cfg.ReleaseHash = releaseHash
	cfg.BinaryFullPath = ""
	workDir, wErr := ResolveProjectWorkDir(cfg)
	if wErr != nil {
		workDir = codebasePath
	}
	if IsReleaseModeEnabled(cfg, workDir) || IsReleaseModeEnabled(cfg, codebasePath) {
		restoredPath, ok, err := RestoreCachedRelease(cfg, workDir, releaseHash)
		if err != nil {
			logger.Warn(fmt.Sprintf("⚠️ Cached release restore failed: %v — trying GitHub Release", err), cfg)
		}
		if ok {
			cfg.BinaryFullPath = restoredPath
			logger.Info(fmt.Sprintf("♻️  Restored cached release binary (%s) for rollback", truncHash(releaseHash)), cfg)
		} else {
			placedPath, relTag, relHash, _, errRel := syncAndPlaceReleaseBinary(cfg, workDir, releaseTag)
			if errRel != nil {
				logger.Error("Rollback release fetch failed: "+errRel.Error(), cfg)
				database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
				sendNotification(cfg, fmt.Sprintf("🔥 Rollback FAILED for '%s' to %s: %v", cfg.ServiceName, truncHash(commitHash), errRel))
				return errRel
			}
			cfg.ReleaseTag = relTag
			cfg.ReleaseHash = relHash
			cfg.BinaryFullPath = placedPath
		}
	}

	// Rollbacks must always execute install.sh to ensure environment consistency (EC-11 / EC-14)
	cfg.SkipInstallHash = true

	// 3. Run deployment
	if err := RunDeployment(cfg); err != nil {
		logger.Error("Rollback deployment failed: "+err.Error(), cfg)
		database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
		sendNotification(cfg, fmt.Sprintf("🔥 Rollback FAILED for '%s' to %s: %v", cfg.ServiceName, truncHash(commitHash), err))
		return err
	}

	// 4. Update history
	if projectID > 0 {
		database.MarkDeploymentRolledBack(projectID, commitHash, cfg.ReleaseHash)
		database.SetCurrentDeployment(projectID, commitHash, cfg.ReleaseHash)
	}
	database.UpdateCommitHashLocal(cfg.ServiceDir, commitHash)
	database.UpdateLastReleaseInfo(cfg.ServiceDir, cfg.ReleaseTag, cfg.ReleaseHash)

	// 5. Post-deploy health check
	go PostDeployHealthCheck(cfg, commitHash, "rollback", 1)

	logger.Info(fmt.Sprintf("⏪ Rollback to %s complete", truncHash(commitHash)), cfg)
	return nil
}

// ═══════════════════════════════════════════════════════
//  F8 — Post-Deploy Health Check + Auto-Rollback
// ═══════════════════════════════════════════════════════

// PostDeployHealthCheck waits 15s then verifies the process is alive.
// depth parameter prevents infinite rollback loops (max depth 1).
func PostDeployHealthCheck(cfg *parser.Config, hash, trigger string, depth int) {
	// EC-8: Skip for install-only or externally managed
	runMode := GetRunMode(cfg.ServiceDir)
	if runMode == RunModeInstallOnly {
		database.SetDeployStatusByDir(cfg.ServiceDir, "installed")
		return
	}

	time.Sleep(15 * time.Second)

	projectID, _ := database.GetProjectIDByDir(cfg.ServiceDir)

	alive := false
	restarts := 0

	// Check for custom health check script
	if healthScript, ok := ResolveProjectCicdFile(cfg, "health.sh"); ok {
		logger.Info(fmt.Sprintf("🩺 Found custom health check script at %s. Executing...", healthScript), cfg)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		os.Chmod(healthScript, 0755)

		err := RunHealthCheckWithEnv(ctx, cfg, healthScript)
		if err == nil {
			alive = true
			logger.Info("✅ Custom health check script passed successfully!", cfg)
		} else {
			logger.Error(fmt.Sprintf("❌ Custom health check script failed: %v", err), cfg)
		}
	} else {
		// Fallback to default process tier checks
		var aliveStatus bool
		aliveStatus, _, _, restarts = GetProcessStatus(cfg.ServiceDir)
		alive = aliveStatus

		// Note: we intentionally do NOT fail the health check just because restarts > 0.
		// A single crash-and-recover during the port-binding transition window (old process
		// not yet released its port when new one starts) is normal and self-healing.
		// We only care that the process IS alive 15 seconds after deploy.
		if alive && restarts > 0 {
			logger.Warn(fmt.Sprintf("⚠️  Service '%s' restarted %d time(s) after deploy but is now alive — marking as running.", cfg.ServiceName, restarts), cfg)
		}
	}

	if alive {
		if projectID > 0 {
			database.SetCurrentDeployment(projectID, hash, cfg.ReleaseHash)
		}
		status := "running"
		if runMode == RunModeDelegating {
			status = "externally_managed"
		}
		database.SetDeployStatusByDir(cfg.ServiceDir, status)
		logger.Info(fmt.Sprintf("✅ Health check PASSED for %s (commit %s)", cfg.ServiceName, truncHash(hash)), cfg)
		Notify(cfg, "✅ Deployment Success", fmt.Sprintf("Service '%s' is running (commit %s). Trigger: %s", cfg.ServiceName, truncHash(hash), trigger))
		return
	}

	// Health check failed
	logger.Error(fmt.Sprintf("⚠️  HEALTH CHECK FAILED for %s after 15s", cfg.ServiceName), cfg)
	database.SetDeployStatusByDir(cfg.ServiceDir, "failed")

	// Auto-rollback if we have a previous good snapshot (either different commit or different release binary)
	if depth < 1 && projectID > 0 {
		prevHash, prevRelTag, prevRelHash, err := database.GetPreviousCurrentDeployment(projectID)
		if err == nil && prevHash != "" && (prevHash != hash || (prevRelHash != "" && prevRelHash != cfg.ReleaseHash)) {
			logger.Warn(fmt.Sprintf("⏪ Auto-rolling back to previous commit %s (release %s)...", truncHash(prevHash), truncHash(prevRelHash)), cfg)
			Notify(cfg, "⚠️ Health Check Failed", fmt.Sprintf("Service '%s' failed health check. Auto-rolling back to commit %s.", cfg.ServiceName, truncHash(prevHash)))
			RollbackToDeployment(cfg, prevHash, prevRelTag, prevRelHash)
			return
		}
	}

	Notify(cfg, "🔥 Deployment Critical", fmt.Sprintf("Service '%s' failed health check and no rollback target is available. Manual intervention required.", cfg.ServiceName))
}

// ═══════════════════════════════════════════════════════
//  RunCustomCommand — unchanged
// ═══════════════════════════════════════════════════════

func RunCustomCommand(cfg *parser.Config, command string) (string, error) {
	if !isValidUsername(cfg.ServiceUser) {
		return "", fmt.Errorf("invalid service user")
	}
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		return "", err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = cfg.ServiceDir
	setPlatformAttributes(cmd, uint32(uid), uint32(gid))
	cmd.Env = append(os.Environ(), "HOME="+u.HomeDir, "USER="+cfg.ServiceUser)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func isValidUsername(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

// GetRepoHash returns the current HEAD commit hash of the project's codebase
func GetRepoHash(cfg *parser.Config) (string, error) {
	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")
	u, err := user.Lookup(cfg.ServiceUser)
	if err != nil {
		return "", err
	}
	uidInt, _ := strconv.Atoi(u.Uid)
	gidInt, _ := strconv.Atoi(u.Gid)
	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = codebasePath
	cmd.Env = append(os.Environ(), "HOME="+u.HomeDir, "USER="+u.Username)
	setPlatformAttributes(cmd, uint32(uidInt), uint32(gidInt))
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git rev-parse failed: %v (output: %s)", err, string(output))
	}
	return strings.TrimSpace(string(output)), nil
}

func syncAndPlaceReleaseBinary(cfg *parser.Config, codebasePath, targetTag string) (placedPath, releaseTag, releaseHash, assetName string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	rel, err := FetchGitHubRelease(ctx, cfg.RepoURL, cfg.GitPassword, targetTag)
	if err != nil {
		return "", "", "", "", err
	}
	asset, err := SelectReleaseAsset(ctx, rel, "", codebasePath, cfg.GitPassword, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", "", "", "", err
	}
	releaseHash = ComputeReleaseHash(rel.TagName, asset)
	stagedPath, isArchive, err := StageReleaseAsset(ctx, cfg, rel, asset, releaseHash)
	if err != nil {
		return "", "", "", "", err
	}

	// Stop existing process before overwriting binary inside codebase/ to avoid ETXTBSY
	StopAppProcess(cfg.ServiceDir)

	placedPath, err = PlaceStagedBinary(cfg, codebasePath, stagedPath, asset.Name, isArchive)
	if err != nil {
		return "", "", "", "", err
	}
	return placedPath, rel.TagName, releaseHash, asset.Name, nil
}

// FullDeployPipeline is the standard deployment function used by the queue.
func FullDeployPipeline(cfg *parser.Config, commitHash, commitMsg string) {
	Notify(cfg, "🚀 Deployment Started", fmt.Sprintf("Triggering build for %s on branch %s", cfg.ServiceName, cfg.Branch))
	projectID, _ := database.GetProjectIDByDir(cfg.ServiceDir)
	database.SetDeployStatusByDir(cfg.ServiceDir, "deploying")

	if err := SyncRepo(cfg, commitHash); err != nil {
		logger.Error("Sync Failed: "+err.Error(), cfg)
		database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
		Notify(cfg, "🔥 Sync Failed", fmt.Sprintf("Repository synchronization failed for '%s': %v", cfg.ServiceName, err))
		return
	}

	trigger := "webhook"
	// If hash is missing (e.g. manual create or release trigger), detect it after sync
	if commitHash == "" {
		trigger = "manual"
		if h, err := GetRepoHash(cfg); err == nil {
			commitHash = h
		}
	}

	codebasePath := filepath.Join(cfg.ServiceDir, "codebase")
	workDir, wErr := ResolveProjectWorkDir(cfg)
	if wErr != nil {
		logger.Error("Invalid Subdir: "+wErr.Error(), cfg)
		database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
		return
	}
	if IsReleaseModeEnabled(cfg, workDir) || IsReleaseModeEnabled(cfg, codebasePath) {
		placedPath, relTag, relHash, assetName, err := syncAndPlaceReleaseBinary(cfg, workDir, cfg.ReleaseTag)
		if err != nil {
			logger.Error("Release Fetch Failed: "+err.Error(), cfg)
			database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
			Notify(cfg, "🔥 Release Fetch Failed", fmt.Sprintf("Release binary sync failed for '%s': %v", cfg.ServiceName, err))
			return
		}
		cfg.ReleaseTag = relTag
		cfg.ReleaseHash = relHash
		cfg.BinaryFullPath = placedPath
		if commitMsg == "" {
			commitMsg = fmt.Sprintf("Release %s (%s)", relTag, assetName)
		}
		logger.Info(fmt.Sprintf("📦 Release binary ready: %s (tag: %s, release: %s)", placedPath, relTag, truncHash(relHash)), cfg)
	}

	// Record commit + release snapshot in history
	if projectID > 0 {
		database.AddDeploymentToHistory(projectID, commitHash, cfg.ReleaseTag, cfg.ReleaseHash, commitMsg, trigger)
	}

	if err := RunDeployment(cfg); err != nil {
		logger.Error("Deployment Failed: "+err.Error(), cfg)
		database.SetDeployStatusByDir(cfg.ServiceDir, "failed")
		Notify(cfg, "🔥 Build Failed", fmt.Sprintf("Deployment script or installation failed for '%s': %v", cfg.ServiceName, err))

		// Auto-rollback if we have a previous good snapshot
		if projectID > 0 {
			prevHash, prevRelTag, prevRelHash, errPrev := database.GetPreviousCurrentDeployment(projectID)
			if errPrev == nil && prevHash != "" && (prevHash != commitHash || (prevRelHash != "" && prevRelHash != cfg.ReleaseHash)) {
				logger.Warn(fmt.Sprintf("⏪ Auto-rolling back to previous stable commit %s (release %s) due to build failure...", truncHash(prevHash), truncHash(prevRelHash)), cfg)
				Notify(cfg, "⚠️ Build Failure Rollback", fmt.Sprintf("Service '%s' failed to build. Auto-rolling back to previous commit %s.", cfg.ServiceName, truncHash(prevHash)))
				RollbackToDeployment(cfg, prevHash, prevRelTag, prevRelHash)
				return
			}
		}
		return
	}

	database.UpdateCommitHashLocal(cfg.ServiceDir, commitHash)
	database.UpdateLastCommitInfo(cfg.ServiceDir, commitHash, commitMsg)
	database.UpdateLastReleaseInfo(cfg.ServiceDir, cfg.ReleaseTag, cfg.ReleaseHash)

	go PostDeployHealthCheck(cfg, commitHash, trigger, 0)
}

// chownRecursive recursively changes file and directory ownership
func chownRecursive(path string, uid, gid int) {
	_ = filepath.Walk(path, func(name string, info os.FileInfo, err error) error {
		if err == nil {
			_ = os.Chown(name, uid, gid)
		}
		return nil
	})
}
