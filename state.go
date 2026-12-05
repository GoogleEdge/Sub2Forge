package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type Build struct {
	Stages      []WorkflowJob `json:"stages,omitempty"`
	Lock        BuildLock     `json:"lock"`
	Status      string        `json:"status"`
	InputCommit string        `json:"input_commit,omitempty"`
	RunID       int64         `json:"run_id,omitempty"`
	URL         string        `json:"url,omitempty"`
	Error       string        `json:"error,omitempty"`
	Report      *Report       `json:"report,omitempty"`
	Created     time.Time     `json:"created"`
	Auto        bool          `json:"auto"`
	Origin      string        `json:"origin"`
}

type Adoption struct {
	ContainerRef   string    `json:"container_ref"`
	KnownBaseline  bool      `json:"known_baseline"`
	Container      string    `json:"container"`
	ContainerImage string    `json:"container_image"`
	Image          string    `json:"image"`
	ConfigSHA      string    `json:"config_sha"`
	Tag            string    `json:"tag"`
	MigrationSHA   string    `json:"migration_sha,omitempty"`
	AdoptedAt      time.Time `json:"adopted_at"`
}

type Deployment struct {
	ID              string     `json:"id"`
	BuildID         string     `json:"build_id"`
	PreviousBuild   string     `json:"previous_build"`
	Status          string     `json:"status"`
	Image           string     `json:"image"`
	PreviousImage   string     `json:"previous_image"`
	Backup          string     `json:"backup,omitempty"`
	DeployAt        *time.Time `json:"deploy_at,omitempty"`
	BackupValidated bool       `json:"backup_validated,omitempty"`
	Schema          string     `json:"schema,omitempty"`
	Error           string     `json:"error,omitempty"`
	Started         time.Time  `json:"started"`
	Finished        *time.Time `json:"finished,omitempty"`
}

type Settings struct {
	UpdateMode string `json:"update_mode"`
	Strategy   string `json:"strategy"`
	Schedule   string `json:"schedule"`
	Timezone   string `json:"timezone"`
}

type Audit struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Target string    `json:"target"`
}

type Token struct {
	Name    string    `json:"name"`
	Hash    string    `json:"hash,omitempty"`
	Created time.Time `json:"created"`
}

type State struct {
	Plugins        map[string]Plugin         `json:"plugins"`
	PackageHistory map[string][]Plugin       `json:"package_history"`
	PluginConfig   map[string]map[string]any `json:"plugin_config,omitempty"`
	Builds         map[string]Build          `json:"builds"`
	Deployments    []Deployment              `json:"deployments"`
	Audit          []Audit                   `json:"audit"`
	Tokens         map[string]Token          `json:"tokens,omitempty"`
	Official       *Release                  `json:"official,omitempty"`
	Adoption       *Adoption                 `json:"adoption,omitempty"`
	ActiveImage    string                    `json:"active_image"`
	ActiveBuild    string                    `json:"active_build"`
	Pending        bool                      `json:"pending"`
	Hold           string                    `json:"hold,omitempty"`
	LastError      string                    `json:"last_error,omitempty"`
	Settings       Settings                  `json:"settings"`
}

type Store struct {
	dir   string
	lock  *os.File
	mu    sync.Mutex
	state State
}

func openStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	for _, p := range []string{"packages", "backups", "runtime"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0700); err != nil {
			return nil, err
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, "manager.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, errors.New("management state is in use")
	}
	s := &Store{dir: dir, lock: lock, state: State{
		Plugins: map[string]Plugin{}, PackageHistory: map[string][]Plugin{}, PluginConfig: map[string]map[string]any{},
		Builds: map[string]Build{}, Tokens: map[string]Token{},
		Settings: Settings{UpdateMode: "manual", Strategy: "batch", Timezone: "Asia/Taipei"},
	}}
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		err = json.Unmarshal(data, &s.state)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) token(sum string) (Token, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	value, ok := s.state.Tokens[sum]
	return value, ok
}

func (s *Store) get() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneState(s.state)
}

func cloneState(state State) State {
	var value State
	data, _ := json.Marshal(state)
	_ = json.Unmarshal(data, &value)
	if value.Tokens == nil {
		value.Tokens = map[string]Token{}
	}
	if value.PluginConfig == nil {
		value.PluginConfig = map[string]map[string]any{}
	}
	return value
}

func (s *Store) update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	if err := fn(&next); err != nil {
		return err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err = writeAtomic(filepath.Join(s.dir, "state.json"), data, 0600); err != nil {
		return err
	}
	s.state = next
	return nil
}

func (s *State) log(actor, action, target string) {
	s.Audit = append(s.Audit, Audit{time.Now().UTC(), actor, action, target})
	if len(s.Audit) > 2000 {
		s.Audit = s.Audit[len(s.Audit)-2000:]
	}
}

func (s *Store) readPackage(sum string) ([]byte, error) {
	if !digest.MatchString(sum) {
		return nil, errors.New("invalid package digest")
	}
	return os.ReadFile(filepath.Join(s.dir, "packages", sum+".zip"))
}

func (s *Store) install(data []byte, actor string) (Plugin, error) {
	manifest, _, err := parsePackage(data)
	if err != nil {
		return Plugin{}, err
	}
	p := Plugin{Manifest: manifest, SHA256: hash(data), Policy: "strict"}
	err = s.update(func(st *State) error {
		for _, previous := range st.PackageHistory[p.ID] {
			if previous.Version == p.Version && previous.SHA256 != p.SHA256 {
				return errors.New("plugin version already identifies a different package; publish a new version")
			}
		}
		if current, ok := st.Plugins[p.ID]; ok {
			p.Enabled = current.Enabled
			p.Policy = current.Policy
			p.PriorityOverride = current.PriorityOverride
			if current.SHA256 == p.SHA256 {
				return nil
			}
		}
		if err := writeAtomic(filepath.Join(s.dir, "packages", p.SHA256+".zip"), data, 0600); err != nil {
			return err
		}
		known := false
		for _, entry := range st.PackageHistory[p.ID] {
			known = known || entry.SHA256 == p.SHA256
		}
		if !known {
			st.PackageHistory[p.ID] = append(st.PackageHistory[p.ID], p)
		}
		st.Plugins[p.ID] = p
		st.Pending = true
		st.log(actor, "plugin.install", p.ID+"@"+p.Version)
		return nil
	})
	return p, err
}

func captureFile(src, dst string) error {
	file, err := os.Open(src)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return errors.New("configuration backup requires a regular file under 8 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, 8<<20+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 {
		return errors.New("configuration backup exceeds 8 MiB")
	}
	return writeAtomic(dst, data, 0600)
}
