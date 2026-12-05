package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
)

var repository = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var stableTag = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
var imageDigest = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)

type GitHub struct {
	Config Config
	Client *http.Client
}

type githubError struct {
	Status int
	Path   string
}

func (e githubError) Error() string {
	return fmt.Sprintf("GitHub %s returned HTTP %d", e.Path, e.Status)
}

func (g GitHub) call(ctx context.Context, method, p string, body any, accept string, limit int64) ([]byte, error) {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com"+p, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if g.Config.GitHubToken != "" {
		req.Header.Set("Authorization", "Bearer "+g.Config.GitHubToken)
	}
	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, githubError{resp.StatusCode, strings.Split(p, "?")[0]}
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errors.New("GitHub response exceeds size limit")
	}
	return data, err
}

func (g GitHub) get(ctx context.Context, p string, target any) error {
	b, e := g.call(ctx, "GET", p, nil, "", 4<<20)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, target)
}

func (g GitHub) release(ctx context.Context, tag string) (Release, error) {
	p := "/repos/" + g.Config.Upstream
	type ghRelease struct {
		Tag        string `json:"tag_name"`
		Published  string `json:"published_at"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	var entry ghRelease
	if tag != "" {
		if !stableTag.MatchString(tag) {
			return Release{}, errors.New("supply a stable release tag such as v0.2.25")
		}
		if err := g.get(ctx, p+"/releases/tags/"+url.PathEscape(tag), &entry); err != nil {
			return Release{}, err
		}
	} else {
		var releases []ghRelease
		if err := g.get(ctx, p+"/releases?per_page=100", &releases); err != nil {
			return Release{}, err
		}
		var highest *semver.Version
		for _, r := range releases {
			if r.Draft || r.Prerelease || !stableTag.MatchString(r.Tag) {
				continue
			}
			v, _ := semver.StrictNewVersion(strings.TrimPrefix(r.Tag, "v"))
			if highest == nil || v.GreaterThan(highest) {
				highest = v
				entry = r
			}
		}
	}
	if entry.Draft || entry.Prerelease || !stableTag.MatchString(entry.Tag) || entry.Published == "" {
		return Release{}, errors.New("official stable release not found")
	}
	// The commits API dereferences annotated tags to the actual source commit.
	var revision struct{ SHA string }
	if err := g.get(ctx, p+"/commits/"+url.PathEscape(entry.Tag), &revision); err != nil {
		return Release{}, err
	}
	if !sha.MatchString(revision.SHA) {
		return Release{}, errors.New("GitHub returned an invalid source revision")
	}
	return Release{Tag: entry.Tag, Commit: revision.SHA, Published: entry.Published}, nil
}

func bundle(lock BuildLock, read func(string) ([]byte, error)) ([]byte, error) {
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	add := func(name string, data []byte) error {
		f, err := writer.Create(name)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	}
	meta, _ := json.MarshalIndent(lock, "", "  ")
	if err := add("lock.json", meta); err != nil {
		return nil, err
	}
	total := len(meta)
	for _, p := range lock.Plugins {
		data, err := read(p.SHA256)
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > maxBundle {
			return nil, errors.New("selected plugin packages exceed the 24 MiB build limit")
		}
		if err = add("plugins/"+p.ID+".zip", data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	if buffer.Len() > maxBundle {
		return nil, errors.New("build bundle too large")
	}
	return buffer.Bytes(), nil
}

func (g GitHub) upload(ctx context.Context, id string, bundle []byte) (string, error) {
	var repo struct{ Private bool }
	if err := g.get(ctx, "/repos/"+g.Config.BuildRepo, &repo); err != nil {
		return "", err
	}
	if !repo.Private {
		return "", errors.New("the build repository must be private before uploading plugin packages")
	}
	p := "/repos/" + g.Config.BuildRepo + "/contents/build-inputs/" + id + ".zip"
	body := map[string]string{"message": "Record build input " + id, "branch": g.Config.BuildRef, "content": base64.StdEncoding.EncodeToString(bundle)}
	data, err := g.call(ctx, "PUT", p, body, "", 1<<20)
	if err != nil {
		return "", err
	}
	var result struct{ Commit struct{ SHA string } }
	if err = json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if !sha.MatchString(result.Commit.SHA) {
		return "", errors.New("invalid build input commit")
	}
	return result.Commit.SHA, nil
}

func (g GitHub) dispatch(ctx context.Context, id, commit string, release Release) (int64, error) {
	body := map[string]any{"ref": g.Config.BuildRef, "inputs": map[string]string{"build_id": id, "input_commit": commit, "upstream": g.Config.Upstream, "revision": release.Commit}}
	data, e := g.call(ctx, "POST", "/repos/"+g.Config.BuildRepo+"/actions/workflows/build.yml/dispatches", body, "", 1<<20)
	if e != nil {
		return 0, e
	}
	var decoded struct {
		ID int64 `json:"workflow_run_id"`
	}
	if e = json.Unmarshal(data, &decoded); e != nil || decoded.ID < 1 {
		return 0, errors.New("workflow dispatch did not return a run ID")
	}
	return decoded.ID, nil
}

type WorkflowRun struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	URL        string `json:"html_url"`
	HeadSHA    string `json:"head_sha"`
}

func (g GitHub) run(ctx context.Context, id int64) (WorkflowRun, error) {
	var result WorkflowRun
	err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d", g.Config.BuildRepo, id), &result)
	return result, err
}

type WorkflowJob struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func (g GitHub) jobs(ctx context.Context, id int64) ([]WorkflowJob, error) {
	var result struct {
		Jobs []WorkflowJob `json:"jobs"`
	}
	err := g.get(ctx, fmt.Sprintf("/repos/%s/actions/runs/%d/jobs?per_page=20", g.Config.BuildRepo, id), &result)
	return result.Jobs, err
}

func (g GitHub) report(ctx context.Context, id int64, name string) (Report, error) {
	var listing struct {
		Artifacts []struct {
			ID      int64
			Name    string
			Expired bool
		}
	}
	p := fmt.Sprintf("/repos/%s/actions", g.Config.BuildRepo)
	if err := g.get(ctx, fmt.Sprintf("%s/runs/%d/artifacts?per_page=100", p, id), &listing); err != nil {
		return Report{}, err
	}
	for _, entry := range listing.Artifacts {
		if entry.Name != name || entry.Expired {
			continue
		}
		data, err := g.call(ctx, "GET", fmt.Sprintf("%s/artifacts/%d/zip", p, entry.ID), nil, "", 4<<20)
		if err != nil {
			return Report{}, err
		}
		entries, err := unzip(data, 4<<20)
		if err != nil {
			return Report{}, err
		}
		var report Report
		err = json.Unmarshal(entries["report.json"], &report)
		return report, err
	}
	return Report{}, errors.New("workflow report is unavailable")
}
