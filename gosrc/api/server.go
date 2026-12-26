package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"gosrc/actions"
	"gosrc/database"
	"gosrc/deploypath"
	"gosrc/logger"
	"gosrc/parser"
	"math"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"bufio"
	"encoding/json"
	"io"
	"os/user"
	"strings"

	"gosrc/terminal"

	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/gofiber/fiber/v3/middleware/limiter"
	"github.com/golang-jwt/jwt/v5"
	gnet "github.com/shirou/gopsutil/v4/net"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/valyala/fasthttp"
)

//go:embed dashboard.html
var dashboardHTML []byte

// jwtSecret is loaded from DB or env at startup (IF-2)
var jwtSecret []byte

var terminalUpgrader = websocket.FastHTTPUpgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin: func(ctx *fasthttp.RequestCtx) bool {
		return true
	},
}

// StartUnifiedServer launches the single-port Gateway for Webhooks & Dashboard
func StartUnifiedServer(cfg *parser.Config) {
	// IF-2: Load JWT secret from DB or generate fresh
	jwtSecret = database.GetJWTSecret()

	app := fiber.New(fiber.Config{
		BodyLimit: 2 * 1024 * 1024,
	})

	app.Use(limiter.New(limiter.Config{
		Max:        20,
		Expiration: 1 * time.Minute,
	}))

	app.Use(cors.New(cors.Config{
		AllowOrigins: []string{"*"},
		AllowMethods: []string{"GET", "POST", "PUT", "DELETE"},
	}))

	// 0. HEALTH CHECK
	app.Get("/", func(c fiber.Ctx) error {
		c.Set("Content-Type", "text/html")
		return c.Send([]byte("CICD Unified Gateway is LIVE!\n\nAccess the Dashboard at: <a href='/dashboard'>/dashboard</a>"))
	})

	// --- 1. WEBHOOK ROUTES ---
	app.Post("/", func(c fiber.Ctx) error {
		return handleWebhookDeploy(c, cfg)
	})
	app.Post("/webhook/deploy", func(c fiber.Ctx) error {
		return handleWebhookDeploy(c, cfg)
	})

	// --- 2. DASHBOARD & AUTH ---
	app.Get("/dashboard", func(c fiber.Ctx) error {
		c.Set("Content-Type", "text/html")
		return c.Send(dashboardHTML)
	})

	// B1: Token-based login for first run
	app.Post("/auth/token-login", func(c fiber.Ctx) error {
		type request struct {
			Token string `json:"token"`
		}
		var req request
		if err := c.Bind().Body(&req); err != nil {
			return c.Status(400).SendString("Invalid request")
		}
		valid, err := database.ValidateSetupToken(req.Token)
		if !valid {
			errMsg := "Invalid token"
			if err != nil {
				errMsg = err.Error()
			}
			return c.Status(401).JSON(fiber.Map{"error": errMsg})
		}
		// Generate JWT
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"role": "admin",
			"exp":  time.Now().Add(24 * time.Hour).Unix(),
		})
		tokenString, _ := token.SignedString(jwtSecret)
		actions.Notify(cfg, "🔑 Security: Login Success", fmt.Sprintf("Admin session started via Setup Token from IP: %s", c.IP()))
		return c.JSON(fiber.Map{"token": tokenString, "message": "Authenticated via setup token"})
	})

	app.Post("/auth/magic-link", func(c fiber.Ctx) error {
		type request struct {
			Email string `json:"email"`
		}
		var req request
		if err := c.Bind().Body(&req); err != nil {
			return c.Status(400).SendString("Invalid")
		}
		if req.Email != cfg.AdminEmail {
			return c.Status(401).SendString("Unauthorized")
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"email": req.Email,
			"exp":   time.Now().Add(time.Minute * 15).Unix(),
		})
		tokenString, _ := token.SignedString(jwtSecret)
		magicLink := fmt.Sprintf("http://%s:%d/auth/verify?token=%s", cfg.PublicIP, cfg.Webhook, tokenString)
		logger.SendMail(cfg, "Dashboard Login Link", magicLink)
		logger.Info("📧 MAGIC LINK: "+magicLink, cfg)
		actions.Notify(cfg, "📧 Security: Magic Link Requested", fmt.Sprintf("A login link was requested for %s from IP: %s", req.Email, c.IP()))
		return c.SendString("Sent")
	})

	app.Get("/auth/verify", func(c fiber.Ctx) error {
		tokenString := c.Query("token")
		token, err := jwt.Parse(tokenString, func(t *jwt.Token) (interface{}, error) { return jwtSecret, nil })
		if err != nil || !token.Valid {
			return c.Status(401).SendString("Invalid")
		}
		c.Set("Content-Type", "text/html")
		return c.SendString(fmt.Sprintf(`<script>localStorage.setItem('cicd_token', '%s'); window.location.href='/dashboard';</script>`, tokenString))
	})

	// --- 3. PROTECTED API ROUTES ---
	api := app.Group("/api", authMiddleware)

	api.Get("/fleet", func(c fiber.Ctx) error {
		ips, err := database.GetUniqueServerIPs(cfg)
		if err != nil {
			// MongoDB unreachable — fall back to just the local node
			ips = nil
		}
		// Always ensure this gateway's own IP is present in the fleet list
		// so the dashboard is never empty on first install (before any MongoDB registration).
		localIP := cfg.PublicIP
		if localIP == "" {
			localIP = parser.GetPublicIP()
		}
		found := slices.Contains(ips, localIP)
		if !found && localIP != "" {
			ips = append([]string{localIP}, ips...)
		}
		return c.JSON(ips)
	})

	// F14: Projects with resource stats
	api.Get("/projects", func(c fiber.Ctx) error {
		projects, err := database.GetAllProjects()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}

		type projectStatus struct {
			database.Project
			IsRunning  bool     `json:"is_running"`
			PID        int      `json:"pid"`
			Uptime     string   `json:"uptime"`
			CPUPercent float64  `json:"cpu_percent"`
			MemoryMB   float64  `json:"memory_mb"`
			Ports      []uint32 `json:"ports"`
		}

		var enriched []projectStatus
		for _, p := range projects {
			isRunning, pid, uptime, _ := actions.GetProcessStatus(p.ServiceDir)
			ps := projectStatus{
				Project:   p,
				IsRunning: isRunning,
				PID:       pid,
				Uptime:    uptime,
			}
			// F14: Get resource stats for running processes
			if isRunning && pid > 0 {
				ps.CPUPercent, ps.MemoryMB = getProcessStats(pid)
				ps.Ports = getProcessListeningPorts(int32(pid))
			}
			enriched = append(enriched, ps)
		}
		return c.JSON(enriched)
	})

	api.Post("/projects", func(c fiber.Ctx) error {
		type CreateRequest struct {
			RepoURL       string `json:"repo_url"`
			Branch        string `json:"branch"`
			ServiceName   string `json:"service_name"`
			ServiceUser   string `json:"service_user"`
			BaseDir       string `json:"base_dir"`
			AdminEmail    string `json:"admin_email"`
			GitUsername   string `json:"git_username"`
			GitPassword   string `json:"git_password"`
			WebhookSecret string `json:"webhook_secret"`
			WebhookPort   int    `json:"webhook_port"`
			MongoDBURI    string `json:"mongodb_uri"`
			SMTPHost      string `json:"smtp_host"`
			SMTPPort      int    `json:"smtp_port"`
			SMTPUser      string `json:"smtp_user"`
			SMTPPass      string `json:"smtp_pass"`
			SudoPass      string `json:"sudo_pass"`
			PublicIP      string `json:"public_ip"`
			DeployMode    string `json:"deploy_mode"`
			ReleaseAsset  string `json:"release_asset"`
			BinaryPath    string `json:"binary_path"`
			Subdir        string `json:"subdir"`
			SharedPaths   string `json:"shared_paths"`
		}
		var req CreateRequest
		if err := c.Bind().JSON(&req); err != nil {
			return c.Status(400).SendString("Invalid request format")
		}
		if req.RepoURL == "" || req.ServiceName == "" {
			return c.Status(400).SendString("Missing required fields: repo_url, service_name, service_user")
		}
		if req.ServiceUser == "" {

			// Generate clean slug from project name
			slug := deploypath.Slugify(req.ServiceName)

			// Generate random suffix to avoid any collisions
			suffix, err := deploypath.RandomHex(6)
			if err != nil {
				logger.Error(fmt.Sprintf("failed to generate random hex: %v", err), cfg)
				suffix = strconv.Itoa(rand.Intn(1000000))
			}

			serviceUserName := fmt.Sprintf("%s-%s", slug, suffix)
			req.ServiceUser = "cicd_usr_" + serviceUserName
		}
		if req.Branch == "" {
			req.Branch = "main"
		}
		if req.BaseDir == "" {
			req.BaseDir = cfg.ServiceDir
		}

		// EC-16: Port conflict check (only if a specific port is requested)
		if req.WebhookPort > 0 {
			existing, _ := database.CheckPortConflict(req.WebhookPort, 0)
			if existing != "" {
				return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("Port %d already in use by project '%s'", req.WebhookPort, existing)})
			}
		}

		existingPaths, _ := database.GetAllDeploymentPaths()
		res, err := deploypath.ResolveDeploymentPath(deploypath.Config{
			ServiceUser:         req.ServiceUser,
			BaseDir:             req.BaseDir,
			ProjectName:         req.ServiceName,
			ExistingDeployments: existingPaths,
		})
		if err != nil {
			return c.Status(500).SendString("Path Resolution Failed: " + err.Error())
		}

		projectCfg := *cfg
		projectCfg.RepoURL = req.RepoURL
		projectCfg.Branch = req.Branch
		projectCfg.ServiceName = req.ServiceName
		projectCfg.ServiceUser = req.ServiceUser
		projectCfg.ServiceDir = res.FinalPath
		if req.AdminEmail != "" {
			projectCfg.AdminEmail = req.AdminEmail
		}
		if req.GitUsername != "" {
			projectCfg.GitUsername = req.GitUsername
		}
		if req.GitPassword != "" {
			projectCfg.GitPassword = req.GitPassword
		}
		if req.PublicIP == "" {
			req.PublicIP = cfg.PublicIP // Use the server's own detected IP as default
		}

		// Validate IP format (simple check)
		if net.ParseIP(req.PublicIP) == nil && req.PublicIP != "localhost" && req.PublicIP != "127.0.0.1" {
			return c.Status(400).JSON(fiber.Map{"error": "Invalid Public IP address format"})
		}

		if req.PublicIP != "" {
			projectCfg.PublicIP = req.PublicIP
		}
		if req.SudoPass != "" {
			projectCfg.SudoPass = req.SudoPass
		}
		if req.WebhookPort > 0 {
			projectCfg.Webhook = req.WebhookPort
		}
		if req.WebhookSecret != "" {
			projectCfg.WebhookSecret = req.WebhookSecret
		}
		if req.DeployMode != "" {
			projectCfg.DeployMode = req.DeployMode
		}
		if req.ReleaseAsset != "" {
			projectCfg.ReleaseAsset = req.ReleaseAsset
		}
		if req.BinaryPath != "" {
			projectCfg.BinaryPath = req.BinaryPath
		}
		if req.Subdir != "" {
			normSub, err := actions.NormalizeSubdir(req.Subdir)
			if err != nil {
				return c.Status(400).JSON(fiber.Map{"error": err.Error()})
			}
			projectCfg.Subdir = normSub
		}
		if req.SharedPaths != "" {
			parsedShared, err := actions.ParseSharedPaths(req.SharedPaths)
			if err != nil {
				return c.Status(400).JSON(fiber.Map{"error": err.Error()})
			}
			projectCfg.SharedPaths = strings.Join(parsedShared, ",")
		}

		if err := actions.SetupProjectFolder(&projectCfg); err != nil {
			return c.Status(500).SendString("Folder Setup Failed: " + err.Error())
		}
		database.RegisterProject(&projectCfg)
		database.RegisterToMongo(&projectCfg)

		// Use deployment queue
		actions.EnqueueDeployment(&projectCfg, "", "", actions.FullDeployPipeline)

		return c.Status(201).JSON(fiber.Map{
			"message":     "Project created and deployment started",
			"service_dir": projectCfg.ServiceDir,
		})
	})

	api.Put("/projects/:id", func(c fiber.Ctx) error {
		id := c.Params("id")
		project, err := database.GetProjectByID(id)
		if err != nil {
			return c.Status(404).SendString("Project not found")
		}

		// Use *string pointers: nil = "not sent, keep current value"
		//                        "" = "explicitly cleared"
		type UpdateRequest struct {
			RepoURL       *string `json:"repo_url"`
			Branch        *string `json:"branch"`
			ServiceName   *string `json:"service_name"`
			ServiceUser   *string `json:"service_user"`
			AdminEmail    *string `json:"admin_email"`
			GitUsername   *string `json:"git_username"`
			GitPassword   *string `json:"git_password"`
			WebhookPort   *int    `json:"webhook_port"`
			PublicIP      *string `json:"public_ip"`
			SudoPass      *string `json:"sudo_pass"`
			WebhookSecret *string `json:"webhook_secret"`
			MongoDBURI    *string `json:"mongodb_uri"`
			DeployMode    *string `json:"deploy_mode"`
			ReleaseAsset  *string `json:"release_asset"`
			BinaryPath    *string `json:"binary_path"`
			Subdir        *string `json:"subdir"`
			SharedPaths   *string `json:"shared_paths"`
		}

		var req UpdateRequest
		if err := c.Bind().JSON(&req); err != nil {
			return c.Status(400).SendString("Invalid request format")
		}

		// Model after existing but update only sent fields
		appCfg, err := project.ToConfig()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}

		// For each field: if the pointer is non-nil (field was sent), apply the value.
		// An empty string explicitly clears the field (e.g., removing SudoPass).
		if req.RepoURL != nil {
			appCfg.RepoURL = *req.RepoURL
		}
		if req.Branch != nil {
			appCfg.Branch = *req.Branch
		}
		if req.ServiceName != nil {
			appCfg.ServiceName = *req.ServiceName
		}
		if req.ServiceUser != nil {
			appCfg.ServiceUser = *req.ServiceUser
		}
		if req.AdminEmail != nil {
			appCfg.AdminEmail = *req.AdminEmail
		}
		if req.GitUsername != nil {
			appCfg.GitUsername = *req.GitUsername
		}
		if req.GitPassword != nil {
			appCfg.GitPassword = *req.GitPassword
		}
		if req.PublicIP != nil {
			appCfg.PublicIP = *req.PublicIP
		}
		if req.SudoPass != nil {
			appCfg.SudoPass = *req.SudoPass
		}
		if req.WebhookSecret != nil {
			appCfg.WebhookSecret = *req.WebhookSecret
		}
		if req.MongoDBURI != nil {
			appCfg.MongoDBURI = *req.MongoDBURI
		}
		if req.DeployMode != nil {
			appCfg.DeployMode = *req.DeployMode
		}
		if req.ReleaseAsset != nil {
			appCfg.ReleaseAsset = *req.ReleaseAsset
		}
		if req.BinaryPath != nil {
			appCfg.BinaryPath = *req.BinaryPath
		}
		if req.Subdir != nil {
			normSub, err := actions.NormalizeSubdir(*req.Subdir)
			if err != nil {
				return c.Status(400).JSON(fiber.Map{"error": err.Error()})
			}
			appCfg.Subdir = normSub
		}
		if req.SharedPaths != nil {
			parsedShared, err := actions.ParseSharedPaths(*req.SharedPaths)
			if err != nil {
				return c.Status(400).JSON(fiber.Map{"error": err.Error()})
			}
			appCfg.SharedPaths = strings.Join(parsedShared, ",")
		}

		// Port conflict check
		if req.WebhookPort != nil && *req.WebhookPort > 0 {
			existing, _ := database.CheckPortConflict(*req.WebhookPort, project.ID)
			if existing != "" {
				return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("Port %d already in use by project '%s'", *req.WebhookPort, existing)})
			}
			appCfg.Webhook = *req.WebhookPort
		}

		if err := database.UpdateProject(id, appCfg); err != nil {
			return c.Status(500).SendString(err.Error())
		}

		// Trigger a redeploy with the updated config so changes take effect immediately.
		// This is equivalent to clicking "Deploy" after saving.
		actions.EnqueueDeployment(appCfg, "", "", actions.FullDeployPipeline)

		return c.JSON(fiber.Map{
			"message": "Project updated and redeployment triggered",
		})
	})

	api.Get("/projects/:id/logs", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		data, err := os.ReadFile(filepath.Join(project.ServiceDir, ".cicdlog", "deploy.log"))
		if err != nil {
			return c.Status(404).SendString("No logs")
		}
		return c.SendString(string(data))
	})

	api.Get("/system/logs", func(c fiber.Ctx) error {
		f, err := os.Open("/var/log/cicd/system.log")
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		defer f.Close()
		stat, _ := f.Stat()
		const tailBytes = 100 * 1024 // last 100 KB only — never blocks
		if stat.Size() > tailBytes {
			f.Seek(stat.Size()-tailBytes, io.SeekStart)
			// skip the partial first line
			buf := make([]byte, 1)
			for {
				n, e := f.Read(buf)
				if n > 0 && buf[0] == '\n' {
					break
				}
				if e != nil {
					break
				}
			}
		}
		data, _ := io.ReadAll(f)
		return c.SendString(string(data))
	})

	// SSE: live-tail of the system log — same pattern as project log stream
	api.Get("/system/logs/stream", func(c fiber.Ctx) error {
		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("Connection", "keep-alive")
		c.Set("X-Accel-Buffering", "no")
		const sysLog = "/var/log/cicd/system.log"
		c.Response().SetBodyStreamWriter(func(w *bufio.Writer) {
			fmt.Fprintf(w, ": heartbeat\n\n")
			w.Flush()
			file, err := os.Open(sysLog)
			if err != nil {
				fmt.Fprintf(w, "data: ❌ Cannot open system log: %v\n\n", err)
				w.Flush()
				return
			}
			defer file.Close()
			stat, _ := file.Stat()
			const tailBytes = 50 * 1024
			offset := int64(0)
			if stat.Size() > tailBytes {
				offset = stat.Size() - tailBytes
			}
			file.Seek(offset, io.SeekStart)
			scanner := bufio.NewScanner(file)
			if offset > 0 {
				scanner.Scan() // discard partial first line
			}
			for scanner.Scan() {
				fmt.Fprintf(w, "data: %s\n\n", scanner.Text())
			}
			w.Flush()
			reader := bufio.NewReader(file)
			lastHeartbeat := time.Now()
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					if err == io.EOF {
						if time.Since(lastHeartbeat) > 15*time.Second {
							fmt.Fprintf(w, ": heartbeat\n\n")
							w.Flush()
							lastHeartbeat = time.Now()
						}
						time.Sleep(500 * time.Millisecond)
						continue
					}
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(line))
				if err := w.Flush(); err != nil {
					return
				}
				lastHeartbeat = time.Now()
			}
		})
		return nil
	})

	api.Get("/system/version", func(c fiber.Ctx) error {
		resp := fiber.Map{
			"version":    parser.AppVersion,
			"commit":     parser.AppCommit,
			"build_time": parser.AppBuildTime,
		}
		if c.Query("check") == "1" {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			rel, err := actions.CheckLatestSelfRelease(ctx, actions.DefaultSelfRepoURL, "", "")
			if err != nil {
				resp["check_error"] = err.Error()
			} else {
				resp["latest_version"] = rel.TagName
				cur := strings.TrimPrefix(strings.TrimSpace(parser.AppVersion), "v")
				lat := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
				resp["update_available"] = (cur == "" || cur == "dev" || cur != lat)
			}
		}
		return c.JSON(resp)
	})

	api.Post("/system/update", func(c fiber.Ctx) error {
		type req struct {
			Tag     string `json:"tag"`
			Force   bool   `json:"force"`
			RepoURL string `json:"repo_url"`
		}
		var r req
		_ = c.Bind().JSON(&r)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		res, err := actions.SelfUpdate(ctx, actions.SelfUpdateOptions{
			RepoURL:        r.RepoURL,
			TargetTag:      r.Tag,
			CurrentVersion: parser.AppVersion,
			Force:          r.Force,
		})
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": err.Error()})
		}
		if !res.Updated {
			return c.JSON(fiber.Map{
				"updated":     false,
				"old_version": res.OldVersion,
				"new_version": res.NewVersion,
				"message":     fmt.Sprintf("Already running latest version (%s)", res.NewVersion),
			})
		}

		logger.Info(fmt.Sprintf("⬆️  CICD binary self-updated: %s → %s (%s). Restarting...", res.OldVersion, res.NewVersion, res.BinaryPath), cfg)
		actions.Notify(cfg, "⬆️ CICD Updated", fmt.Sprintf("Orchestrator updated from %s to %s on node %s. Restarting service...", res.OldVersion, res.NewVersion, cfg.PublicIP))
		go func() {
			time.Sleep(1 * time.Second)
			os.Exit(0)
		}()
		return c.JSON(fiber.Map{
			"updated":     true,
			"old_version": res.OldVersion,
			"new_version": res.NewVersion,
			"asset_name":  res.AssetName,
			"message":     fmt.Sprintf("Updated to %s. Orchestrator is restarting...", res.NewVersion),
		})
	})

	api.Post("/projects/:id/stop", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		actions.StopAppProcess(project.ServiceDir)
		database.SetDeployStatus(c.Params("id"), "idle")
		actions.Notify(cfg, "🛑 Service Stopped", fmt.Sprintf("Service '%s' was manually stopped via Dashboard by Admin.", project.ServiceName))
		return c.SendString("Stopped")
	})

	api.Post("/projects/:id/deploy", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		appCfg, err := project.ToConfig()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		actions.EnqueueDeployment(appCfg, "", "", actions.FullDeployPipeline)
		return c.SendString("Deployment Started")
	})

	// F2: Commit history
	api.Get("/projects/:id/history", func(c fiber.Ctx) error {
		id, _ := strconv.Atoi(c.Params("id"))
		entries, err := database.GetCommitHistory(id, 50)
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		return c.JSON(entries)
	})

	// Release asset picker helper for Dashboard UI (create & edit modals)
	api.Post("/projects/release-assets", func(c fiber.Ctx) error {
		type req struct {
			ProjectID   int    `json:"project_id"`
			RepoURL     string `json:"repo_url"`
			GitPassword string `json:"git_password"`
			Tag         string `json:"tag"`
		}
		var r req
		if err := c.Bind().JSON(&r); err != nil || strings.TrimSpace(r.RepoURL) == "" {
			return c.Status(400).JSON(fiber.Map{"error": "Missing repo_url"})
		}
		token := r.GitPassword
		if token == "" && r.ProjectID > 0 {
			if p, err := database.GetProjectByID(strconv.Itoa(r.ProjectID)); err == nil && p != nil {
				token = p.GithubToken
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		rel, err := actions.FetchGitHubRelease(ctx, normalizeRepoURL(r.RepoURL), token, r.Tag)
		if err != nil {
			return c.Status(400).JSON(fiber.Map{"error": err.Error()})
		}
		return c.JSON(fiber.Map{
			"tag_name": rel.TagName,
			"assets":   rel.Assets,
		})
	})

	// F4: Rollback
	api.Post("/projects/:id/rollback", func(c fiber.Ctx) error {
		type req struct {
			CommitHash  string `json:"commit_hash"`
			ReleaseTag  string `json:"release_tag"`
			ReleaseHash string `json:"release_hash"`
		}
		var r req
		if err := c.Bind().Body(&r); err != nil || r.CommitHash == "" {
			return c.Status(400).SendString("Missing commit_hash")
		}
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		appCfg, err := project.ToConfig()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		go actions.RollbackToDeployment(appCfg, r.CommitHash, r.ReleaseTag, r.ReleaseHash)
		short := r.CommitHash
		if len(short) > 8 {
			short = short[:8]
		}
		return c.JSON(fiber.Map{"message": "Rollback initiated to " + short})
	})

	// F5: Pin/Unpin
	api.Post("/projects/:id/pin", func(c fiber.Ctx) error {
		return database.SetProjectPinned(c.Params("id"), true)
	})
	api.Post("/projects/:id/unpin", func(c fiber.Ctx) error {
		return database.SetProjectPinned(c.Params("id"), false)
	})

	// F13: Force reinstall
	api.Post("/projects/:id/reinstall", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		hashFile := filepath.Join(project.ServiceDir, ".cicdlog", "install.hash")
		os.Remove(hashFile)
		appCfg, err := project.ToConfig()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		actions.EnqueueDeployment(appCfg, "", "", actions.FullDeployPipeline)
		return c.JSON(fiber.Map{"message": "Force reinstall triggered"})
	})

	api.Post("/projects/:id/run", func(c fiber.Ctx) error {
		type request struct {
			Command string `json:"command"`
		}
		var req request
		if err := c.Bind().Body(&req); err != nil {
			return c.Status(400).SendString("Invalid request")
		}
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		appCfg, err := project.ToConfig()
		if err != nil {
			return c.Status(500).SendString(err.Error())
		}
		output, err := actions.RunCustomCommand(appCfg, req.Command)
		if err != nil {
			return c.Status(500).SendString(fmt.Sprintf("Error: %v\nOutput: %s", err, output))
		}
		return c.SendString(output)
	})

	api.Delete("/projects/:id", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		actions.StopAppProcess(project.ServiceDir)
		appCfg, _ := project.ToConfig()

		if err := actions.CleanupProjectDir(project.ServiceDir, project.ServiceUser); err != nil {
			logger.Warn(fmt.Sprintf("⚠️  Directory cleanup warning for '%s' (%s): %v", project.ServiceName, project.ServiceDir, err), cfg)
		} else {
			logger.Info(fmt.Sprintf("🧹 Deleted project files at %s", project.ServiceDir), cfg)
		}

		if err := database.DeleteProject(c.Params("id")); err != nil {
			return c.Status(500).SendString(err.Error())
		}
		if appCfg != nil && appCfg.MongoDBURI != "" {
			go database.DeleteProjectFromMongo(appCfg)
		}

		actions.Notify(cfg, "🗑️ Project Deleted", fmt.Sprintf("Project '%s' (Path: %s) was permanently removed from node %s.", project.ServiceName, project.ServiceDir, cfg.PublicIP))
		return c.SendString("Deleted")
	})

	// --- TERMINAL & FILE EDITOR API ---

	// WebSocket Interactive Terminal (PTY)
	api.Get("/projects/:id/terminal", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil || project == nil {
			return c.Status(404).SendString("Project not found")
		}

		if !websocket.FastHTTPIsWebSocketUpgrade(c.RequestCtx()) {
			return fiber.ErrUpgradeRequired
		}

		return terminalUpgrader.Upgrade(c.RequestCtx(), func(conn *websocket.Conn) {
			defer conn.Close()
			handleTerminalSession(conn, project)
		})
	})

	// List files in project directory
	api.Get("/projects/:id/files", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil || project == nil {
			return c.Status(404).SendString("Project not found")
		}

		subPath := c.Query("path", "")
		targetDir, err := resolveAndValidateProjectPath(project.ServiceDir, subPath)
		if err != nil {
			return c.Status(403).JSON(fiber.Map{"error": err.Error()})
		}

		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": fmt.Sprintf("Failed to read directory: %v", err)})
		}

		type FileItem struct {
			Name    string    `json:"name"`
			Path    string    `json:"path"`
			IsDir   bool      `json:"is_dir"`
			Size    int64     `json:"size"`
			ModTime time.Time `json:"mod_time"`
		}

		var files []FileItem
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			rel, _ := filepath.Rel(project.ServiceDir, filepath.Join(targetDir, entry.Name()))
			files = append(files, FileItem{
				Name:    entry.Name(),
				Path:    filepath.ToSlash(rel),
				IsDir:   entry.IsDir(),
				Size:    info.Size(),
				ModTime: info.ModTime(),
			})
		}

		// Check presence of common/critical config files for quick access
		quickFiles := []string{".env", ".env.local", ".env.production", ".env.example", "package.json", "go.mod", "requirements.txt", "install.sh", "run.sh"}
		type QuickFileItem struct {
			Name   string `json:"name"`
			Path   string `json:"path"`
			Exists bool   `json:"exists"`
		}
		var detectedQuick []QuickFileItem
		for _, qf := range quickFiles {
			checkPath := filepath.Join(project.ServiceDir, qf)
			_, statErr := os.Stat(checkPath)
			detectedQuick = append(detectedQuick, QuickFileItem{
				Name:   qf,
				Path:   qf,
				Exists: statErr == nil,
			})
		}

		relTarget, _ := filepath.Rel(project.ServiceDir, targetDir)
		if relTarget == "." {
			relTarget = ""
		}

		return c.JSON(fiber.Map{
			"current_path": filepath.ToSlash(relTarget),
			"base_dir":     project.ServiceDir,
			"files":        files,
			"quick_files":  detectedQuick,
		})
	})

	// Read file content safely
	api.Get("/projects/:id/file", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil || project == nil {
			return c.Status(404).SendString("Project not found")
		}

		reqPath := c.Query("path")
		if reqPath == "" {
			return c.Status(400).JSON(fiber.Map{"error": "Missing 'path' query parameter"})
		}

		targetFile, err := resolveAndValidateProjectPath(project.ServiceDir, reqPath)
		if err != nil {
			return c.Status(403).JSON(fiber.Map{"error": err.Error()})
		}

		info, err := os.Stat(targetFile)
		if err != nil {
			if os.IsNotExist(err) {
				rel, _ := filepath.Rel(project.ServiceDir, targetFile)
				return c.JSON(fiber.Map{
					"exists":    false,
					"path":      filepath.ToSlash(rel),
					"full_path": targetFile,
					"content":   "",
					"size":      0,
				})
			}
			return c.Status(500).JSON(fiber.Map{"error": err.Error()})
		}

		if info.IsDir() {
			return c.Status(400).JSON(fiber.Map{"error": "Target is a directory, not a file"})
		}

		// Security limit: 5 MB file size limit for web editor
		const maxEditBytes = 5 * 1024 * 1024
		if info.Size() > maxEditBytes {
			return c.Status(400).JSON(fiber.Map{"error": fmt.Sprintf("File size (%d bytes) exceeds maximum editor limit of 5 MB", info.Size())})
		}

		data, err := os.ReadFile(targetFile)
		if err != nil {
			return c.Status(500).JSON(fiber.Map{"error": fmt.Sprintf("Failed to read file: %v", err)})
		}

		// Ensure content is safe text / valid UTF-8
		if !utf8.Valid(data) {
			return c.Status(400).JSON(fiber.Map{"error": "File appears to be binary and cannot be edited as text"})
		}

		rel, _ := filepath.Rel(project.ServiceDir, targetFile)
		return c.JSON(fiber.Map{
			"exists":    true,
			"path":      filepath.ToSlash(rel),
			"full_path": targetFile,
			"content":   string(data),
			"size":      len(data),
			"mod_time":  info.ModTime(),
		})
	})

	// Save/write file content safely
	api.Post("/projects/:id/file", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil || project == nil {
			return c.Status(404).SendString("Project not found")
		}

		type SaveFileRequest struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}

		var req SaveFileRequest
		if err := c.Bind().JSON(&req); err != nil {
			return c.Status(400).JSON(fiber.Map{"error": "Invalid request body"})
		}

		if strings.TrimSpace(req.Path) == "" {
			return c.Status(400).JSON(fiber.Map{"error": "Path cannot be empty"})
		}

		// Security limit: 5 MB content limit
		const maxEditBytes = 5 * 1024 * 1024
		if len(req.Content) > maxEditBytes {
			return c.Status(400).JSON(fiber.Map{"error": "Content exceeds 5 MB limit"})
		}

		targetFile, err := resolveAndValidateProjectPath(project.ServiceDir, req.Path)
		if err != nil {
			return c.Status(403).JSON(fiber.Map{"error": err.Error()})
		}

		// Ensure parent directory exists
		parentDir := filepath.Dir(targetFile)
		if err := os.MkdirAll(parentDir, 0755); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": fmt.Sprintf("Failed to create parent directory: %v", err)})
		}

		// Write file
		if err := os.WriteFile(targetFile, []byte(req.Content), 0644); err != nil {
			return c.Status(500).JSON(fiber.Map{"error": fmt.Sprintf("Failed to write file: %v", err)})
		}

		// If on Linux and service user is configured, set ownership
		if project.ServiceUser != "" {
			if u, err := user.Lookup(project.ServiceUser); err == nil {
				uid, _ := strconv.Atoi(u.Uid)
				gid, _ := strconv.Atoi(u.Gid)
				_ = os.Chown(targetFile, uid, gid)
			}
		}

		rel, _ := filepath.Rel(project.ServiceDir, targetFile)
		logger.Info(fmt.Sprintf("📝 File saved via web editor: %s (Project: %s)", rel, project.ServiceName), cfg)

		return c.JSON(fiber.Map{
			"success": true,
			"message": "File saved successfully",
			"path":    filepath.ToSlash(rel),
			"size":    len(req.Content),
		})
	})

	// F15: Server-wide open ports
	api.Get("/server/ports", func(c fiber.Ctx) error {
		ports := getServerListeningPorts()
		return c.JSON(fiber.Map{"listening": ports})
	})

	// --- SSE REAL-TIME STREAMS ---
	api.Get("/stream/fleet", func(c fiber.Ctx) error {
		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("Connection", "keep-alive")

		c.Response().SetBodyStreamWriter(func(w *bufio.Writer) {
			for {
				projects, _ := database.GetAllProjects()
				type projectStatus struct {
					database.Project
					IsRunning  bool     `json:"is_running"`
					PID        int      `json:"pid"`
					Uptime     string   `json:"uptime"`
					CPUPercent float64  `json:"cpu_percent"`
					MemoryMB   float64  `json:"memory_mb"`
					Ports      []uint32 `json:"ports"`
				}
				var enriched []projectStatus
				for _, p := range projects {
					isRunning, pid, uptime, _ := actions.GetProcessStatus(p.ServiceDir)
					ps := projectStatus{
						Project:   p,
						IsRunning: isRunning,
						PID:       pid,
						Uptime:    uptime,
					}
					if isRunning && pid > 0 {
						ps.CPUPercent, ps.MemoryMB = getProcessStats(pid)
						ps.Ports = getProcessListeningPorts(int32(pid))
					}
					enriched = append(enriched, ps)
				}
				data, _ := json.Marshal(enriched)
				fmt.Fprintf(w, "data: %s\n\n", data)
				if err := w.Flush(); err != nil {
					return
				}
				time.Sleep(5 * time.Second) // 3s instead of 2s to reduce CPU
			}
		})
		return nil
	})

	api.Get("/projects/:id/logs/stream", func(c fiber.Ctx) error {
		project, err := database.GetProjectByID(c.Params("id"))
		if err != nil {
			return c.Status(404).SendString("Not found")
		}
		c.Set("Content-Type", "text/event-stream")
		c.Set("Cache-Control", "no-cache")
		c.Set("Connection", "keep-alive")
		c.Set("X-Accel-Buffering", "no")

		logPath := filepath.Join(project.ServiceDir, ".cicdlog", "deploy.log")
		c.Response().SetBodyStreamWriter(func(w *bufio.Writer) {
			fmt.Fprintf(w, ": heartbeat\n\n")
			w.Flush()
			file, err := os.Open(logPath)
			if err != nil {
				fmt.Fprintf(w, "data: ❌ Failed to open log file: %v\n\n", err)
				w.Flush()
				return
			}
			defer file.Close()
			stat, _ := file.Stat()
			offset := int64(2048)
			if stat.Size() < offset {
				offset = 0
			} else {
				offset = stat.Size() - offset
			}
			file.Seek(offset, io.SeekStart)
			scanner := bufio.NewScanner(file)
			if offset > 0 {
				scanner.Scan()
			}
			for scanner.Scan() {
				fmt.Fprintf(w, "data: %s\n\n", scanner.Text())
			}
			w.Flush()
			reader := bufio.NewReader(file)
			lastHeartbeat := time.Now()
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					if err == io.EOF {
						if time.Since(lastHeartbeat) > 15*time.Second {
							fmt.Fprintf(w, ": heartbeat\n\n")
							w.Flush()
							lastHeartbeat = time.Now()
						}
						time.Sleep(500 * time.Millisecond)
						continue
					}
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", strings.TrimSpace(line))
				if err := w.Flush(); err != nil {
					return
				}
				lastHeartbeat = time.Now()
			}
		})
		return nil
	})

	// --- GLOBAL SETTINGS API ---
	api.Get("/settings", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"mongodb_uri":    cfg.MongoDBURI,
			"admin_email":    cfg.AdminEmail,
			"webhook_port":   cfg.Webhook,
			"webhook_secret": cfg.WebhookSecret,
			"smtp_host":      cfg.SMTPHost,
			"smtp_port":      cfg.SMTPPort,
			"smtp_user":      cfg.SMTPUser,
			"smtp_pass":      cfg.SMTPPass,
			"public_ip":      cfg.PublicIP,
			"notify_url":     cfg.NotifyURL,
			"deploy_timeout": cfg.DeployTimeout,
		})
	})

	api.Put("/settings", func(c fiber.Ctx) error {
		type SettingsRequest struct {
			MongoDBURI    string `json:"mongodb_uri"`
			AdminEmail    string `json:"admin_email"`
			WebhookPort   int    `json:"webhook_port"`
			WebhookSecret string `json:"webhook_secret"`
			SMTPHost      string `json:"smtp_host"`
			SMTPPort      int    `json:"smtp_port"`
			SMTPUser      string `json:"smtp_user"`
			SMTPPass      string `json:"smtp_pass"`
			PublicIP      string `json:"public_ip"`
			NotifyURL     string `json:"notify_url"`
			DeployTimeout int    `json:"deploy_timeout"`
		}
		var req SettingsRequest
		if err := c.Bind().JSON(&req); err != nil {
			return c.Status(400).SendString("Invalid format")
		}
		if req.MongoDBURI != "" {
			cfg.MongoDBURI = req.MongoDBURI
		}
		if req.AdminEmail != "" {
			cfg.AdminEmail = req.AdminEmail
		}
		if req.WebhookPort != 0 {
			cfg.Webhook = req.WebhookPort
		}
		if req.WebhookSecret != "" {
			cfg.WebhookSecret = req.WebhookSecret
		}
		if req.SMTPHost != "" {
			cfg.SMTPHost = req.SMTPHost
		}
		if req.SMTPPort != 0 {
			cfg.SMTPPort = req.SMTPPort
		}
		if req.SMTPUser != "" {
			cfg.SMTPUser = req.SMTPUser
		}
		if req.SMTPPass != "" {
			cfg.SMTPPass = req.SMTPPass
		}

		if req.NotifyURL != "" {
			cfg.NotifyURL = req.NotifyURL
		}
		if req.DeployTimeout != 0 {
			cfg.DeployTimeout = req.DeployTimeout
		}
		if strings.ToUpper(req.PublicIP) == "AUTO" || req.PublicIP == "" {
			cfg.PublicIP = parser.GetPublicIP()
		}
		database.SaveGlobalSettings(cfg)
		logger.Info("⚙️  Global settings updated via UI", cfg)
		actions.Notify(cfg, "⚙️ Infrastructure: Settings Updated", fmt.Sprintf("Global configuration (Ports/SMTP/Secrets) was modified via Dashboard from IP: %s. System is restarting.", c.IP()))
		go func() {
			time.Sleep(1 * time.Second)
			os.Exit(0)
		}()
		return c.JSON(fiber.Map{"message": "Settings saved. Orchestrator is restarting..."})
	})

	addr := fmt.Sprintf(":%d", cfg.Webhook)
	logger.Info(fmt.Sprintf("🛰️  Unified Gateway starting on %s", addr), cfg)
	if err := app.Listen(addr); err != nil {
		logger.Error(fmt.Sprintf("❌ CRITICAL: Failed to start API Gateway: %v", err), cfg)
		panic(fmt.Sprintf("PORT %d IS ALREADY IN USE!", cfg.Webhook))
	}
}

