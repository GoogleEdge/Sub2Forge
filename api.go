package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type API struct{ m *Manager }

func send(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
func rejected(w http.ResponseWriter, err error) {
	send(w, 400, map[string]string{"error": err.Error()})
}
func respond(w http.ResponseWriter, value any, err error) {
	if err != nil {
		rejected(w, err)
		return
	}
	send(w, 200, value)
}
func decode(w http.ResponseWriter, r *http.Request, value any, limit int64) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func (a API) actor(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return ""
	}
	token := strings.TrimPrefix(auth, "Bearer ")
	if subtle.ConstantTimeCompare([]byte(token), []byte(a.m.c.AdminToken)) == 1 {
		return "administrator"
	}
	if len(token) != 64 || !digest.MatchString(token) {
		return ""
	}
	sum := hash([]byte(token))
	if t, ok := a.m.s.token(sum); ok {
		return t.Name
	}
	return ""
}

func (a API) routes(static http.Handler) http.Handler {
	protected := http.NewServeMux()
	protected.HandleFunc("GET /api/status", a.status)
	protected.HandleFunc("GET /api/metrics", a.metrics)
	protected.HandleFunc("GET /api/app/logs", a.appLogs)
	protected.HandleFunc("GET /api/upstream", a.upstream)
	protected.HandleFunc("POST /api/upstream/check", func(w http.ResponseWriter, r *http.Request) {
		signal(a.m.manualPoll)
		send(w, 202, map[string]bool{"queued": true})
	})
	protected.HandleFunc("GET /api/docs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(pluginDocs)
	})
	protected.HandleFunc("POST /api/plugins", a.install)
	protected.HandleFunc("POST /api/plugins/import", a.importPlugin)
	protected.HandleFunc("GET /api/plugins/{id}/package", a.packageBytes)
	protected.HandleFunc("PATCH /api/plugins/{id}", a.plugin)
	protected.HandleFunc("DELETE /api/plugins/{id}", a.plugin)
	protected.HandleFunc("GET /api/plugins/{id}/config", a.configGet)
	protected.HandleFunc("PUT /api/plugins/{id}/config", a.configPut)
	protected.HandleFunc("PUT /api/settings", a.settings)
	protected.HandleFunc("POST /api/builds", a.build)
	protected.HandleFunc("GET /api/builds/{id}", a.buildInfo)
	protected.HandleFunc("GET /api/builds/{id}/logs", a.buildLogs)
	protected.HandleFunc("POST /api/deployments", a.deployment)
	protected.HandleFunc("DELETE /api/deployments/{id}", a.cancelDeployment)
	protected.HandleFunc("POST /api/deployments/rollback", a.rollback)
	protected.HandleFunc("POST /api/adoption", a.adopt)
	protected.HandleFunc("POST /api/recovery", a.recovery)
	protected.HandleFunc("GET /api/backups", a.backups)
	protected.HandleFunc("GET /api/backups/{id}", a.backupDownload)
	protected.HandleFunc("POST /api/tokens", a.newToken)
	protected.HandleFunc("DELETE /api/tokens/{id}", a.deleteToken)
	protected.HandleFunc("POST /mcp", a.mcp)
	protected.HandleFunc("GET /mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(405) })
	root := http.NewServeMux()
	guard := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && origin != a.m.c.Origin && origin != "http://"+a.m.c.Listen {
			send(w, 403, map[string]string{"error": "origin rejected"})
			return
		}
		actor := a.actor(r)
		if actor == "" {
			send(w, 401, map[string]string{"error": "bearer authentication required"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), actorKey{}, actor)))
	})
	root.Handle("/api/", guard)
	root.Handle("/mcp", guard)
	root.Handle("GET /healthz", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { send(w, 200, map[string]string{"status": "ok"}) }))
	root.Handle("/", static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		root.ServeHTTP(w, r)
	})
}

type actorKey struct{}

func who(r *http.Request) string { value, _ := r.Context().Value(actorKey{}).(string); return value }

