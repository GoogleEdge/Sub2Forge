package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"
)

const maxPackage = 8 << 20
const maxBundle = 24 << 20

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
var sha = regexp.MustCompile(`^[a-f0-9]{40}$`)
var digest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Manifest struct {
	ID           string            `json:"id" yaml:"id"`
	Name         string            `json:"name" yaml:"name"`
	Version      string            `json:"version" yaml:"version"`
	Author       string            `json:"author" yaml:"author"`
	Upstream     string            `json:"upstream" yaml:"upstream"`
	Priority     int               `json:"priority" yaml:"priority"`
	Dependencies map[string]string `json:"dependencies" yaml:"dependencies"`
	After        []string          `json:"after" yaml:"after"`
	Conflicts    []string          `json:"conflicts" yaml:"conflicts"`
	RollbackSafe bool              `json:"rollback_safe" yaml:"rollback_safe"`
	ConfigSchema map[string]Field  `json:"config_schema" yaml:"config_schema"`
	Operations   []Operation       `json:"operations" yaml:"operations"`
}

type Field struct {
	Type    string   `json:"type" yaml:"type"`
	Label   string   `json:"label" yaml:"label"`
	Options []string `json:"options" yaml:"options"`
}

type Operation struct {
	Type   string `json:"type" yaml:"type"`
	File   string `json:"file" yaml:"file"`
	Target string `json:"target" yaml:"target"`
}

type Plugin struct {
	Manifest
	SHA256           string `json:"sha256"`
	Enabled          bool   `json:"enabled"`
	Policy           string `json:"policy"`
	PriorityOverride *int   `json:"priority_override,omitempty"`
}

type Release struct {
	Tag       string `json:"tag"`
	Commit    string `json:"commit"`
	Published string `json:"published"`
}

type BuildLock struct {
	ID           string            `json:"id"`
	Upstream     string            `json:"upstream"`
	Release      Release           `json:"release"`
	Plugins      []Plugin          `json:"plugins"`
	Platform     string            `json:"platform"`
	SandboxImage string            `json:"sandbox_image"`
	BuildArgs    map[string]string `json:"build_args"`
}