// ═══════════════════════════════════════════════════════
//  HELPERS
// ═══════════════════════════════════════════════════════

func authMiddleware(c fiber.Ctx) error {
	tokenString := c.Get("Authorization")
	if tokenString == "" {
		tokenString = c.Query("token")
	}
	token, err := jwt.Parse(tokenString, func(t *jwt.Token) (interface{}, error) { return jwtSecret, nil })
	if err != nil || !token.Valid {
		return c.Status(401).SendString("Invalid token")
	}
	return c.Next()
}

func verifySignature(c fiber.Ctx, secret string) error {
	if secret == "" {
		return nil
	}
	signature := c.Get("X-Hub-Signature-256")
	if signature == "" {
		return fmt.Errorf("missing signature")
	}
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(c.Body())
	expected := "sha256=" + hex.EncodeToString(h.Sum(nil))
	if !hmac.Equal([]byte(signature), []byte(expected)) {
		return fmt.Errorf("invalid signature")
	}
	return nil
}

type WebhookData struct {
	Hash      string
	Branch    string
	Repo      string
	CommitMsg string
}

type ParsedWebhookTrigger struct {
	Kind         string
	RepoURL      string
	Branch       string
	Hash         string
	CommitMsg    string
	Action       string
	TagName      string
	Assets       []actions.GitHubAsset
	ChangedFiles []string
}