func (a API) status(w http.ResponseWriter, r *http.Request) {
	st := a.m.s.get()
	st.PluginConfig = nil
	tokens := make([]map[string]any, 0, len(st.Tokens))
	for _, id := range keys(st.Tokens) {
		t := st.Tokens[id]
		tokens = append(tokens, map[string]any{"id": id, "name": t.Name, "created": t.Created})
	}
	st.Tokens = nil
	send(w, 200, map[string]any{"state": st, "tokens": tokens, "builds": listBuilds(st), "integration": map[string]any{"build_repo": a.m.c.BuildRepo, "ref": a.m.c.BuildRef, "image": a.m.c.Image, "allow_deploy": a.m.c.AutoDeploy}})
}

func (a API) upstream(w http.ResponseWriter, r *http.Request) {
	release := a.m.s.get().Official
	if tag := r.URL.Query().Get("tag"); tag != "" || release == nil {
		value, err := a.m.git.release(r.Context(), tag)
		if err != nil {
			rejected(w, err)
			return
		}
		release = &value
	}
	repo := "https://github.com/" + a.m.c.Upstream
	send(w, 200, map[string]any{"release": release, "repository": repo, "source": repo + "/tree/" + release.Commit, "archive": repo + "/archive/" + release.Commit + ".zip"})
}

func (a API) metrics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	_, err := os.Stat(a.m.c.Override)
	send(w, 200, a.m.compose.metrics(ctx, err == nil))
}

var logSecret = regexp.MustCompile(`(?i)(bearer\s+|(?:password|api[_-]?key|secret|token)\s*[:=]\s*)[^\s,;"']+`)

func (a API) scrub(data string) string {
	for _, value := range []string{a.m.c.AdminToken, a.m.c.GitHubToken} {
		if value != "" {
			data = strings.ReplaceAll(data, value, "[redacted]")
		}
	}
	return logSecret.ReplaceAllString(data, "${1}[redacted]")
}

func (a API) appLogs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	_, err := os.Stat(a.m.c.Override)
	container, err := a.m.compose.container(ctx, err == nil, a.m.c.App)
	if err != nil {
		rejected(w, err)
		return
	}
	cmd := a.m.compose.docker(ctx, "logs", "--tail", "250", "--timestamps", container.ID)
	var output tailBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err = cmd.Run(); err != nil {
		rejected(w, errors.New("container logs are unavailable"))
		return
	}
	send(w, 200, map[string]string{"logs": a.scrub(string(output))})
}

type tailBuffer []byte

func (b *tailBuffer) Write(p []byte) (int, error) {
	const limit = 512 << 10
	n := len(p)
	if len(p) > limit {
		p = p[len(p)-limit:]
	}
	if extra := len(*b) + len(p) - limit; extra > 0 {
		*b = (*b)[extra:]
	}
	*b = append(*b, p...)
	return n, nil
}

func (a API) install(w http.ResponseWriter, r *http.Request) {
	var data []byte
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var input struct {
			ZIP string `json:"zip_base64"`
		}
		err = decode(w, r, &input, 12<<20)
		if err == nil {
			data, err = base64.StdEncoding.DecodeString(input.ZIP)
		}
	} else {
		data, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxPackage))
	}
	if err != nil {
		rejected(w, err)
		return
	}
	plugin, err := a.m.s.install(data, who(r))
	if err == nil {
		signal(a.m.wake)
	}
	respond(w, plugin, err)
}

func internetAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
		return false
	}
	// Permit only public IPv4 or ordinary globally routed IPv6.
	if addr.Is6() {
		return netip.MustParsePrefix("2000::/3").Contains(addr)
	}
	for _, block := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "168.63.129.16/32"} {
		if netip.MustParsePrefix(block).Contains(addr) {
			return false
		}
	}
	return true
}

