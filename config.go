package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var branch = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_/-]{0,127}$`)
var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
var imageName = regexp.MustCompile(`^ghcr\.io/[a-z0-9][a-z0-9._/-]+$`)

type Config struct {
	OfficialImage                                                     string
	State, Listen, Upstream, BuildRepo, BuildRef, Image, SandboxImage string
	GitHubToken, AdminToken, Origin, HealthURL, Webhook               string
	Project, Compose, Override, App, Postgres, DeploymentDir          string
	ConfigCopies                                                      []string
	Poll                                                              time.Duration
	AutoDeploy                                                        bool
	RetainBackups                                                     int
}

func env(k, value string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return value
}

func credential(name string) (string, error) {
	if p := os.Getenv(name + "_FILE"); p != "" {
		b, e := os.ReadFile(p)
		return strings.TrimSpace(string(b)), e
	}
	return os.Getenv(name), nil
}

func config() (Config, error) {
	c := Config{
		OfficialImage: env("OPS_OFFICIAL_IMAGE", "weishaw/sub2api"),
		State:         env("OPS_STATE", "./state"), Listen: env("OPS_LISTEN", "127.0.0.1:8787"),
		Upstream: env("OPS_UPSTREAM", "Wei-Shaw/sub2api"), BuildRepo: os.Getenv("OPS_BUILD_REPO"), BuildRef: env("OPS_BUILD_REF", "main"),
		Image: os.Getenv("OPS_IMAGE"), SandboxImage: os.Getenv("OPS_SANDBOX_IMAGE"), Origin: os.Getenv("OPS_ORIGIN"),
		HealthURL: env("OPS_HEALTH_URL", "http://127.0.0.1:18080/health"), Webhook: os.Getenv("OPS_WEBHOOK"),
		DeploymentDir: env("OPS_DEPLOY_DIR", "/opt/sub2api-deploy"), Project: env("OPS_COMPOSE_PROJECT", "sub2api-deploy"),
		App: env("OPS_APP_SERVICE", "sub2api"), Postgres: env("OPS_POSTGRES_SERVICE", "postgres"),
	}
	c.Compose = env("OPS_COMPOSE_FILE", filepath.Join(c.DeploymentDir, "docker-compose.yml"))
	c.Override = env("OPS_COMPOSE_OVERRIDE", filepath.Join(c.DeploymentDir, "docker-compose.ops.yml"))
	c.AutoDeploy = os.Getenv("OPS_ALLOW_DEPLOY") == "true"
	var err error
	c.Poll, err = time.ParseDuration(env("OPS_POLL", "10m"))
	if err != nil || c.Poll < time.Minute {
		return c, errors.New("OPS_POLL must be at least one minute")
	}
	c.RetainBackups, err = strconv.Atoi(env("OPS_RETAIN_BACKUPS", "10"))
	if err != nil || c.RetainBackups < 2 {
		return c, errors.New("OPS_RETAIN_BACKUPS must be at least 2")
	}
	c.AdminToken, err = credential("OPS_ADMIN_TOKEN")
	if err != nil || len(c.AdminToken) < 32 {
		return c, errors.New("OPS_ADMIN_TOKEN or OPS_ADMIN_TOKEN_FILE must supply at least 32 characters")
	}
	c.GitHubToken, err = credential("OPS_GITHUB_TOKEN")
	if err != nil {
		return c, err
	}
	if !repository.MatchString(c.Upstream) || !branch.MatchString(c.BuildRef) || strings.Contains(c.BuildRef, "..") {
		return c, errors.New("invalid upstream repository or build branch")
	}
	if c.BuildRepo != "" && (!repository.MatchString(c.BuildRepo) || strings.EqualFold(c.BuildRepo, c.Upstream) || !imageName.MatchString(c.Image) || !imageDigest.MatchString(c.SandboxImage)) {
		return c, errors.New("build integration requires an independent OPS_BUILD_REPO, OPS_IMAGE and immutable OPS_SANDBOX_IMAGE")
	}
	for _, v := range []string{c.App, c.Postgres, c.Project} {
		if !serviceName.MatchString(v) {
			return c, errors.New("invalid Compose project or service name")
		}
	}
	if !filepath.IsAbs(c.DeploymentDir) || filepath.Dir(c.Compose) != c.DeploymentDir || filepath.Dir(c.Override) != c.DeploymentDir || c.Compose == c.Override {
		return c, errors.New("Compose paths must be distinct absolute files within OPS_DEPLOY_DIR")
	}
	for _, p := range strings.Split(os.Getenv("OPS_BACKUP_FILES"), ",") {
		if p == "" {
			continue
		}
		if !safePath(p) {
			return c, fmt.Errorf("invalid backup file %s", p)
		}
		c.ConfigCopies = append(c.ConfigCopies, p)
	}
	for _, value := range []string{c.HealthURL, c.Origin, c.Webhook} {
		if value == "" {
			continue
		}
		parsed, e := url.Parse(value)
		if e != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return c, errors.New("invalid HTTP URL in configuration")
		}
	}
	if c.App == c.Postgres {
		return c, errors.New("app and PostgreSQL services must be distinct")
	}
	return c, nil
}

func randomID(n int) (string, error) {
	b := make([]byte, n)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

func writeAtomic(filename string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(filename)
	file, err := os.CreateTemp(dir, ".subops-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err = file.Chmod(mode); err == nil {
		_, err = file.Write(data)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(file.Name(), filename); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