func normalizeRepoURL(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimSuffix(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return s
}

func verifyTimestamp(tsHeader string, now time.Time) error {
	tsHeader = strings.TrimSpace(tsHeader)
	if tsHeader == "" {
		return nil
	}
	unixSec, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid X-CICD-Timestamp")
	}
	if math.Abs(float64(now.Unix()-unixSec)) > 60 {
		return fmt.Errorf("timestamp outside 60s replay window")
	}
	return nil
}

func isHexSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

func parseWebhookTrigger(eventHeader string, body []byte) (*ParsedWebhookTrigger, error) {
	var payload struct {
		Action     string `json:"action"`
		Ref        string `json:"ref"`
		RepoURL    string `json:"repo_url"`
		Branch     string `json:"branch"`
		Repository struct {
			HTMLURL string `json:"html_url"`
		} `json:"repository"`
		HeadCommit struct {
			ID       string   `json:"id"`
			Message  string   `json:"message"`
			Added    []string `json:"added"`
			Modified []string `json:"modified"`
			Removed  []string `json:"removed"`
		} `json:"head_commit"`
		Commits []struct {
			Added    []string `json:"added"`
			Modified []string `json:"modified"`
			Removed  []string `json:"removed"`
		} `json:"commits"`
		Release struct {
			TagName         string                `json:"tag_name"`
			TargetCommitish string                `json:"target_commitish"`
			Draft           bool                  `json:"draft"`
			Prerelease      bool                  `json:"prerelease"`
			Assets          []actions.GitHubAsset `json:"assets"`
		} `json:"release"`
	}

	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("invalid JSON payload: %w", err)
	}

	repo := normalizeRepoURL(payload.RepoURL)
	if repo == "" {
		repo = normalizeRepoURL(payload.Repository.HTMLURL)
	}
	if repo == "" {
		return nil, fmt.Errorf("missing repository url in payload")
	}

	ev := strings.ToLower(strings.TrimSpace(eventHeader))
	if ev == "release" || (payload.Release.TagName != "" && payload.Ref == "") {
		return &ParsedWebhookTrigger{
			Kind:    "release",
			RepoURL: repo,
			Branch:  strings.TrimSpace(payload.Release.TargetCommitish),
			Action:  strings.ToLower(strings.TrimSpace(payload.Action)),
			TagName: strings.TrimSpace(payload.Release.TagName),
			Assets:  payload.Release.Assets,
		}, nil
	}

	if ev == "push" || payload.Ref != "" {
		seen := make(map[string]bool)
		var changed []string
		addFiles := func(list []string) {
			for _, f := range list {
				if f != "" && !seen[f] {
					seen[f] = true
					changed = append(changed, f)
				}
			}
		}
		for _, cm := range payload.Commits {
			addFiles(cm.Added)
			addFiles(cm.Modified)
			addFiles(cm.Removed)
		}
		addFiles(payload.HeadCommit.Added)
		addFiles(payload.HeadCommit.Modified)
		addFiles(payload.HeadCommit.Removed)

		return &ParsedWebhookTrigger{
			Kind:         "push",
			RepoURL:      repo,
			Branch:       payload.Ref,
			Hash:         payload.HeadCommit.ID,
			CommitMsg:    payload.HeadCommit.Message,
			ChangedFiles: changed,
		}, nil
	}

	return &ParsedWebhookTrigger{
		Kind:    "api_deploy",
		RepoURL: repo,
		Branch:  strings.TrimSpace(payload.Branch),
	}, nil
}