func importURL(ctx context.Context, location string) ([]byte, error) {
	validate := func(u *url.URL) error {
		if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
			return errors.New("plugin download requires a public HTTPS URL on port 443")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", location, nil)
	if err != nil {
		return nil, err
	}
	if err = validate(req.URL); err != nil {
		return nil, err
	}
	dial := &net.Dialer{Timeout: 7 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(address)
		if e != nil {
			return nil, e
		}
		addresses, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil {
			return nil, e
		}
		for _, addr := range addresses {
			if !internetAddress(addr) {
				return nil, errors.New("plugin URL resolves to a non-public address")
			}
		}
		for _, addr := range addresses {
			conn, e := dial.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
			if e == nil {
				return conn, nil
			}
		}
		return nil, errors.New("could not connect to plugin download host")
	}}
	defer transport.CloseIdleConnections()
	client := http.Client{Timeout: 40 * time.Second, Transport: transport, CheckRedirect: func(r *http.Request, previous []*http.Request) error {
		if len(previous) > 5 {
			return errors.New("too many plugin download redirects")
		}
		return validate(r.URL)
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("plugin download returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPackage+1))
	if err == nil && len(data) > maxPackage {
		err = errors.New("package exceeds 8 MiB")
	}
	return data, err
}

func stripRepoRoot(data []byte) ([]byte, error) {
	entries, err := unzip(data, 24<<20)
	if err != nil {
		return nil, err
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	root := ""
	for _, name := range keys(entries) {
		prefix, rel, found := strings.Cut(name, "/")
		if !found || !safePath(rel) || (root != "" && root != prefix) {
			return nil, errors.New("repository archive must have a single top-level directory")
		}
		root = prefix
		file, err := writer.Create(rel)
		if err != nil {
			return nil, err
		}
		if _, err = file.Write(entries[name]); err != nil {
			return nil, err
		}
	}
	if err = writer.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}

func (a API) importPlugin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		URL        string `json:"url"`
		Repository string `json:"repository"`
		Revision   string `json:"revision"`
		Release    string `json:"release"`
		Asset      string `json:"asset"`
	}
	if err := decode(w, r, &input, 1<<16); err != nil {
		rejected(w, err)
		return
	}
	location := input.URL
	unwrap := false
	if input.Repository != "" {
		if !repository.MatchString(input.Repository) || location != "" {
			rejected(w, errors.New("provide a GitHub owner/repository or a URL"))
			return
		}
		if input.Release != "" && input.Asset != "" {
			location = "https://github.com/" + input.Repository + "/releases/download/" + url.PathEscape(input.Release) + "/" + url.PathEscape(input.Asset)
		} else if input.Revision != "" && input.Release == "" && input.Asset == "" {
			location = "https://codeload.github.com/" + input.Repository + "/zip/" + url.PathEscape(input.Revision)
			unwrap = true
		} else {
			rejected(w, errors.New("provide a repository revision, or a release tag and ZIP asset name"))
			return
		}
	}
	data, err := importURL(r.Context(), location)
	if err == nil && unwrap {
		data, err = stripRepoRoot(data)
	}
	if err != nil {
		rejected(w, err)
		return
	}
	p, err := a.m.s.install(data, who(r))
	if err == nil {
		signal(a.m.wake)
	}
	respond(w, p, err)
}

func (a API) packageBytes(w http.ResponseWriter, r *http.Request) {
	st := a.m.s.get()
	p, ok := st.Plugins[r.PathValue("id")]
	if !ok {
		rejected(w, errors.New("plugin is not installed"))
		return
	}
	data, e := a.m.s.readPackage(p.SHA256)
	if e != nil {
		rejected(w, e)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", p.ID+"-"+p.Version+".zip"))
	_, _ = w.Write(data)
}

func (a API) plugin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var input struct {
		Enabled       *bool  `json:"enabled"`
		Policy        string `json:"policy"`
		Priority      *int   `json:"priority"`
		ResetPriority bool   `json:"reset_priority"`
		Version       string `json:"version"`
	}
	if r.Method == "PATCH" {
		if e := decode(w, r, &input, 1<<16); e != nil {
			rejected(w, e)
			return
		}
	}
	err := a.m.s.update(func(st *State) error {
		p, ok := st.Plugins[id]
		if !ok {
			return errors.New("plugin is not installed")
		}
		if r.Method == "DELETE" {
			delete(st.Plugins, id)
			st.log(who(r), "plugin.uninstall", id)
		} else {
			if input.Version != "" {
				matched := false
				for _, candidate := range st.PackageHistory[id] {
					if candidate.Version == input.Version {
						p.Manifest, p.SHA256 = candidate.Manifest, candidate.SHA256
						matched = true
						break
					}
				}
				if !matched {
					return errors.New("requested plugin version is not retained")
				}
			}
			if input.Enabled != nil {
				p.Enabled = *input.Enabled
			}
			if input.Policy != "" {
				if input.Policy != "strict" && input.Policy != "permissive" {
					return errors.New("unknown incompatibility policy")
				}
				p.Policy = input.Policy
			}
			if input.ResetPriority {
				p.PriorityOverride = nil
			}
			if input.Priority != nil {
				p.PriorityOverride = input.Priority
			}
			st.Plugins[id] = p
			st.log(who(r), "plugin.update", id)
		}
		st.Pending = true
		return nil
	})
	if err == nil {
		signal(a.m.wake)
	}
	respond(w, map[string]bool{"pending": true}, err)
}

func (a API) configGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	st := a.m.s.get()
	plugin, ok := st.Plugins[id]
	if !ok {
		rejected(w, errors.New("plugin is not installed"))
		return
	}
	values := st.PluginConfig[id]
	for _, name := range keys(values) {
		if plugin.ConfigSchema[name].Type == "password" || plugin.ConfigSchema[name].Type == "" {
			delete(values, name)
		}
	}
	send(w, 200, map[string]any{"schema": plugin.ConfigSchema, "values": values})
}

func (a API) configPut(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	a.m.configMu.Lock()
	defer a.m.configMu.Unlock()
	input := map[string]any{}
	if e := decode(w, r, &input, 1<<20); e != nil {
		rejected(w, e)
		return
	}
	err := a.m.s.update(func(st *State) error {
		plugin, ok := st.Plugins[id]
		if !ok {
			return errors.New("plugin is not installed")
		}
		values := st.PluginConfig[id]
		if values == nil {
			values = map[string]any{}
		}
		for _, name := range keys(input) {
			field, e := plugin.ConfigSchema[name]
			if !e {
				return fmt.Errorf("unknown config field %s", name)
			}
			value := input[name]
			if value == nil {
				delete(values, name)
				continue
			}
			valid := false
			switch field.Type {
			case "text", "password":
				_, valid = value.(string)
			case "switch":
				_, valid = value.(bool)
			case "number":
				_, valid = value.(float64)
			case "select":
				for _, option := range field.Options {
					if s, ok := value.(string); ok && s == option {
						valid = true
					}
				}
			case "structured":
				valid = true
			}
			if !valid {
				return fmt.Errorf("invalid value for %s", name)
			}
			values[name] = value
		}
		st.PluginConfig[id] = values
		st.log(who(r), "plugin.config", id)
		return nil
	})
	if err == nil {
		err = a.m.syncConfig(id, a.m.s.get().PluginConfig[id])
	}
	respond(w, map[string]bool{"saved": true}, err)
}

func (m *Manager) syncConfig(id string, values map[string]any) error {
	data, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(m.c.State, "runtime", id+".json")
	if err = writeAtomic(target, data, 0640); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		return os.Chown(target, 0, 1000)
	}
	return nil
}

