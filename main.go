package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	osSignal "os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed all:web/dist
var webFiles embed.FS

//go:embed PLUGINS.md
var pluginDocs []byte

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		args = []string{"serve"}
	}
	switch args[0] {
	case "serve":
		return serve()
	case "verify-input":
		if len(args) != 5 {
			return errors.New("usage: subops verify-input BUNDLE BUILD_ID UPSTREAM REVISION")
		}
		if !digest.MatchString(args[2]) || !repository.MatchString(args[3]) || !sha.MatchString(args[4]) {
			return errors.New("invalid workflow dispatch inputs")
		}
		data, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		archive, err := unzip(data, maxBundle+1<<20)
		if err != nil {
			return err
		}
		var lock BuildLock
		if err = json.Unmarshal(archive["lock.json"], &lock); err != nil {
			return err
		}
		if lock.ID != args[2] || lock.Upstream != args[3] || lock.Release.Commit != args[4] || lock.Platform != "linux/amd64" {
			return errors.New("workflow dispatch does not match build lock")
		}
		return nil
	case "apply":
		if len(args) != 5 {
			return errors.New("usage: subops apply BUNDLE CLEAN_CHECKOUT OUTPUT_DIRECTORY REPORT")
		}
		_, err := applyBundle(context.Background(), args[1], args[2], args[3], args[4])
		return err
	case "api":
		return cli(args[1:])
	case "upload":
		if len(args) != 2 {
			return errors.New("usage: subops upload PLUGIN.zip")
		}
		data, err := os.Open(args[1])
		if err != nil {
			return err
		}
		defer data.Close()
		return callCLI("POST", "/api/plugins", data, "application/zip")
	case "help", "--help", "-h":
		fmt.Println("subops serve | upload PLUGIN.zip | api METHOD /api/PATH [JSON]")
		return nil
	default:
		return errors.New("unknown command; see subops help")
	}
}

func serve() error {
	c, err := config()
	if err != nil {
		return err
	}
	c.State, err = filepath.Abs(c.State)
	if err != nil {
		return err
	}
	store, err := openStore(c.State)
	if err != nil {
		return err
	}
	defer store.lock.Close()
	m := newManager(c, store)
	if err = m.restoreAfterRestart(); err != nil {
		return err
	}
	runtime := filepath.Join(c.State, "runtime")
	if err = os.Chmod(runtime, 0750); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err = os.Chown(runtime, 0, 1000); err != nil {
			return err
		}
	}
	for id, values := range store.get().PluginConfig {
		if !identifier.MatchString(id) {
			return errors.New("invalid persisted plugin configuration ID")
		}
		if err = m.syncConfig(id, values); err != nil {
			return err
		}
	}
	static, err := fs.Sub(webFiles, "web/dist")
	if err != nil {
		return err
	}
	ctx, cancel := osSignal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	api := API{m}
	server := http.Server{
		Addr: c.Listen, Handler: api.routes(http.FileServerFS(static)),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 0, IdleTimeout: 40 * time.Second,
		MaxHeaderBytes: 32 << 10,
	}
	finished := make(chan struct{})
	go func() { defer close(finished); m.loop(ctx) }()
	go func() {
		<-ctx.Done()
		shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_ = server.Shutdown(shutdown)
	}()
	fmt.Fprintln(os.Stderr, "Sub2API Ops listening on", c.Listen)
	err = server.ListenAndServe()
	cancel()
	<-finished
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func cli(args []string) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New("usage: subops api METHOD /api/PATH [JSON]")
	}
	var reader io.Reader
	if len(args) == 3 {
		reader = strings.NewReader(args[2])
	}
	return callCLI(args[0], args[1], reader, "application/json")
}

func callCLI(method, route string, body io.Reader, contentType string) error {
	if !strings.HasPrefix(route, "/api/") {
		return errors.New("CLI route must start with /api/")
	}
	token, err := credential("OPS_ADMIN_TOKEN")
	if err != nil || token == "" {
		return errors.New("configure OPS_ADMIN_TOKEN or OPS_ADMIN_TOKEN_FILE")
	}
	base, err := url.Parse(env("OPS_API_URL", "http://127.0.0.1:8787"))
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "https" && base.Scheme != "http") {
		return errors.New("invalid OPS_API_URL")
	}
	client := http.Client{Timeout: 80 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(method, strings.TrimRight(base.String(), "/")+route, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if _, err = io.Copy(os.Stdout, res.Body); err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		return fmt.Errorf("manager returned HTTP %d", res.StatusCode)
	}
	return nil
}