func handleWebhookDeploy(c fiber.Ctx, cfg *parser.Config) error {
	event := c.Get("X-Github-Event")
	if event == "ping" {
		return c.SendString("Pong")
	}

	if err := verifySignature(c, cfg.WebhookSecret); err != nil {
		logger.Warn("Unauthorized webhook: "+err.Error(), cfg)
		actions.Notify(cfg, "🛡️ Security: Unauthorized Webhook", fmt.Sprintf("A webhook hit from %s was rejected: %v", c.IP(), err))
		return c.Status(401).SendString(err.Error())
	}

	if err := verifyTimestamp(c.Get("X-CICD-Timestamp"), time.Now()); err != nil {
		logger.Warn("Rejected stale webhook: "+err.Error(), cfg)
		return c.Status(401).SendString(err.Error())
	}

	trig, err := parseWebhookTrigger(event, c.Body())
	if err != nil {
		return c.Status(200).SendString(err.Error())
	}

	projects, err := database.GetProjectsByRepoURL(trig.RepoURL)
	if err != nil || len(projects) == 0 {
		logger.Warn(fmt.Sprintf("Webhook for unknown repo: %s", trig.RepoURL), cfg)
		return c.Status(200).SendString("repo not registered")
	}

	switch trig.Kind {
	case "release":
		if trig.Action != "" && trig.Action != "published" && trig.Action != "released" {
			return c.Status(200).SendString("ignored release action: " + trig.Action)
		}
		if trig.TagName == "" {
			return c.Status(200).SendString("missing release tag")
		}

		triggered := 0
		for _, dbProject := range projects {
			if trig.Branch != "" && !isHexSHA(trig.Branch) && trig.Branch != dbProject.Branch {
				continue
			}
			projectCfg, err := dbProject.ToConfig()
			if err != nil {
				logger.Error("Webhook: failed to build project config: "+err.Error(), cfg)
				continue
			}
			rel := &actions.GitHubRelease{TagName: trig.TagName, Assets: trig.Assets}
			if len(rel.Assets) == 0 {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				fetched, fErr := actions.FetchGitHubRelease(ctx, trig.RepoURL, projectCfg.GitPassword, trig.TagName)
				cancel()
				if fErr == nil && fetched != nil {
					rel = fetched
				}
			}
			releaseHash := actions.ComputeReleaseSnapshotHash(rel)
			msg := "Release " + trig.TagName

			if dbProject.IsPinned {
				database.AddDeploymentToHistory(dbProject.ID, dbProject.LastCommitHash, trig.TagName, releaseHash, msg, "webhook")
				database.UpdateLastReleaseInfo(dbProject.ServiceDir, trig.TagName, releaseHash)
				logger.Info(fmt.Sprintf("📌 Project '%s' pinned. Release %s recorded, NOT deployed.", dbProject.ServiceName, trig.TagName), projectCfg)
				continue
			}

			projectCfg.ReleaseTag = trig.TagName
			projectCfg.ReleaseHash = releaseHash
			database.UpdateLastReleaseInfo(dbProject.ServiceDir, trig.TagName, releaseHash)
			if projectCfg.MongoDBURI == "" {
				actions.EnqueueDeployment(projectCfg, "", msg, actions.FullDeployPipeline)
			} else {
				go database.UpdateFleetDeployment(projectCfg, "", trig.TagName, releaseHash)
			}
			triggered++
			logger.Info(fmt.Sprintf("🚀 RELEASE WEBHOOK TRIGGERED: %s (Tag: %s)", projectCfg.ServiceName, trig.TagName), projectCfg)
		}
		if triggered == 0 {
			return c.Status(200).SendString("no matching project deployed")
		}
		return c.SendString("Release deployment initiated")

	case "api_deploy":
		triggered := 0
		for _, dbProject := range projects {
			if trig.Branch != "" && trig.Branch != dbProject.Branch {
				continue
			}
			projectCfg, err := dbProject.ToConfig()
			if err != nil {
				logger.Error("API deploy: failed to build project config: "+err.Error(), cfg)
				continue
			}
			if dbProject.IsPinned {
				logger.Info(fmt.Sprintf("📌 Project '%s' pinned. API deploy ignored.", dbProject.ServiceName), projectCfg)
				continue
			}

			msg := "API deploy trigger"
			if projectCfg.DeployMode == "release" || projectCfg.ReleaseAsset != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				rel, err := actions.FetchGitHubRelease(ctx, trig.RepoURL, projectCfg.GitPassword, "")
				cancel()
				if err != nil {
					logger.Error(fmt.Sprintf("API deploy failed fetching latest release for %s: %v", dbProject.ServiceName, err), projectCfg)
					return c.Status(400).SendString("failed to resolve latest GitHub release: " + err.Error())
				}
				releaseHash := actions.ComputeReleaseSnapshotHash(rel)
				projectCfg.ReleaseTag = rel.TagName
				projectCfg.ReleaseHash = releaseHash
				msg = "Release " + rel.TagName
				database.UpdateLastReleaseInfo(dbProject.ServiceDir, rel.TagName, releaseHash)
			}

			if projectCfg.MongoDBURI == "" {
				actions.EnqueueDeployment(projectCfg, "", msg, actions.FullDeployPipeline)
			} else {
				go database.UpdateFleetDeployment(projectCfg, "", projectCfg.ReleaseTag, projectCfg.ReleaseHash)
			}
			triggered++
			logger.Info(fmt.Sprintf("🚀 API DEPLOY TRIGGERED: %s", projectCfg.ServiceName), projectCfg)
		}
		if triggered == 0 {
			return c.Status(200).SendString("no matching project deployed")
		}
		return c.SendString("Deployment initiated")

	default: // "push"
		if trig.Hash == "" {
			return c.Status(200).SendString("no commit hash")
		}
		deployed := 0
		branchMismatch := false
		subdirSkipped := 0
		for _, dbProject := range projects {
			if trig.Branch != "refs/heads/"+dbProject.Branch {
				branchMismatch = true
				logger.Info(fmt.Sprintf("Branch skip for %s: got %s, watching refs/heads/%s", dbProject.ServiceName, trig.Branch, dbProject.Branch), cfg)
				continue
			}
			if !actions.ShouldDeployForChangedFiles(dbProject.Subdir, dbProject.SharedPaths, trig.ChangedFiles) {
				subdirSkipped++
				logger.Info(fmt.Sprintf("📂 Subdir skip for %s: no changed files under '%s'", dbProject.ServiceName, dbProject.Subdir), cfg)
				continue
			}
			projectCfg, err := dbProject.ToConfig()
			if err != nil {
				logger.Error("Webhook: failed to build project config: "+err.Error(), cfg)
				continue
			}
			if dbProject.IsPinned {
				database.AddCommitToHistory(dbProject.ID, trig.Hash, trig.CommitMsg, "webhook")
				database.UpdateLastCommitInfo(dbProject.ServiceDir, trig.Hash, trig.CommitMsg)
				logger.Info(fmt.Sprintf("📌 Project '%s' pinned. Commit %s recorded, NOT deployed.", dbProject.ServiceName, trig.Hash[:8]), projectCfg)
				return c.SendString("Pinned — commit recorded")
			}

			database.UpdateLastCommitInfo(dbProject.ServiceDir, trig.Hash, trig.CommitMsg)
			if projectCfg.MongoDBURI == "" {
				actions.EnqueueDeployment(projectCfg, trig.Hash, trig.CommitMsg, actions.FullDeployPipeline)
			} else {
				go database.UpdateCommitHash(projectCfg, trig.Hash)
			}
			deployed++
			logger.Info(fmt.Sprintf("🚀 WEBHOOK TRIGGERED: %s (Commit: %s)", projectCfg.ServiceName, trig.Hash[:8]), projectCfg)
		}
		if deployed == 0 {
			if subdirSkipped > 0 {
				return c.Status(200).SendString("no changes in subdir")
			}
			if branchMismatch {
				return c.Status(200).SendString("branch mismatch")
			}
		}
		return c.SendString("Deployment initiated")
	}
}