type Report struct {
	ID               string              `json:"id"`
	Included         []string            `json:"included"`
	Excluded         map[string]string   `json:"excluded"`
	Writes           map[string][]string `json:"writes"`
	BaseMigrationSHA string              `json:"base_migration_sha"`
	MigrationSHA     string              `json:"migration_sha"`
	RollbackSafe     bool                `json:"rollback_safe"`
	Error            string              `json:"error,omitempty"`
	Image            string              `json:"image,omitempty"`
	WorkflowCommit   string              `json:"workflow_commit"`
	RunnerImage      string              `json:"runner_image"`
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func safePath(p string) bool {
	if p == "" || strings.ContainsAny(p, "\\:\x00") || path.IsAbs(p) || path.Clean(p) != p {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func unzip(data []byte, limit uint64) (map[string][]byte, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	entries := map[string][]byte{}
	names := map[string]bool{}
	var total uint64
	if len(reader.File) > 2000 {
		return nil, errors.New("archive has too many entries")
	}
	for _, entry := range reader.File {
		name := strings.TrimSuffix(entry.Name, "/")
		key := strings.ToLower(name)
		if !safePath(name) || names[key] {
			return nil, fmt.Errorf("unsafe or duplicate archive entry %q", name)
		}
		names[key] = true
		if entry.Mode().IsDir() {
			continue
		}
		if !entry.Mode().IsRegular() || entry.UncompressedSize64 > limit-total {
			return nil, fmt.Errorf("archive entry exceeds limits or is not a regular file: %s", name)
		}
		f, err := entry.Open()
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(io.LimitReader(f, int64(limit-total)+1))
		f.Close()
		if err != nil || uint64(len(content)) != entry.UncompressedSize64 {
			return nil, fmt.Errorf("invalid archive entry %s", name)
		}
		total += uint64(len(content))
		entries[name] = content
	}
	return entries, nil
}

func parsePackage(data []byte) (Manifest, map[string][]byte, error) {
	var m Manifest
	if len(data) > maxPackage {
		return m, nil, errors.New("package exceeds 8 MiB")
	}
	entries, err := unzip(data, 24<<20)
	if err != nil {
		return m, nil, err
	}
	content, jsonExists := entries["manifest.json"]
	yamlContent, yamlExists := entries["manifest.yaml"]
	if jsonExists == yamlExists {
		return m, nil, errors.New("provide exactly one manifest.json or manifest.yaml")
	}
	if jsonExists {
		decoder := json.NewDecoder(bytes.NewReader(content))
		decoder.DisallowUnknownFields()
		err = decoder.Decode(&m)
		if err == nil && decoder.Decode(new(any)) != io.EOF {
			err = errors.New("trailing manifest content")
		}
	} else {
		decoder := yaml.NewDecoder(bytes.NewReader(yamlContent))
		decoder.KnownFields(true)
		err = decoder.Decode(&m)
		if err == nil && decoder.Decode(new(any)) != io.EOF {
			err = errors.New("trailing manifest content")
		}
	}
	if err != nil {
		return m, nil, err
	}
	if !identifier.MatchString(m.ID) || m.Name == "" || m.Author == "" {
		return m, nil, errors.New("manifest requires id, name and author")
	}
	if _, err := semver.StrictNewVersion(m.Version); err != nil {
		return m, nil, err
	}
	if _, err := semver.NewConstraint(m.Upstream); err != nil {
		return m, nil, fmt.Errorf("upstream constraint: %w", err)
	}
	for id, constraint := range m.Dependencies {
		if !identifier.MatchString(id) || id == m.ID {
			return m, nil, fmt.Errorf("invalid dependency %q", id)
		}
		if _, err := semver.NewConstraint(constraint); err != nil {
			return m, nil, fmt.Errorf("dependency %s: %w", id, err)
		}
	}
	for _, id := range append(append([]string{}, m.After...), m.Conflicts...) {
		if !identifier.MatchString(id) || id == m.ID {
			return m, nil, fmt.Errorf("invalid plugin reference %q", id)
		}
	}
	for name, f := range m.ConfigSchema {
		if !identifier.MatchString(name) {
			return m, nil, fmt.Errorf("invalid configuration key %q", name)
		}
		switch f.Type {
		case "text", "number", "switch", "password", "structured":
		case "select":
			if len(f.Options) == 0 {
				return m, nil, fmt.Errorf("%s requires options", name)
			}
		default:
			return m, nil, fmt.Errorf("unknown configuration type for %s", name)
		}
	}
	for _, op := range m.Operations {
		if _, ok := entries[op.File]; !ok || op.File == "manifest.json" || op.File == "manifest.yaml" {
			return m, nil, fmt.Errorf("operation file missing: %q", op.File)
		}
		switch op.Type {
		case "patch", "shell", "python", "transform":
			if op.Target != "" {
				return m, nil, fmt.Errorf("%s does not take a target", op.Type)
			}
		case "add", "replace":
			if !safePath(op.Target) {
				return m, nil, fmt.Errorf("invalid target %q", op.Target)
			}
		default:
			return m, nil, fmt.Errorf("unknown operation %q", op.Type)
		}
	}
	return m, entries, nil
}

func resolve(lock BuildLock, denied map[string]string) ([]Plugin, error) {
	version, err := semver.StrictNewVersion(strings.TrimPrefix(lock.Release.Tag, "v"))
	if err != nil || version.Prerelease() != "" {
		return nil, errors.New("invalid stable upstream version")
	}
	selected := map[string]Plugin{}
	for _, p := range lock.Plugins {
		if p.Enabled {
			selected[p.ID] = p
		}
	}
	ids := keys(selected)
	exclude := func(p Plugin, why string) error {
		if p.Policy != "permissive" {
			return fmt.Errorf("strict plugin %s: %s", p.ID, why)
		}
		denied[p.ID] = why
		return nil
	}
	for _, id := range ids {
		p := selected[id]
		match, e := semver.NewConstraint(p.Upstream)
		if e != nil {
			return nil, e
		}
		if !match.Check(version) {
			if err := exclude(p, "upstream "+lock.Release.Tag+" is outside "+p.Upstream); err != nil {
				return nil, err
			}
		}
	}
	for {
		changed := false
		for _, id := range ids {
			if denied[id] != "" {
				continue
			}
			p := selected[id]
			for _, dep := range keys(p.Dependencies) {
				required := p.Dependencies[dep]
				candidate, ok := selected[dep]
				v, e := semver.StrictNewVersion(candidate.Version)
				constraint, ce := semver.NewConstraint(required)
				if ce != nil {
					return nil, ce
				}
				if !ok || denied[dep] != "" || e != nil || !constraint.Check(v) {
					if err := exclude(p, fmt.Sprintf("requires %s %s", dep, required)); err != nil {
						return nil, err
					}
					changed = true
					break
				}
			}
		}
		if !changed {
			break
		}
	}
	remaining := map[string]Plugin{}
	for _, id := range ids {
		if denied[id] != "" {
			continue
		}
		p := selected[id]
		for _, other := range p.Conflicts {
			if _, ok := selected[other]; ok && denied[other] == "" {
				return nil, fmt.Errorf("plugins %s and %s are mutually exclusive", id, other)
			}
		}
		remaining[id] = p
	}
	out := []Plugin{}
	priority := func(p Plugin) int {
		if p.PriorityOverride != nil {
			return *p.PriorityOverride
		}
		return p.Priority
	}
	for len(remaining) > 0 {
		ready := []Plugin{}
		for _, p := range remaining {
			blocked := false
			for _, dep := range append(keys(p.Dependencies), p.After...) {
				if _, ok := remaining[dep]; ok {
					blocked = true
					break
				}
			}
			if !blocked {
				ready = append(ready, p)
			}
		}
		if len(ready) == 0 {
			return nil, fmt.Errorf("plugin ordering cycle involving %s", strings.Join(keys(remaining), ", "))
		}
		sort.Slice(ready, func(i, j int) bool {
			if priority(ready[i]) == priority(ready[j]) {
				return ready[i].ID < ready[j].ID
			}
			return priority(ready[i]) < priority(ready[j])
		})
		out = append(out, ready[0])
		delete(remaining, ready[0].ID)
	}
	return out, nil
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func snapshot(root string) (map[string]string, error) {
	result := map[string]string{}
	var total int64
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if filename == root {
			return nil
		}
		rel, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !safePath(name) {
			return fmt.Errorf("unsafe source path %q", name)
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		if !info.Mode().IsRegular() || info.Size() > 96<<20 || total > 512<<20 || len(result) > 40000 {
			return fmt.Errorf("unsupported source file or source size limit exceeded: %s", name)
		}
		data, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		result[name] = fmt.Sprintf("%03o:%s", info.Mode().Perm()&0111, hash(data))
		return nil
	})
	return result, err
}

func writeSource(root, name string, data []byte, mode string) error {
	if !safePath(name) {
		return fmt.Errorf("unsafe destination %q", name)
	}
	target := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Lstat(target)
	switch {
	case err == nil:
		if mode == "add" || !info.Mode().IsRegular() {
			return fmt.Errorf("cannot %s existing %s", mode, name)
		}
	case errors.Is(err, os.ErrNotExist):
		if mode != "add" {
			return fmt.Errorf("missing target %s", name)
		}
	case err != nil:
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	return os.WriteFile(target, data, 0644)
}

type Transformation struct {
	Path    string `json:"path" yaml:"path"`
	Find    string `json:"find" yaml:"find"`
	Replace string `json:"replace" yaml:"replace"`
	Count   int    `json:"count" yaml:"count"`
}

func applyPackage(ctx context.Context, root string, lock BuildLock, p Plugin, entries map[string][]byte) error {
	temp, err := os.MkdirTemp("", "subops-plugin-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.Chmod(temp, 0755); err != nil {
		return err
	}
	for _, name := range keys(entries) {
		if err := writeSource(temp, name, entries[name], "add"); err != nil {
			return err
		}
	}
	for _, op := range p.Operations {
		switch op.Type {
		case "add", "replace":
			err = writeSource(root, op.Target, entries[op.File], op.Type)
		case "transform":
			var changes []Transformation
			decoder := yaml.NewDecoder(bytes.NewReader(entries[op.File]))
			decoder.KnownFields(true)
			if err = decoder.Decode(&changes); err != nil {
				return err
			}
			if decoder.Decode(new(any)) != io.EOF {
				return errors.New("trailing transformation content")
			}
			for _, rule := range changes {
				if !safePath(rule.Path) || rule.Find == "" || rule.Count < 1 {
					return errors.New("invalid transformation rule")
				}
				original, e := os.ReadFile(filepath.Join(root, filepath.FromSlash(rule.Path)))
				if e != nil {
					return e
				}
				if n := bytes.Count(original, []byte(rule.Find)); n != rule.Count {
					return fmt.Errorf("%s: expected %d anchor occurrences, found %d", rule.Path, rule.Count, n)
				}
				if e = writeSource(root, rule.Path, bytes.ReplaceAll(original, []byte(rule.Find), []byte(rule.Replace)), "replace"); e != nil {
					return e
				}
			}
		case "patch":
			cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "apply", "--whitespace=nowarn", "--", filepath.Join(temp, op.File))
			cmd.Dir = root
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + temp, "GIT_CONFIG_NOSYSTEM=1", "GIT_CEILING_DIRECTORIES=" + filepath.Dir(root)}
			out, e := cmd.CombinedOutput()
			if e != nil {
				err = fmt.Errorf("patch application: %w: %.4000s", e, out)
			}
		case "shell", "python":
			interval, cancel := context.WithTimeout(ctx, 2*time.Minute)
			interpreter := "/bin/sh"
			if op.Type == "python" {
				interpreter = "/usr/local/bin/python3"
			}
			name := "subops-" + lock.ID[:12] + "-" + p.ID
			cmd := exec.CommandContext(interval, "docker", "run", "--name", name, "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "96", "--memory", "512m", "--cpus", "1", "--tmpfs", "/tmp:rw,nosuid,nodev,size=64m", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--workdir", "/source", "--mount", "type=bind,src="+root+",dst=/source", "--mount", "type=bind,src="+temp+",dst=/plugin,readonly", "--entrypoint", interpreter, lock.SandboxImage, "/plugin/"+op.File)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			err = cmd.Run()
			cancel()
			if err != nil {
				cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
				_ = exec.CommandContext(cleanup, "docker", "rm", "-f", name).Run()
				stop()
			}
		}
		if err != nil {
			return fmt.Errorf("%s %s: %w", op.Type, op.File, err)
		}
		if _, err = snapshot(root); err != nil {
			return err
		}
	}
	return nil
}

func applyBundle(ctx context.Context, bundlePath, source, output, reportPath string) (report Report, resultErr error) {
	report = Report{Included: []string{}, Excluded: map[string]string{}, Writes: map[string][]string{}, RollbackSafe: true}
	defer func() {
		if resultErr != nil {
			report.Error = resultErr.Error()
		}
		data, _ := json.MarshalIndent(report, "", "  ")
		if err := os.WriteFile(reportPath, data, 0644); resultErr == nil && err != nil {
			resultErr = err
		}
	}()
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		return report, err
	}
	archive, err := unzip(raw, maxBundle+1<<20)
	if err != nil {
		return report, err
	}
	var lock BuildLock
	if err = json.Unmarshal(archive["lock.json"], &lock); err != nil {
		return report, err
	}
	report.ID = lock.ID
	if !digest.MatchString(lock.ID) || !sha.MatchString(lock.Release.Commit) || !imageDigest.MatchString(lock.SandboxImage) || !repository.MatchString(lock.Upstream) {
		return report, errors.New("invalid build lock")
	}
	cmd := exec.CommandContext(ctx, "git", "-C", source, "rev-parse", "HEAD")
	revision, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(revision)) != lock.Release.Commit {
		return report, errors.New("upstream checkout does not match build lock")
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return report, err
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return report, err
	}
	if !strings.HasSuffix(output, "/custom-source") {
		return report, errors.New("output directory must be named custom-source")
	}
	if _, err = os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		return report, errors.New("output directory must not exist")
	}
	// Source comes from a pinned Git checkout. Exclude its administration directory.
	sourceFS := os.DirFS(source)
	base := filepath.Join(filepath.Dir(output), ".subops-source-"+lock.ID[:12])
	if err = os.Mkdir(base, 0755); err != nil {
		return report, err
	}
	defer os.RemoveAll(base)
	entries, err := fs.ReadDir(sourceFS, ".")
	if err != nil {
		return report, err
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		src := filepath.Join(source, entry.Name())
		dst := filepath.Join(base, entry.Name())
		if entry.IsDir() {
			if err = os.CopyFS(dst, os.DirFS(src)); err != nil {
				return report, err
			}
		} else {
			info, e := entry.Info()
			if e != nil || !info.Mode().IsRegular() {
				return report, fmt.Errorf("unexpected source entry %s", entry.Name())
			}
			data, e := os.ReadFile(src)
			if e != nil {
				return report, e
			}
			if err = os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
				return report, err
			}
		}
	}
	attempts := 0
	for {
		order, err := resolve(lock, report.Excluded)
		if err != nil {
			return report, err
		}
		if attempts > len(lock.Plugins) {
			return report, errors.New("plugin resolution did not converge")
		}
		if err = os.CopyFS(output, os.DirFS(base)); err != nil {
			return report, err
		}
		before, err := snapshot(output)
		if err != nil {
			return report, err
		}
		report.BaseMigrationSHA = migrationHash(before)
		report.Included = []string{}
		report.Writes = map[string][]string{}
		report.RollbackSafe = true
		ownership := map[string]string{}
		retry := false
		for _, p := range order {
			data := archive["plugins/"+p.ID+".zip"]
			if !digest.MatchString(p.SHA256) || hash(data) != p.SHA256 {
				return report, fmt.Errorf("package digest mismatch: %s", p.ID)
			}
			m, packageEntries, err := parsePackage(data)
			manifestBytes, _ := json.Marshal(m)
			lockedBytes, _ := json.Marshal(p.Manifest)
			if err != nil || !bytes.Equal(manifestBytes, lockedBytes) {
				return report, fmt.Errorf("manifest differs from build lock for %s", p.ID)
			}
			if err = applyPackage(ctx, output, lock, p, packageEntries); err != nil {
				if p.Policy != "permissive" {
					return report, fmt.Errorf("strict plugin %s: %w", p.ID, err)
				}
				report.Excluded[p.ID] = err.Error()
				retry = true
				break
			}
			after, err := snapshot(output)
			if err != nil {
				return report, err
			}
			changes := map[string]bool{}
			for name, previous := range before {
				if after[name] != previous {
					changes[name] = true
				}
			}
			for name := range after {
				if _, exists := before[name]; !exists {
					changes[name] = true
				}
			}
			for _, name := range keys(changes) {
				for _, existing := range keys(ownership) {
					owner := ownership[existing]
					if existing == name || strings.HasPrefix(existing, name+"/") || strings.HasPrefix(name, existing+"/") {
						return report, fmt.Errorf("source modification conflict: %s and %s overlap at %s / %s", owner, p.ID, existing, name)
					}
				}
			}
			for name := range changes {
				ownership[name] = p.ID
			}
			report.Writes[p.ID] = keys(changes)
			report.Included = append(report.Included, p.ID)
			report.RollbackSafe = report.RollbackSafe && p.RollbackSafe
			before = after
		}
		if retry {
			attempts++
			if err = os.RemoveAll(output); err != nil {
				return report, err
			}
			continue
		}
		report.MigrationSHA = migrationHash(before)
		return report, nil
	}
}

func migrationHash(files map[string]string) string {
	migrations := map[string]string{}
	for name, value := range files {
		if strings.HasPrefix(name, "backend/migrations/") {
			migrations[name] = value
		}
	}
	data, _ := json.Marshal(migrations)
	return hash(data)
}
