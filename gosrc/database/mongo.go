package database

import (
	"context"
	"fmt"
	"sync"
	"time"

	"crypto/sha256"
	"encoding/hex"

	"gosrc/logger"
	"gosrc/parser"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// ═══════════════════════════════════════════════════════
//  MongoDB Connection Pooling (IF-1)
//  All functions share a single *mongo.Client via sync.Once
// ═══════════════════════════════════════════════════════

var (
	sharedMongoClient *mongo.Client
	mongoMu           sync.Mutex
	lastMongoURI      string

	// Dedup guard: tracks recently processed repo+commit pairs to prevent duplicate deploys
	recentDeploys   sync.Map // key: "repo_url:commit_hash" → value: time.Time
)

// getMongoClient returns a shared MongoDB client. Thread-safe.
// If the URI changes (e.g., user updates settings), reconnects.
func getMongoClient(uri string) (*mongo.Client, error) {
	mongoMu.Lock()
	defer mongoMu.Unlock()

	// If already connected to the SAME URI, return it
	if sharedMongoClient != nil && lastMongoURI == uri {
		return sharedMongoClient, nil
	}

	// If URI changed or first connect, disconnect old client and reconnect
	if sharedMongoClient != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = sharedMongoClient.Disconnect(ctx)
		sharedMongoClient = nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Production Hardened Options (IF-1)
	clientOpts := options.Client().ApplyURI(uri).
		SetMaxPoolSize(50).
		SetMinPoolSize(2).
		SetMaxConnIdleTime(10 * time.Minute).
		SetConnectTimeout(20 * time.Second).
		SetServerSelectionTimeout(20 * time.Second).
		SetSocketTimeout(60 * time.Second).
		SetHeartbeatInterval(10 * time.Second).
		SetAppName("cicd-fleet-node")

	client, err := mongo.Connect(ctx, clientOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to initiate MongoDB connection: %w", err)
	}

	// Verify connection immediately
	if err := client.Ping(ctx, nil); err != nil {
		_ = client.Disconnect(ctx)
		return nil, fmt.Errorf("MongoDB connection failed ping: %w", err)
	}

	sharedMongoClient = client
	lastMongoURI = uri
	return sharedMongoClient, nil
}

// RegisterToMongo syncs the local configuration to your centralized MongoDB
func RegisterToMongo(cfg *parser.Config) error {
	if cfg.MongoDBURI == "" {
		return nil // MongoDB not configured, skip silently
	}

	client, err := getMongoClient(cfg.MongoDBURI)
	if err != nil {
		logger.Error("Failed to connect to MongoDB: "+err.Error(), cfg)
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	collection := client.Database("cicd").Collection("projects")
	filter := bson.M{
		"repo_url":     cfg.RepoURL,
		"branch":       cfg.Branch,
		"service_name": cfg.ServiceName,
	}
	update := bson.M{
		"$set": bson.M{
			"service_name": cfg.ServiceName,
			"admin_email":  cfg.AdminEmail,
			"service_dir":  cfg.ServiceDir,
			"setup_type":   cfg.Setup,
			"subdir":       cfg.Subdir,
			"updated_at":   time.Now(),
			"status":       "online",
		},
		"$addToSet": bson.M{
			"public_ips": cfg.PublicIP,
		},
	}
	opts := options.Update().SetUpsert(true)
	_, err = collection.UpdateOne(ctx, filter, update, opts)
	if err != nil {
		logger.Error("Failed to update MongoDB record: "+err.Error(), cfg)
		return err
	}
	logger.Info("☁️  Centralized config synced to MongoDB", cfg)
	return nil
}

func UpdateCommitHash(cfg *parser.Config, commitHash string) error {
	return UpdateFleetDeployment(cfg, commitHash, cfg.ReleaseTag, cfg.ReleaseHash)
}

// UpdateFleetDeployment syncs commit_hash, release_tag, and release_hash to MongoDB
// so all fleet nodes wake up on either code commits or release binary updates.
func UpdateFleetDeployment(cfg *parser.Config, commitHash, releaseTag, releaseHash string) error {
	if cfg.MongoDBURI == "" {
		return nil
	}

	client, err := getMongoClient(cfg.MongoDBURI)
	if err != nil {
		logger.Error("Failed to connect to MongoDB: "+err.Error(), cfg)
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	collection := client.Database("cicd").Collection("projects")
	filter := bson.M{
		"repo_url":     cfg.RepoURL,
		"branch":       cfg.Branch,
		"service_name": cfg.ServiceName,
	}
	setFields := bson.M{
		"service_name": cfg.ServiceName,
		"commit_hash":  commitHash,
		"release_tag":  releaseTag,
		"release_hash": releaseHash,
		"deploy_nonce": time.Now().UnixNano(),
		"updated_at":   time.Now(),
	}
	update := bson.M{
		"$set": setFields,
	}
	if commitHash != "" {
		update["$addToSet"] = bson.M{
			"commit_hashes": commitHash,
		}
	}
	opts := options.Update().SetUpsert(true)
	_, err = collection.UpdateOne(ctx, filter, update, opts)
	if err != nil {
		logger.Error("Failed to update MongoDB record: "+err.Error(), cfg)
		return err
	}
	logger.Info("☁️  Deployment state synced to MongoDB", cfg)
	return nil
}

// WatchChanges sits in a background loop and waits for Dashboard updates.
func WatchChanges(cfg *parser.Config, callback func(*parser.Config)) {
	if cfg.MongoDBURI == "" {
		return
	}

	backoff := 2 * time.Second
	for {
		err := startWatchLoop(cfg, callback)
		if err != nil {
			logger.Error(fmt.Sprintf("📡 MongoDB Watch error: %v. Retrying in %v...", err, backoff), cfg)
			time.Sleep(backoff)
			// Simple exponential backoff
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
			continue
		}
		// If it returns nil, it means it finished normally (unlikely for a watch)
		backoff = 2 * time.Second
	}
}

func startWatchLoop(cfg *parser.Config, callback func(*parser.Config)) error {
	client, err := getMongoClient(cfg.MongoDBURI)
	if err != nil {
		return err
	}

	ctx := context.Background()
	collection := client.Database("cicd").Collection("projects")

	// Build the pipeline filter from repo URLs registered on THIS node in local SQLite.
	// We only want change stream events for repos this node actually hosts —
	// no need to wake up for other fleet nodes' repos.
	var pipeline mongo.Pipeline
	localRepoURLs := getLocalRepoURLs()
	if len(localRepoURLs) > 0 {
		pipeline = mongo.Pipeline{
			{{Key: "$match", Value: bson.M{
				"fullDocument.repo_url": bson.M{"$in": localRepoURLs},
				// Fire on commit_hash or release_hash changes (ignores status/timestamp/ip writes).
				"$or": bson.A{
					bson.M{"operationType": "update", "updateDescription.updatedFields.commit_hash": bson.M{"$exists": true}},
					bson.M{"operationType": "update", "updateDescription.updatedFields.release_hash": bson.M{"$exists": true}},
					bson.M{"operationType": "update", "updateDescription.updatedFields.deploy_nonce": bson.M{"$exists": true}},
					bson.M{"operationType": "replace"},
					bson.M{"operationType": "insert"},
				},
			}}},
		}
		logger.Info(fmt.Sprintf("📡 Change stream filtering for %d local repo(s), commit/release changes", len(localRepoURLs)), cfg)
	} else {
		// No projects registered yet — watch everything so the first push still works
		pipeline = mongo.Pipeline{}
		logger.Info("📡 Change stream watching all repos (no local projects registered yet)", cfg)
	}

	opts := options.ChangeStream().SetFullDocument(options.UpdateLookup)
	stream, err := collection.Watch(ctx, pipeline, opts)
	if err != nil {
		return fmt.Errorf("failed to start change stream: %w", err)
	}
	defer stream.Close(ctx)

	logger.Info("📡 MongoDB Change Stream active", cfg)
	for stream.Next(ctx) {
		var event bson.M
		if err := stream.Decode(&event); err != nil {
			continue
		}

		fullDoc, ok := event["fullDocument"].(bson.M)
		if !ok || fullDoc == nil {
			continue
		}

		repoURL, ok := fullDoc["repo_url"].(string)
		if !ok || repoURL == "" {
			continue
		}

		// Extract service_name, commit_hash, release_tag, release_hash, and deploy_nonce
		serviceName, _ := fullDoc["service_name"].(string)
		commitHash, _ := fullDoc["commit_hash"].(string)
		releaseTag, _ := fullDoc["release_tag"].(string)
		releaseHash, _ := fullDoc["release_hash"].(string)
		deployNonce := fmt.Sprintf("%v", fullDoc["deploy_nonce"])

		// Dedup guard: skip if we processed this exact event recently
		if commitHash != "" || releaseHash != "" || deployNonce != "<nil>" {
			dedupKey := dedupHash(repoURL + ":" + serviceName + ":" + commitHash + ":" + releaseHash + ":" + deployNonce)
			if lastTime, loaded := recentDeploys.Load(dedupKey); loaded {
				if time.Since(lastTime.(time.Time)) < 60*time.Second {
					logger.Info(fmt.Sprintf("📡 Change stream: skipping duplicate event for %s (processed %.0fs ago)",
						repoURL, time.Since(lastTime.(time.Time)).Seconds()), cfg)
					continue
				}
			}
			recentDeploys.Store(dedupKey, time.Now())
		}

		// Deploy matching local project(s) registered under this repo URL (and service_name when set)
		projects, err := GetProjectsByRepoURL(repoURL)
		if err != nil || len(projects) == 0 {
			logger.Error("Change stream: no local projects found for repo: "+repoURL, cfg)
			continue
		}
		for _, project := range projects {
			if serviceName != "" && project.ServiceName != serviceName {
				continue
			}
			appCfg, err := project.ToConfig()
			if err != nil {
				logger.Error("Change stream: failed to build config for "+project.ServiceName+": "+err.Error(), cfg)
				continue
			}
			if commitHash != "" {
				appCfg.TargetCommit = commitHash
			}
			if releaseTag != "" {
				appCfg.ReleaseTag = releaseTag
			}
			if releaseHash != "" {
				appCfg.ReleaseHash = releaseHash
			}
			logger.Info("🔔 Remote trigger → deploying: "+appCfg.ServiceName, appCfg)
			callback(appCfg)
		}
	}
	return stream.Err()
}

// GetUniqueServerIPs retrieves all unique public_ips from the centralized registry
func GetUniqueServerIPs(cfg *parser.Config) ([]string, error) {
	if cfg.MongoDBURI == "" {
		return nil, nil
	}

	client, err := getMongoClient(cfg.MongoDBURI)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	collection := client.Database("cicd").Collection("projects")
	values, err := collection.Distinct(ctx, "public_ips", bson.M{})
	if err != nil {
		return nil, err
	}

	var ips []string
	for _, v := range values {
		if ip, ok := v.(string); ok {
			ips = append(ips, ip)
		}
	}
	return ips, nil
}

func DeleteProjectFromMongo(cfg *parser.Config) ([]string, error) {
	if cfg.MongoDBURI == "" {
		return nil, nil
	}

	client, err := getMongoClient(cfg.MongoDBURI)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	collection := client.Database("cicd").Collection("projects")
	_, err = collection.DeleteOne(ctx, bson.M{
		"repo_url": cfg.RepoURL,
		"branch":   cfg.Branch,
		"$or": bson.A{
			bson.M{"service_name": cfg.ServiceName},
			bson.M{"serviceName": cfg.ServiceName},
		},
	})
	if err != nil {
		logger.Error("Failed to delete project from MongoDB: "+err.Error(), cfg)
		return nil, err
	}
	logger.Info("🗑️  Project deleted from MongoDB", cfg)
	return nil, nil
}

// getLocalRepoURLs returns all distinct repo URLs registered on this node from SQLite.
// Used to build a targeted MongoDB change stream pipeline filter.
func getLocalRepoURLs() []string {
	if DB == nil {
		return nil
	}
	rows, err := DB.Query(`SELECT DISTINCT repoURL FROM users WHERE repoURL != ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var urls []string
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err == nil && url != "" {
			urls = append(urls, url)
		}
	}
	return urls
}

// dedupHash creates a short hash key for the dedup map to avoid holding long strings in memory
func dedupHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}