// F14: Get CPU% and Memory for a process
func getProcessStats(pid int) (cpuPct float64, memMB float64) {
	p, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, 0
	}
	cpu, _ := p.CPUPercent()
	mem, _ := p.MemoryInfo()
	if mem != nil {
		memMB = float64(mem.RSS) / 1024 / 1024
	}
	return cpu, memMB
}

// F15: Get listening ports for a specific PID.
// Uses process-level Connections() which reads /proc/<pid>/net/tcp directly,
// correctly populating Port info without needing the global /proc/net/tcp Pid scan.
func getProcessListeningPorts(pid int32) []uint32 {
	p, err := process.NewProcess(pid)
	if err != nil {
		return nil
	}
	conns, err := p.Connections()
	if err != nil {
		// Fallback: scan global connections and match by pid
		allConns, err2 := gnet.Connections("tcp")
		if err2 != nil {
			return nil
		}
		var ports []uint32
		for _, c := range allConns {
			if c.Status == "LISTEN" && c.Pid == pid {
				ports = append(ports, c.Laddr.Port)
			}
		}
		return ports
	}
	var ports []uint32
	for _, c := range conns {
		if c.Status == "LISTEN" {
			ports = append(ports, c.Laddr.Port)
		}
	}
	return ports
}

// F15: Get all listening ports server-wide
func getServerListeningPorts() []uint32 {
	conns, err := gnet.Connections("tcp")
	if err != nil {
		return nil
	}
	seen := make(map[uint32]bool)
	var ports []uint32
	for _, c := range conns {
		if c.Status == "LISTEN" && !seen[c.Laddr.Port] {
			seen[c.Laddr.Port] = true
			ports = append(ports, c.Laddr.Port)
		}
	}
	return ports
}

