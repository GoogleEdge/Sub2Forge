package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Compose struct{ config Config }

func (d Compose) docker(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = d.config.DeploymentDir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "DOCKER_CONFIG=" + env("DOCKER_CONFIG", filepath.Join(os.Getenv("HOME"), ".docker"))}
	return cmd
}

func (d Compose) cmd(ctx context.Context, override bool, args ...string) *exec.Cmd {
	c := d.config
	flags := []string{"compose", "--project-directory", c.DeploymentDir, "-p", c.Project, "-f", c.Compose}
	if override {
		flags = append(flags, "-f", c.Override)
	}
	return d.docker(ctx, append(flags, args...)...)
}

func commandOutput(cmd *exec.Cmd, label string) (string, error) {
	data, e := cmd.Output()
	if e != nil {
		return "", fmt.Errorf("%s failed: %w", label, e)
	}
	return strings.TrimSpace(string(data)), nil
}

func (d Compose) configHash(ctx context.Context) (string, error) {
	data, e := commandOutput(d.cmd(ctx, false, "config", "--format", "json"), "render base Compose configuration")
	if e != nil {
		return "", e
	}
	var config struct {
		Services map[string]struct {
			Image string          `json:"image"`
			Build json.RawMessage `json:"build"`
		} `json:"services"`
	}
	if err := json.Unmarshal([]byte(data), &config); err != nil {
		return "", err
	}
	app, exists := config.Services[d.config.App]
	if !exists || app.Image == "" || len(app.Build) > 0 {
		return "", errors.New("application Compose service must have an image and no build configuration")
	}
	if _, ok := config.Services[d.config.Postgres]; !ok {
		return "", errors.New("PostgreSQL service is missing")
	}
	return hash([]byte(data)), nil
}

type Container struct {
	Reference   string `json:"reference"`
	ID          string `json:"id"`
	Image       string `json:"image"`
	Status      string `json:"status"`
	ConfigHash  string `json:"config_hash"`
	ConfigFiles string `json:"config_files"`
	WorkingDir  string `json:"working_dir"`
}

func (d Compose) container(ctx context.Context, override bool, service string) (Container, error) {
	var container Container
	id, err := commandOutput(d.cmd(ctx, override, "ps", "-a", "-q", service), "identify Compose "+service)
	if err != nil {
		return container, err
	}
	if !digest.MatchString(id) {
		return container, errors.New("expected exactly one Compose container for " + service)
	}
	format := `{"id":{{json .Id}},"image":{{json .Image}},"reference":{{json .Config.Image}},"status":{{json .State.Status}},"config_hash":{{json (index .Config.Labels "com.docker.compose.config-hash")}},"config_files":{{json (index .Config.Labels "com.docker.compose.project.config_files")}},"working_dir":{{json (index .Config.Labels "com.docker.compose.project.working_dir")}}}`
	data, err := commandOutput(d.docker(ctx, "inspect", "--format", format, id), "inspect Compose container")
	if err != nil {
		return container, err
	}
	err = json.Unmarshal([]byte(data), &container)
	if err != nil || container.ID != id || !strings.HasPrefix(container.Image, "sha256:") || !digest.MatchString(strings.TrimPrefix(container.Image, "sha256:")) {
		return container, errors.New("invalid Compose container metadata")
	}
	return container, nil
}

func (d Compose) inspect(ctx context.Context) (Adoption, error) {
	hash, err := d.configHash(ctx)
	if err != nil {
		return Adoption{}, err
	}
	if _, err = os.Lstat(d.config.Override); !errors.Is(err, os.ErrNotExist) {
		return Adoption{}, errors.New("management override already exists")
	}
	app, err := d.container(ctx, false, d.config.App)
	if err != nil {
		return Adoption{}, err
	}
	db, err := d.container(ctx, false, d.config.Postgres)
	if err != nil {
		return Adoption{}, err
	}
	if app.Status != "running" || db.Status != "running" {
		return Adoption{}, errors.New("application and PostgreSQL must be running")
	}
	if app.ConfigFiles != d.config.Compose || app.WorkingDir != d.config.DeploymentDir {
		return Adoption{}, errors.New("running project uses a different Compose file set or working directory")
	}
	hashOutput, err := commandOutput(d.cmd(ctx, false, "config", "--hash", d.config.App), "compare running Compose service configuration")
	fields := strings.Fields(hashOutput)
	if err != nil || len(fields) != 2 || fields[0] != d.config.App || fields[1] != app.ConfigHash {
		return Adoption{}, errors.New("running Compose service differs from rendered configuration")
	}
	if err = d.health(ctx, 1); err != nil {
		return Adoption{}, err
	}
	return Adoption{Container: app.ID, ContainerImage: app.Image, ContainerRef: app.Reference, ConfigSHA: hash}, nil
}

func (d Compose) preserve(ctx context.Context, image string) (string, error) {
	if !strings.HasPrefix(image, "sha256:") || !digest.MatchString(strings.TrimPrefix(image, "sha256:")) {
		return "", errors.New("invalid Docker image ID")
	}
	tag := "sub2api-ops-retained:" + strings.TrimPrefix(image, "sha256:")
	_, err := commandOutput(d.docker(ctx, "image", "tag", image, tag), "preserve local rollback image")
	return tag, err
}

func overrideData(app, image, pluginConfig string) []byte {
	service := map[string]any{"image": image}
	if pluginConfig != "" {
		// Compose expects a YAML boolean for read_only.
		service["volumes"] = []map[string]any{{"type": "bind", "source": pluginConfig, "target": "/etc/sub2api-ops/plugins", "read_only": true}}
	}
	data, _ := json.MarshalIndent(map[string]any{"services": map[string]any{app: service}}, "", "  ")
	return data
}