func (a API) settings(w http.ResponseWriter, r *http.Request) {
	var input Settings
	if e := decode(w, r, &input, 1<<16); e != nil {
		rejected(w, e)
		return
	}
	if input.UpdateMode != "manual" && input.UpdateMode != "automatic" && input.UpdateMode != "semi-automatic" {
		rejected(w, errors.New("unknown release update mode"))
		return
	}
	if input.Strategy != "batch" && input.Strategy != "immediate" && input.Strategy != "scheduled" {
		rejected(w, errors.New("unknown plugin change strategy"))
		return
	}
	if input.Timezone == "" {
		input.Timezone = "Asia/Taipei"
	}
	if _, e := time.LoadLocation(input.Timezone); e != nil {
		rejected(w, e)
		return
	}
	if input.Strategy == "scheduled" {
		if _, e := time.Parse("15:04", input.Schedule); e != nil {
			rejected(w, e)
			return
		}
	}
	err := a.m.s.update(func(st *State) error {
		st.Settings = input
		st.log(who(r), "settings.update", "automation")
		return nil
	})
	if err == nil {
		signal(a.m.manualPoll)
	}
	respond(w, input, err)
}

func (a API) build(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Tag    string `json:"tag"`
		Deploy bool   `json:"deploy"`
	}
	if e := decode(w, r, &input, 1<<16); e != nil {
		rejected(w, e)
		return
	}
	build, err := a.m.queue(input.Tag, input.Deploy, who(r), "manual")
	respond(w, build, err)
}