// resolveAndValidateProjectPath ensures the path strictly resides within the project base directory
func resolveAndValidateProjectPath(baseDir, requestedPath string) (string, error) {
	if strings.Contains(requestedPath, "\x00") {
		return "", fmt.Errorf("security violation: null byte in path")
	}

	cleanBase, err := filepath.Abs(filepath.Clean(baseDir))
	if err != nil {
		return "", fmt.Errorf("invalid base directory: %v", err)
	}

	// Normalize backslashes to forward slashes and strip leading slashes so paths are always project-relative
	normReq := strings.ReplaceAll(requestedPath, "\\", "/")
	normReq = strings.TrimLeft(normReq, "/")

	targetPath := filepath.Join(cleanBase, filepath.FromSlash(normReq))
	targetAbs, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return "", fmt.Errorf("invalid target path: %v", err)
	}

	basePrefix := cleanBase + string(filepath.Separator)
	if targetAbs != cleanBase && !strings.HasPrefix(targetAbs, basePrefix) {
		return "", fmt.Errorf("security violation: path traversal outside project directory")
	}

	// If file or target exists, verify symlink target is also within cleanBase
	if realPath, err := filepath.EvalSymlinks(targetAbs); err == nil {
		realAbs, _ := filepath.Abs(realPath)
		if realAbs != cleanBase && !strings.HasPrefix(realAbs, basePrefix) {
			return "", fmt.Errorf("security violation: symlink points outside project directory")
		}
	}

	return targetAbs, nil
}

