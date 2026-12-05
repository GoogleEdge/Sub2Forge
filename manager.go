package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
)

type Manager struct {
	c          Config
	s          *Store
	git        GitHub
	compose    Compose
	ops        sync.Mutex
	configMu   sync.Mutex
	wake       chan struct{}
	manualPoll chan struct{}
}

func newManager(c Config, s *Store) *Manager {
	client := &http.Client{Timeout: 75 * time.Second, CheckRedirect: func(req *http.Request, previous []*http.Request) error {
		if len(previous) > 4 || req.URL.Scheme != "https" {
			return errors.New("unexpected GitHub redirect")
		}
		if req.URL.Host != "api.github.com" {
			req.Header.Del("Authorization")
		}
		return nil
	}}
	return &Manager{c: c, s: s, git: GitHub{c, client}, compose: Compose{c}, wake: make(chan struct{}, 1), manualPoll: make(chan struct{}, 1)}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (m *Manager) restoreAfterRestart() error {
	return m.s.update(func(st *State) error {
		for id, b := range st.Builds {
			if b.Status == "dispatching" {
				b.Status = "failed"
				b.Error = "manager restarted during dispatch; check Actions history before retrying"
				st.Builds[id] = b
			}
		}
		for i, d := range st.Deployments {
			switch d.Status {
			case "changing":
				d.Status = "recovery_required"
				d.Error = "manager restarted after recording deployment intent; inspect running image, override and backup"
				st.Hold = d.Error
			case "preparing":
				d.Status = "failed"
				d.Error = "manager restarted before application replacement"
			}
			st.Deployments[i] = d
		}
		return nil
	})
}

func (m *Manager) notify(message string) {
	if m.c.Webhook == "" {
		return
	}
	go func() {
		data, _ := json.Marshal(map[string]string{"text": message})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", m.c.Webhook, bytes.NewReader(data))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
}

func (m *Manager) queue(tag string, auto bool, actor, origin string) (Build, error) {
	if m.c.BuildRepo == "" || m.c.GitHubToken == "" {
		return Build{}, errors.New("GitHub build integration is not configured")
	}
	if tag != "" && !stableTag.MatchString(tag) {
		return Build{}, errors.New("expected a stable release tag")
	}
	nonce, err := randomID(32)
	if err != nil {
		return Build{}, err
	}
	b := Build{Lock: BuildLock{ID: nonce, Upstream: m.c.Upstream, Release: Release{Tag: tag}, Platform: "linux/amd64", SandboxImage: m.c.SandboxImage,
		BuildArgs: map[string]string{"GOPROXY": "https://proxy.golang.org,direct", "GOSUMDB": "sum.golang.org", "NPM_CONFIG_REGISTRY": "https://registry.npmjs.org"}}, Status: "queued", Created: time.Now().UTC(), Auto: auto, Origin: origin}
	err = m.s.update(func(st *State) error {
		for _, entry := range st.Builds {
			if entry.Status == "queued" || entry.Status == "dispatching" || entry.Status == "running" {
				return errors.New("a build is already active")
			}
		}
		for _, id := range keys(st.Plugins) {
			if p := st.Plugins[id]; p.Enabled {
				b.Lock.Plugins = append(b.Lock.Plugins, p)
			}
		}
		st.Builds[b.Lock.ID] = b
		st.log(actor, "build.queue", b.Lock.ID)
		return nil
	})
	if err == nil {
		signal(m.wake)
	}
	return b, err
}

func (m *Manager) setBuild(b Build) error {
	return m.s.update(func(st *State) error {
		st.Builds[b.Lock.ID] = b
		if b.Status == "failed" || b.Status == "blocked" || b.Status == "succeeded" {
			st.log("system", "build."+b.Status, b.Lock.ID)
		}
		return nil
	})
}

func (m *Manager) failBuild(b Build, status string, err error) {
	b.Status, b.Error = status, err.Error()
	if e := m.setBuild(b); e == nil {
		m.notify("Sub2API build " + status + ": " + err.Error())
	}
}

func (m *Manager) processBuild(ctx context.Context, b Build) {
	switch b.Status {
	case "queued":
		release, err := m.git.release(ctx, b.Lock.Release.Tag)
		if err != nil {
			m.failBuild(b, "failed", err)
			return
		}
		b.Lock.Release = release
		denied := map[string]string{}
		if _, err = resolve(b.Lock, denied); err != nil {
			b.Report = &Report{ID: b.Lock.ID, Excluded: denied, Error: err.Error()}
			m.failBuild(b, "blocked", err)
			return
		}
		payload, err := bundle(b.Lock, m.s.readPackage)
		if err != nil {
			m.failBuild(b, "failed", err)
			return
		}
		b.Status = "dispatching"
		if err = m.setBuild(b); err != nil {
			return
		}
		b.InputCommit, err = m.git.upload(ctx, b.Lock.ID, payload)
		if err != nil {
			m.failBuild(b, "failed", err)
			return
		}
		if err = m.setBuild(b); err != nil {
			return
		}
		b.RunID, err = m.git.dispatch(ctx, b.Lock.ID, b.InputCommit, b.Lock.Release)
		if err != nil {
			m.failBuild(b, "failed", err)
			return
		}
		b.Status = "running"
		_ = m.setBuild(b)
	case "running":
		if time.Since(b.Created) > 3*time.Hour {
			m.failBuild(b, "failed", errors.New("workflow exceeded the three-hour monitoring window"))
			return
		}
		run, err := m.git.run(ctx, b.RunID)
		if err != nil {
			return
		}
		urlChanged := b.URL != run.URL
		b.URL = run.URL
		jobs, jobsErr := m.git.jobs(ctx, b.RunID)
		stagesChanged := jobsErr == nil && !slices.Equal(b.Stages, jobs)
		if stagesChanged {
			b.Stages = jobs
		}
		if stagesChanged || urlChanged {
			_ = m.setBuild(b)
		}
		if run.Status != "completed" {
			return
		}
		if run.HeadSHA != b.InputCommit {
			m.failBuild(b, "failed", errors.New("workflow source does not match the recorded build input commit"))
			return
		}
		if run.Conclusion != "success" {
			report, e := m.git.report(ctx, b.RunID, "diagnostics")
			if e == nil && report.ID == b.Lock.ID {
				b.Report = &report
			}
			why := "workflow concluded " + run.Conclusion
			status := "failed"
			if b.Report != nil && b.Report.Error != "" {
				why = b.Report.Error
				if strings.HasPrefix(why, "strict plugin ") || strings.HasPrefix(why, "source modification conflict:") {
					status = "blocked"
				}
			}
			m.failBuild(b, status, errors.New(why))
			return
		}
		report, err := m.git.report(ctx, b.RunID, "build-result")
		if err != nil {
			m.failBuild(b, "failed", err)
			return
		}
		if report.ID != b.Lock.ID || !digest.MatchString(report.MigrationSHA) || report.WorkflowCommit != b.InputCommit || !strings.HasPrefix(report.Image, m.c.Image+"@sha256:") || !imageDigest.MatchString(report.Image) || report.Error != "" {
			m.failBuild(b, "failed", errors.New("workflow result does not match the locked build"))
			return
		}
		b.Status, b.Report = "succeeded", &report
		if m.setBuild(b) != nil {
			return
		}
		if len(report.Excluded) > 0 {
			m.notify("Sub2API build " + b.Lock.ID + " excluded: " + strings.Join(keys(report.Excluded), ", "))
		}
		if b.Auto && m.c.AutoDeploy && m.autoDeploymentStillDesired(b) {
			if _, err := m.requestDeployment(b.Lock.ID, "system", time.Time{}); err != nil {
				m.notify("Sub2API automatic deployment was blocked: " + err.Error())
				_ = m.s.update(func(st *State) error { st.LastError = err.Error(); return nil })
			}
		}
	}
}

func (m *Manager) autoDeploymentStillDesired(b Build) bool {
	st := m.s.get()
	if !sameDesired(st, b.Lock) {
		return false
	}
	switch b.Origin {
	case "upstream":
		return st.Settings.UpdateMode == "automatic" && st.Official != nil && st.Official.Commit == b.Lock.Release.Commit
	case "plugins":
		activeTag := st.Adoption.Tag
		if active, ok := st.Builds[st.ActiveBuild]; ok {
			activeTag = active.Lock.Release.Tag
		}
		return st.Settings.Strategy != "batch" && b.Lock.Release.Tag == activeTag
	default:
		return true
	}
}

func (m *Manager) checkRelease(ctx context.Context) {
	release, err := m.git.release(ctx, "")
	if err != nil {
		_ = m.s.update(func(st *State) error { st.LastError = err.Error(); return nil })
		return
	}
	_ = m.s.update(func(st *State) error {
		st.Official = &release
		return nil
	})
	st := m.s.get()
	if st.Settings.UpdateMode == "manual" || st.Adoption == nil || st.Hold != "" {
		return
	}
	current := st.Adoption.Tag
	if b, ok := st.Builds[st.ActiveBuild]; ok {
		current = b.Lock.Release.Tag
	}
	old, e := semver.StrictNewVersion(strings.TrimPrefix(current, "v"))
	next, n := semver.StrictNewVersion(strings.TrimPrefix(release.Tag, "v"))
	if e != nil || n != nil || !next.GreaterThan(old) {
		return
	}
	for _, b := range st.Builds {
		if b.Lock.Release.Tag == release.Tag && b.Origin == "upstream" && sameDesired(st, b.Lock) {
			return
		}
	}
	_, _ = m.queue(release.Tag, st.Settings.UpdateMode == "automatic", "system", "upstream")
}

func sameDesired(st State, lock BuildLock) bool {
	enabled := 0
	for _, p := range st.Plugins {
		if p.Enabled {
			enabled++
		}
	}
	if len(lock.Plugins) != enabled {
		return false
	}
	for _, p := range lock.Plugins {
		candidate, ok := st.Plugins[p.ID]
		if !ok || !candidate.Enabled || candidate.SHA256 != p.SHA256 || candidate.Policy != p.Policy {
			return false
		}
		if (candidate.PriorityOverride == nil) != (p.PriorityOverride == nil) {
			return false
		}
		if p.PriorityOverride != nil && *candidate.PriorityOverride != *p.PriorityOverride {
			return false
		}
	}
	return true
}

func (m *Manager) pending() {
	st := m.s.get()
	if !st.Pending || st.Adoption == nil || st.Hold != "" || st.Settings.Strategy == "batch" {
		return
	}
	tag := st.Adoption.Tag
	if b, ok := st.Builds[st.ActiveBuild]; ok {
		tag = b.Lock.Release.Tag
	}
	for _, b := range st.Builds {
		if b.Lock.Release.Tag == tag && b.Origin == "plugins" && sameDesired(st, b.Lock) && b.Created.After(lastDeployment(st)) {
			return
		}
	}
	if st.Settings.Strategy == "scheduled" {
		loc, e := time.LoadLocation(st.Settings.Timezone)
		if e != nil {
			return
		}
		now := time.Now().In(loc)
		target, e := time.ParseInLocation("2006-01-02 15:04", now.Format("2006-01-02")+" "+st.Settings.Schedule, loc)
		if e != nil || now.Before(target) || now.Sub(target) > time.Hour {
			return
		}
	}
	_, _ = m.queue(tag, true, "system", "plugins")
}

func lastDeployment(st State) time.Time {
	for i := len(st.Deployments) - 1; i >= 0; i-- {
		d := st.Deployments[i]
		if d.Status == "succeeded" && d.Finished != nil {
			return *d.Finished
		}
	}
	return time.Time{}
}

func (m *Manager) loop(ctx context.Context) {
	ticks := time.NewTicker(12 * time.Second)
	defer ticks.Stop()
	releases := time.NewTicker(m.c.Poll)
	defer releases.Stop()
	signal(m.manualPoll)
	for {
		select {
		case <-ctx.Done():
			return
		case <-releases.C:
			m.checkRelease(ctx)
		case <-m.manualPoll:
			m.checkRelease(ctx)
		case <-ticks.C:
		case <-m.wake:
		}
		st := m.s.get()
		for _, id := range keys(st.Builds) {
			b := st.Builds[id]
			if b.Status == "running" || b.Status == "queued" {
				m.processBuild(ctx, b)
			}
		}
		for _, d := range st.Deployments {
			if d.Status == "queued" && (d.DeployAt == nil || !time.Now().Before(*d.DeployAt)) {
				m.deploy(ctx, d)
			}
		}
		m.pending()
	}
}

func (m *Manager) adopt(ctx context.Context, tag, actor string, preview bool) (Adoption, error) {
	m.ops.Lock()
	defer m.ops.Unlock()
	if m.s.get().Adoption != nil {
		return Adoption{}, errors.New("installation is already managed")
	}
	if !stableTag.MatchString(tag) {
		return Adoption{}, errors.New("provide the official release tag currently deployed")
	}
	a, err := m.compose.inspect(ctx)
	if err != nil {
		return a, err
	}
	a.Tag = tag
	a.KnownBaseline = a.ContainerRef == m.c.OfficialImage+":"+strings.TrimPrefix(tag, "v") || a.ContainerRef == m.c.OfficialImage+":"+tag
	if preview {
		return a, nil
	}
	if !m.c.AutoDeploy {
		return a, errors.New("enable OPS_ALLOW_DEPLOY before adopting a target")
	}
	a.Image, err = m.compose.preserve(ctx, a.ContainerImage)
	if err != nil {
		return a, err
	}
	a.AdoptedAt = time.Now().UTC()
	err = m.s.update(func(st *State) error {
		st.Adoption = &a
		st.ActiveImage = a.Image
		st.log(actor, "installation.adopt", m.c.Project)
		return nil
	})
	return a, err
}

func (m *Manager) requestDeployment(id, actor string, when time.Time) (Deployment, error) {
	if !m.c.AutoDeploy {
		return Deployment{}, errors.New("deployment is disabled in the manager configuration")
	}
	nonce, err := randomID(12)
	if err != nil {
		return Deployment{}, err
	}
	d := Deployment{ID: nonce, BuildID: id, Status: "queued", Started: time.Now().UTC()}
	if !when.IsZero() {
		scheduled := when.UTC()
		d.DeployAt = &scheduled
	}
	err = m.s.update(func(st *State) error {
		if st.Adoption == nil || st.Hold != "" {
			return errors.New("adoption is required and recovery must be clear")
		}
		for _, item := range st.Deployments {
			if item.Status == "queued" || item.Status == "preparing" || item.Status == "changing" {
				return errors.New("another deployment is active")
			}
		}
		if id != "baseline" {
			b := st.Builds[id]
			if b.Status != "succeeded" || b.Report == nil {
				return errors.New("select a successful build")
			}
			d.Image = b.Report.Image
		} else {
			d.Image = st.Adoption.Image
			d.BuildID = ""
		}
		if d.Image == st.ActiveImage {
			return errors.New("requested image is already deployed")
		}
		d.PreviousBuild, d.PreviousImage = st.ActiveBuild, st.ActiveImage
		st.Deployments = append(st.Deployments, d)
		st.log(actor, "deployment.queue", nonce)
		return nil
	})
	if err == nil {
		signal(m.wake)
	}
	return d, err
}

func (m *Manager) setDeployment(d Deployment, hold bool) error {
	return m.s.update(func(st *State) error {
		for i := range st.Deployments {
			if st.Deployments[i].ID == d.ID {
				st.Deployments[i] = d
				break
			}
		}
		if d.Finished != nil {
			st.log("system", "deployment."+d.Status, d.ID)
			if d.Status == "succeeded" {
				st.ActiveBuild, st.ActiveImage = d.BuildID, d.Image
				st.LastError = ""
				st.Pending = d.BuildID == "" || !sameDesired(*st, st.Builds[d.BuildID].Lock)
			}
		}
		if hold {
			st.Hold = d.Error
		}
		return nil
	})
}

func (m *Manager) deploy(parent context.Context, d Deployment) {
	m.ops.Lock()
	defer m.ops.Unlock()
	ctx, cancel := context.WithTimeout(parent, 20*time.Minute)
	defer cancel()
	done := func(status string, err error, hold bool) {
		now := time.Now().UTC()
		d.Status, d.Finished = status, &now
		if err != nil {
			d.Error = err.Error()
			m.notify("Sub2API deployment " + status + ": " + err.Error())
		}
		_ = m.setDeployment(d, hold)
	}
	st := m.s.get()
	if st.Adoption == nil || st.Hold != "" || st.ActiveImage != d.PreviousImage {
		done("failed", errors.New("deployment target changed while queued"), false)
		return
	}
	d.Status = "preparing"
	if m.s.update(func(st *State) error {
		for i, item := range st.Deployments {
			if item.ID == d.ID && item.Status == "queued" {
				st.Deployments[i] = d
				return nil
			}
		}
		return errors.New("deployment is no longer queued")
	}) != nil {
		return
	}
	base, err := m.compose.configHash(ctx)
	if err != nil || base != st.Adoption.ConfigSHA {
		done("failed", errors.New("base Compose configuration drifted after adoption"), false)
		return
	}
	c := m.compose
	override := false
	var previousOverride []byte
	if info, e := os.Lstat(m.c.Override); e == nil {
		if !info.Mode().IsRegular() {
			done("failed", errors.New("invalid Compose override file"), false)
			return
		}
		previousOverride, err = os.ReadFile(m.c.Override)
		if err != nil {
			done("failed", err, false)
			return
		}
		if !bytes.Equal(previousOverride, overrideData(m.c.App, st.ActiveImage, filepath.Join(m.c.State, "runtime"))) {
			done("failed", errors.New("management override differs from recorded active image"), false)
			return
		}
		override = true
	} else if !errors.Is(e, os.ErrNotExist) || st.ActiveBuild != "" {
		done("failed", errors.New("recorded management override is missing or unreadable"), false)
		return
	}
	actual, err := c.container(ctx, override, m.c.App)
	previousID, lookup := commandOutput(c.docker(ctx, "image", "inspect", "--format", "{{.Id}}", st.ActiveImage), "resolve current image ID")
	if err != nil || lookup != nil || actual.Image != previousID {
		done("failed", errors.New("running application image differs from recorded deployment"), false)
		return
	}
	if d.BuildID != "" {
		if _, err = commandOutput(c.docker(ctx, "pull", d.Image), "pull immutable application image"); err != nil {
			done("failed", err, false)
			return
		}
	}
	expected, err := commandOutput(c.docker(ctx, "image", "inspect", "--format", "{{.Id}}", d.Image), "resolve target image ID")
	if err != nil {
		done("failed", err, false)
		return
	}
	if d.BuildID != "" {
		labelFormat := `{{index .Config.Labels "io.sub2api-ops.build"}} {{index .Config.Labels "org.opencontainers.image.revision"}}`
		labels, err := commandOutput(c.docker(ctx, "image", "inspect", "--format", labelFormat, d.Image), "verify target image provenance")
		if err != nil || labels != d.BuildID+" "+st.Builds[d.BuildID].Lock.Release.Commit {
			done("failed", errors.New("image labels do not match the locked build and upstream commit"), false)
			return
		}
	}
	d.Backup = d.ID
	d.Schema, err = c.backup(ctx, override, filepath.Join(m.c.State, "backups", d.Backup))
	if err != nil {
		done("failed", err, false)
		return
	}
	d.BackupValidated = true
	// Historical rollbacks require a saved schema snapshot that still matches production.
	historical := d.BuildID == "" || isHistorical(st, d.BuildID)
	if historical && !compatibleHistory(st, d.BuildID, d.Schema) {
		done("failed", errors.New("current PostgreSQL schema or migration ledger differs from the historical deployment"), false)
		return
	}
	d.Status = "changing"
	if m.setDeployment(d, false) != nil {
		return
	}
	if err = writeAtomic(m.c.Override, overrideData(m.c.App, d.Image, filepath.Join(m.c.State, "runtime")), 0600); err != nil {
		done("recovery_required", err, true)
		return
	}
	err = c.recreate(ctx)
	if err == nil {
		err = c.health(ctx, 25)
	}
	if err == nil {
		running, e := c.container(ctx, true, m.c.App)
		if e != nil || running.Image != expected || running.Status != "running" {
			err = errors.New("application health could not be attributed to the target image")
		}
	}
	if err == nil {
		done("succeeded", nil, false)
		pruneBackups(filepath.Join(m.c.State, "backups"), m.c.RetainBackups, d.Backup)
		return
	}
	recovery, stop := context.WithTimeout(context.Background(), 5*time.Minute)
	defer stop()
	// Stop the failed target before checking for schema changes or starting the previous image.
	if _, stopErr := commandOutput(c.cmd(recovery, true, "stop", m.c.App), "stop failed target"); stopErr != nil {
		done("recovery_required", errors.New("failed target could not be stopped"), true)
		return
	}
	post, e := c.schema(recovery, true)
	newBuild := st.Builds[d.BuildID]
	oldBuild := st.Builds[d.PreviousBuild]
	approved := newBuild.Report != nil && oldBuild.Report != nil && newBuild.Report.RollbackSafe && oldBuild.Report.RollbackSafe && newBuild.Report.MigrationSHA == oldBuild.Report.MigrationSHA
	if oldBuild.Report == nil && st.Adoption.KnownBaseline && newBuild.Report != nil && newBuild.Report.RollbackSafe && strings.TrimPrefix(newBuild.Lock.Release.Tag, "v") == strings.TrimPrefix(st.Adoption.Tag, "v") {
		approved = newBuild.Report.MigrationSHA == newBuild.Report.BaseMigrationSHA
	}
	if e != nil || d.Schema == "" || post != d.Schema || !approved {
		done("recovery_required", fmt.Errorf("%w; automatic image rollback requires matching schema, migration inputs and plugin declarations", err), true)
		return
	}
	if e = writeAtomic(m.c.Override, overrideData(m.c.App, d.PreviousImage, filepath.Join(m.c.State, "runtime")), 0600); e == nil {
		e = c.recreate(recovery)
	}
	if e == nil {
		e = c.health(recovery, 25)
	}
	if e != nil {
		done("recovery_required", fmt.Errorf("rollback failed: %w", e), true)
		return
	}
	done("rolled_back", err, false)
}

func isHistorical(st State, id string) bool {
	for _, d := range st.Deployments {
		if d.BuildID == id && d.Status == "succeeded" {
			return true
		}
	}
	return false
}

func compatibleHistory(st State, id, schema string) bool {
	if schema == "" {
		return false
	}
	// A successful deployment's backup describes the image that preceded it.
	for i := len(st.Deployments) - 1; i >= 0; i-- {
		d := st.Deployments[i]
		if d.PreviousBuild == id && d.Status == "succeeded" {
			return d.Schema == schema
		}
	}
	return false
}

func listBuilds(st State) []Build {
	out := make([]Build, 0, len(st.Builds))
	for _, b := range st.Builds {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}