func (a API) buildInfo(w http.ResponseWriter, r *http.Request) {
	b, ok := a.m.s.get().Builds[r.PathValue("id")]
	if !ok {
		rejected(w, errors.New("build not found"))
		return
	}
	send(w, 200, b)
}

func (a API) buildLogs(w http.ResponseWriter, r *http.Request) {
	b, ok := a.m.s.get().Builds[r.PathValue("id")]
	if !ok || b.RunID == 0 {
		rejected(w, errors.New("build run is unavailable"))
		return
	}
	p := fmt.Sprintf("/repos/%s/actions/runs/%d/logs", a.m.c.BuildRepo, b.RunID)
	data, err := a.m.git.call(r.Context(), "GET", p, nil, "", 12<<20)
	if err != nil {
		var unavailable githubError
		if b.Status == "running" && errors.As(err, &unavailable) && unavailable.Status == http.StatusNotFound {
			lines := []string{}
			for _, stage := range b.Stages {
				lines = append(lines, stage.Name+" · "+stage.Status+" "+stage.Conclusion)
			}
			send(w, 200, map[string]string{"logs": strings.Join(lines, "\n"), "url": b.URL})
			return
		}
		rejected(w, err)
		return
	}
	entries, err := unzip(data, 20<<20)
	if err != nil {
		rejected(w, err)
		return
	}
	var result tailBuffer
	for _, name := range keys(entries) {
		_, _ = result.Write([]byte("\n" + name + "\n"))
		_, _ = result.Write(entries[name])
	}
	send(w, 200, map[string]string{"logs": a.scrub(string(result)), "url": b.URL})
}

func (a API) deployment(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Build    string `json:"build_id"`
		DeployAt string `json:"deploy_at"`
	}
	if e := decode(w, r, &input, 1<<16); e != nil {
		rejected(w, e)
		return
	}
	var when time.Time
	if input.DeployAt != "" {
		parsed, e := time.Parse(time.RFC3339, input.DeployAt)
		if e != nil {
			rejected(w, e)
			return
		}
		when = parsed
	}
	d, e := a.m.requestDeployment(input.Build, who(r), when)
	respond(w, d, e)
}

func (a API) cancelDeployment(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := a.m.s.update(func(st *State) error {
		for i, item := range st.Deployments {
			if item.ID != id {
				continue
			}
			if item.Status != "queued" {
				return errors.New("only a queued deployment can be cancelled")
			}
			now := time.Now().UTC()
			item.Status, item.Finished = "cancelled", &now
			st.Deployments[i] = item
			st.log(who(r), "deployment.cancel", id)
			return nil
		}
		return errors.New("deployment not found")
	})
	respond(w, map[string]bool{"cancelled": true}, err)
}

func (a API) rollback(w http.ResponseWriter, r *http.Request) {
	st := a.m.s.get()
	for i := len(st.Deployments) - 1; i >= 0; i-- {
		d := st.Deployments[i]
		if d.Status != "succeeded" || d.Image != st.ActiveImage {
			continue
		}
		id := d.PreviousBuild
		if id == "" {
			id = "baseline"
		}
		result, e := a.m.requestDeployment(id, who(r), time.Time{})
		respond(w, result, e)
		return
	}
	rejected(w, errors.New("no previous deployment is recorded"))
}

func (a API) adopt(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Tag     string `json:"tag"`
		Inspect bool   `json:"inspect_only"`
	}
	if e := decode(w, r, &input, 1<<16); e != nil {
		rejected(w, e)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	adoption, e := a.m.adopt(ctx, input.Tag, who(r), input.Inspect)
	respond(w, adoption, e)
}

