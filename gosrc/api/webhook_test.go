package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"
)

func TestParseWebhookTrigger(t *testing.T) {
	t.Run("GitHub push payload", func(t *testing.T) {
		body := []byte(`{
			"ref": "refs/heads/main",
			"repository": {"html_url": "https://github.com/KTBsomen/cicd"},
			"head_commit": {"id": "abcdef1234567890", "message": "fix: deploy", "modified": ["server/main.go"]},
			"commits": [
				{"added": ["flutter/lib/a.dart"], "modified": ["server/main.go"], "removed": ["shared/old.txt"]}
			]
		}`)
		trig, err := parseWebhookTrigger("push", body)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if trig.Kind != "push" || trig.RepoURL != "https://github.com/KTBsomen/cicd" || trig.Hash != "abcdef1234567890" {
			t.Fatalf("unexpected parsed push trigger: %+v", trig)
		}
		if len(trig.ChangedFiles) != 3 {
			t.Fatalf("expected 3 deduplicated changed files, got %+v", trig.ChangedFiles)
		}
	})

	t.Run("GitHub release published payload", func(t *testing.T) {
		body := []byte(`{
			"action": "published",
			"repository": {"html_url": "https://github.com/KTBsomen/cicd/"},
			"release": {
				"tag_name": "v1.4.0",
				"target_commitish": "main",
				"assets": [{"id": 12, "name": "cicd-linux-amd64", "size": 100, "updated_at": "2026-12-26T20:00:00Z"}]
			}
		}`)
		trig, err := parseWebhookTrigger("release", body)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if trig.Kind != "release" || trig.Action != "published" || trig.TagName != "v1.4.0" || len(trig.Assets) != 1 {
			t.Fatalf("unexpected parsed release trigger: %+v", trig)
		}
	})

	t.Run("Minimal repo_url API deploy payload", func(t *testing.T) {
		body := []byte(`{"repo_url": "https://github.com/KTBsomen/cicd.git/"}`)
		trig, err := parseWebhookTrigger("", body)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if trig.Kind != "api_deploy" || trig.RepoURL != "https://github.com/KTBsomen/cicd" {
			t.Fatalf("unexpected parsed api_deploy trigger: %+v", trig)
		}
	})
}

func TestVerifyTimestamp(t *testing.T) {
	now := time.Unix(1700000000, 0)

	if err := verifyTimestamp("", now); err != nil {
		t.Fatalf("empty timestamp should be optional, got: %v", err)
	}
	if err := verifyTimestamp(strconv.FormatInt(now.Unix()-30, 10), now); err != nil {
		t.Fatalf("30s delta should pass, got: %v", err)
	}
	if err := verifyTimestamp(strconv.FormatInt(now.Unix()-120, 10), now); err == nil {
		t.Fatal("120s old timestamp should fail replay check")
	}
	if err := verifyTimestamp(strconv.FormatInt(now.Unix()+120, 10), now); err == nil {
		t.Fatal("120s future timestamp should fail replay check")
	}
	if err := verifyTimestamp("not-a-number", now); err == nil {
		t.Fatal("non-numeric timestamp should fail")
	}
}

func TestComputeHMACHelper(t *testing.T) {
	secret := "supersecret"
	body := []byte(`{"repo_url":"https://github.com/KTBsomen/cicd"}`)
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(body)
	sig := "sha256=" + hex.EncodeToString(h.Sum(nil))
	if len(sig) != 7+64 {
		t.Fatalf("unexpected signature length: %d", len(sig))
	}
}