func handleTerminalSession(conn *websocket.Conn, project *database.Project) {
	sess, err := terminal.NewSession(project.ServiceDir, project.ServiceUser)
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31m[CICD Terminal] Failed to initialize session: %v\x1b[0m\r\n", err)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(errMsg))
		return
	}
	defer sess.Close()

	welcome := fmt.Sprintf("\r\n\x1b[36m⚡ Connected to \x1b[1m%s\x1b[0m\x1b[36m (User: %s, Dir: %s)\x1b[0m\r\n\x1b[90mTip: Type 'nano <file>' or 'edit <file>' to open in Custom Web Editor.\x1b[0m\r\n\r\n",
		project.ServiceName, project.ServiceUser, project.ServiceDir)
	_ = conn.WriteMessage(websocket.TextMessage, []byte(welcome))

	done := make(chan struct{})

	// Goroutine 1: Read from PTY / Session -> Write to WebSocket
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := sess.Read(buf)
			if n > 0 {
				if werr := conn.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		close(done)
	}()

	// Goroutine 2: Read from WebSocket -> Write to PTY / Session
	go func() {
		defer sess.Close()
		for {
			msgType, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if msgType == websocket.TextMessage {
				// Check for JSON control message (e.g. resize)
				var ctrl struct {
					Type string `json:"type"`
					Cols uint16 `json:"cols"`
					Rows uint16 `json:"rows"`
				}
				if err := json.Unmarshal(msg, &ctrl); err == nil && ctrl.Type == "resize" && ctrl.Cols > 0 && ctrl.Rows > 0 {
					_ = sess.Resize(ctrl.Cols, ctrl.Rows)
					continue
				}
			}
			if len(msg) > 0 {
				_, _ = sess.Write(msg)
			}
		}
	}()

	<-done
}