func (d Compose) health(ctx context.Context, attempts int) error {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	consecutive := 0
	needed := 3
	if attempts == 1 {
		needed = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		request, e := http.NewRequestWithContext(ctx, "GET", d.config.HealthURL, nil)
		if e != nil {
			return e
		}
		resp, e := client.Do(request)
		if e == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				consecutive++
			} else {
				consecutive = 0
			}
			if consecutive == needed {
				return nil
			}
		} else {
			consecutive = 0
		}
		if attempt+1 < attempts {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
	}
	return errors.New("application health endpoint did not return enough consecutive successful checks")
}

func (d Compose) pg(ctx context.Context, override bool, kind string) *exec.Cmd {
	common := `export PGPASSWORD="${POSTGRES_PASSWORD:-}"; `
	options := `-U "${POSTGRES_USER:-postgres}" -d "${POSTGRES_DB:-${POSTGRES_USER:-postgres}}"`
	args := common
	switch kind {
	case "schema":
		args += `pg_dump --schema-only --no-owner --no-privileges ` + options
	case "ledger":
		args += `psql -X -v ON_ERROR_STOP=1 -At ` + options + ` -c 'SELECT row_to_json(m)::text FROM (SELECT filename, checksum FROM schema_migrations ORDER BY filename) m'`
	default:
		args += `pg_dump --format=custom ` + options
	}
	return d.cmd(ctx, override, "exec", "-T", d.config.Postgres, "sh", "-ec", args)
}

var pgRandom = regexp.MustCompile(`(?m)^\\(?:un)?restrict [^\r\n]+\r?\n`)

func (d Compose) schema(ctx context.Context, override bool) (string, error) {
	ddl, err := commandOutput(d.pg(ctx, override, "schema"), "capture PostgreSQL schema")
	if err != nil {
		return "", err
	}
	ledger, err := commandOutput(d.pg(ctx, override, "ledger"), "capture PostgreSQL migration history")
	if err != nil {
		return "", err
	}
	return hash([]byte(pgRandom.ReplaceAllString(ddl, "") + "\x00" + ledger)), nil
}

func (d Compose) backup(ctx context.Context, override bool, dir string) (string, error) {
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	if err := captureFile(d.config.Compose, filepath.Join(dir, "compose.yml")); err != nil {
		return "", err
	}
	if override {
		if err := captureFile(d.config.Override, filepath.Join(dir, "override.yml")); err != nil {
			return "", err
		}
	}
	for _, rel := range d.config.ConfigCopies {
		dest := filepath.Join(dir, "configuration", rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return "", err
		}
		source, err := filepath.EvalSymlinks(filepath.Join(d.config.DeploymentDir, rel))
		if err != nil {
			return "", err
		}
		if !strings.HasPrefix(source, d.config.DeploymentDir+string(os.PathSeparator)) {
			return "", errors.New("backup file escapes deployment directory")
		}
		if err = captureFile(source, dest); err != nil {
			return "", err
		}
	}
	file, err := os.OpenFile(filepath.Join(dir, "database.dump"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", err
	}
	cmd := d.pg(ctx, override, "dump")
	cmd.Stdout = file
	err = cmd.Run()
	if err == nil {
		err = file.Sync()
	}
	if e := file.Close(); err == nil {
		err = e
	}
	if err != nil {
		return "", fmt.Errorf("PostgreSQL backup failed: %w", err)
	}
	dump, err := os.Open(filepath.Join(dir, "database.dump"))
	if err != nil {
		return "", err
	}
	defer dump.Close()
	validate := d.cmd(ctx, override, "exec", "-T", d.config.Postgres, "pg_restore", "--list")
	validate.Stdin = dump
	validate.Stdout = io.Discard
	if err = validate.Run(); err != nil {
		return "", errors.New("PostgreSQL backup could not be read by pg_restore")
	}
	// An unknown ledger prevents automatic rollback but does not invalidate the dump.
	schema, _ := d.schema(ctx, override)
	return schema, nil
}

func (d Compose) recreate(ctx context.Context) error {
	_, err := commandOutput(d.cmd(ctx, true, "up", "-d", "--no-deps", "--no-build", "--pull", "never", "--force-recreate", d.config.App), "replace application container")
	return err
}

func (d Compose) metrics(ctx context.Context, override bool) map[string]any {
	result := map[string]any{"healthy": d.health(ctx, 1) == nil}
	current, err := d.container(ctx, override, d.config.App)
	if err != nil {
		result["container_error"] = err.Error()
		return result
	}
	result["container"] = current
	raw, err := commandOutput(d.docker(ctx, "stats", "--no-stream", "--format", "{{json .}}", current.ID), "read container resource usage")
	if err == nil {
		var stats map[string]any
		if json.Unmarshal([]byte(raw), &stats) == nil {
			result["stats"] = stats
		}
	}
	return result
}

func pruneBackups(dir string, keep int, protected string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type backup struct {
		name string
		time time.Time
	}
	candidates := []backup{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && entry.IsDir() && regexp.MustCompile(`^[a-f0-9]{24}$`).MatchString(entry.Name()) {
			candidates = append(candidates, backup{entry.Name(), info.ModTime()})
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].time.After(candidates[j].time) })
	for i, candidate := range candidates {
		if i >= keep && candidate.name != protected {
			_ = os.RemoveAll(filepath.Join(dir, candidate.name))
		}
	}
}