func (a API) recovery(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Image string `json:"image"`
	}
	if e := decode(w, r, &input, 1<<16); e != nil {
		rejected(w, e)
		return
	}
	m := a.m
	m.ops.Lock()
	defer m.ops.Unlock()
	st := m.s.get()
	if st.Hold == "" || len(st.Deployments) == 0 {
		rejected(w, errors.New("no interrupted deployment"))
		return
	}
	d := st.Deployments[len(st.Deployments)-1]
	if input.Image != d.Image && input.Image != d.PreviousImage {
		rejected(w, errors.New("confirm the exact recovered image reference"))
		return
	}
	expectedConfig, err := os.ReadFile(m.c.Override)
	if err != nil || !bytes.Equal(expectedConfig, overrideData(m.c.App, input.Image, filepath.Join(m.c.State, "runtime"))) {
		rejected(w, errors.New("override does not match the selected recovered image"))
		return
	}
	c := m.compose
	running, err := c.container(r.Context(), true, m.c.App)
	expected, e := commandOutput(c.docker(r.Context(), "image", "inspect", "--format", "{{.Id}}", input.Image), "identify recovered image")
	if err != nil || e != nil || running.Image != expected || running.Status != "running" || c.health(r.Context(), 5) != nil {
		rejected(w, errors.New("recovered application image is not running and healthy"))
		return
	}
	err = m.s.update(func(s *State) error {
		now := time.Now().UTC()
		d.Finished = &now
		if input.Image == d.Image {
			d.Status = "succeeded"
			s.ActiveBuild, s.ActiveImage = d.BuildID, d.Image
			s.Pending = d.BuildID == "" || !sameDesired(*s, s.Builds[d.BuildID].Lock)
		} else {
			d.Status = "rolled_back"
		}
		s.Deployments[len(s.Deployments)-1] = d
		s.Hold = ""
		s.log(who(r), "recovery.acknowledge", input.Image)
		return nil
	})
	respond(w, d, err)
}

func (a API) backups(w http.ResponseWriter, r *http.Request) {
	st := a.m.s.get()
	var list []Deployment
	for _, d := range st.Deployments {
		if d.Backup == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(a.m.c.State, "backups", d.Backup, "database.dump")); err == nil && d.BackupValidated {
			list = append(list, d)
		}
	}
	send(w, 200, list)
}

func (a API) backupDownload(w http.ResponseWriter, r *http.Request) {
	if who(r) != "administrator" {
		send(w, 403, map[string]string{"error": "database backup download requires the root administrator token"})
		return
	}
	id := r.PathValue("id")
	st := a.m.s.get()
	for _, d := range st.Deployments {
		if d.Backup != id || !d.BackupValidated {
			continue
		}
		_ = a.m.s.update(func(s *State) error { s.log(who(r), "backup.download", id); return nil })
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", id+".dump"))
		http.ServeFile(w, r, filepath.Join(a.m.c.State, "backups", id, "database.dump"))
		return
	}
	rejected(w, errors.New("completed backup not found"))
}

func (a API) newToken(w http.ResponseWriter, r *http.Request) {
	if who(r) != "administrator" {
		send(w, 403, map[string]string{"error": "only the root administrator manages tokens"})
		return
	}
	var input struct {
		Name string `json:"name"`
	}
	if err := decode(w, r, &input, 1<<16); err != nil {
		rejected(w, err)
		return
	}
	if !identifier.MatchString(input.Name) || input.Name == "administrator" || input.Name == "system" {
		rejected(w, errors.New("invalid or reserved token name"))
		return
	}
	value, err := randomID(32)
	if err != nil {
		rejected(w, err)
		return
	}
	id := hash([]byte(value))
	err = a.m.s.update(func(st *State) error {
		for _, t := range st.Tokens {
			if t.Name == input.Name {
				return errors.New("token name is already in use")
			}
		}
		st.Tokens[id] = Token{Name: input.Name, Created: time.Now().UTC()}
		st.log(who(r), "token.create", input.Name)
		return nil
	})
	respond(w, map[string]string{"id": id, "token": value}, err)
}

func (a API) deleteToken(w http.ResponseWriter, r *http.Request) {
	if who(r) != "administrator" {
		send(w, 403, map[string]string{"error": "only the root administrator manages tokens"})
		return
	}
	id := r.PathValue("id")
	e := a.m.s.update(func(st *State) error {
		t, ok := st.Tokens[id]
		if !ok {
			return errors.New("token does not exist")
		}
		delete(st.Tokens, id)
		st.log(who(r), "token.revoke", t.Name)
		return nil
	})
	respond(w, map[string]bool{"revoked": true}, e)
}
