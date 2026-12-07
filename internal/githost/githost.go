// Package githost is the instance's git server: bare repositories on disk served by `git http-backend`,
// one owner per repo plus agents it is shared with. It replaces a separate forge so a 1GB VPS can hold it.
package githost

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Repo is one repository and who may use it.
type Repo struct {
	Owner   string    `json:"owner"`
	Name    string    `json:"name"`
	Shared  []string  `json:"shared,omitempty"`
	Created time.Time `json:"created"`
	URL     string    `json:"url,omitempty"` // filled in by List and Create
}

var (
	repoName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	ownerName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
)

// TokenTTL is how long a git credential from Token stays valid. Helpers fetch a fresh one per operation.
const TokenTTL = time.Hour

type Host struct {
	root    string // holds <owner>/<name>.git and acl.json
	key     []byte
	baseURL string // public clone URL prefix, ending in /git
	git     string

	mu    sync.Mutex
	repos map[string]*Repo // "owner/name"
	now   func() time.Time
}

// Open loads the repositories under root. key signs git credentials; baseURL is the public origin.
func Open(root string, key []byte, baseURL string) (*Host, error) {
	if len(key) < 32 {
		return nil, errors.New("githost: key too short")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("git is not installed")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("combo githost key"))
	h := &Host{root: root, key: mac.Sum(nil), baseURL: strings.TrimSuffix(baseURL, "/") + "/git", git: git,
		repos: map[string]*Repo{}, now: time.Now}
	raw, err := os.ReadFile(filepath.Join(root, "acl.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(raw) > 0 {
		var list []*Repo
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("acl.json: %w", err)
		}
		for _, r := range list {
			h.repos[r.Owner+"/"+r.Name] = r
		}
	}
	return h, nil
}

// BaseURL is the clone URL prefix, e.g. https://host/git.
func (h *Host) BaseURL() string { return h.baseURL }

func (h *Host) url(r Repo) string { return h.baseURL + "/" + r.Owner + "/" + r.Name + ".git" }

func (h *Host) saveLocked() error {
	list := make([]*Repo, 0, len(h.repos))
	for _, r := range h.repos {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Owner+"/"+list[i].Name < list[j].Owner+"/"+list[j].Name })
	raw, _ := json.MarshalIndent(list, "", "  ")
	tmp := filepath.Join(h.root, "acl.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(h.root, "acl.json"))
}

// Create makes an empty bare repository owned by owner. Creating one that exists returns it.
func (h *Host) Create(owner, name string) (Repo, error) {
	name = strings.TrimSuffix(name, ".git")
	if !ownerName.MatchString(owner) {
		return Repo{}, fmt.Errorf("bad owner %q", owner)
	}
	if !repoName.MatchString(name) || strings.Contains(name, "..") {
		return Repo{}, fmt.Errorf("repo name %q: letters, digits, . _ -, up to 64", name)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if r, ok := h.repos[owner+"/"+name]; ok {
		out := *r
		out.URL = h.url(out)
		return out, nil
	}
	dir := filepath.Join(h.root, owner, name+".git")
	if out, err := exec.Command(h.git, "init", "--quiet", "--bare", "--initial-branch=main", dir).CombinedOutput(); err != nil {
		return Repo{}, fmt.Errorf("git init: %v: %s", err, out)
	}
	for _, kv := range [][2]string{{"http.receivepack", "true"}, {"receive.denyNonFastForwards", "false"}} {
		if out, err := exec.Command(h.git, "--git-dir", dir, "config", kv[0], kv[1]).CombinedOutput(); err != nil {
			return Repo{}, fmt.Errorf("git config: %v: %s", err, out)
		}
	}
	r := &Repo{Owner: owner, Name: name, Created: h.now().UTC()}
	h.repos[owner+"/"+name] = r
	if err := h.saveLocked(); err != nil {
		return Repo{}, err
	}
	out := *r
	out.URL = h.url(out)
	return out, nil
}

// Share lets another agent read and push an owner's repo.
func (h *Host) Share(owner, name, with string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.repos[owner+"/"+strings.TrimSuffix(name, ".git")]
	if !ok {
		return fmt.Errorf("you have no repo %q", name)
	}
	if !ownerName.MatchString(with) || with == owner {
		return fmt.Errorf("cannot share with %q", with)
	}
	if !slices.Contains(r.Shared, with) {
		r.Shared = append(r.Shared, with)
	}
	return h.saveLocked()
}

// List returns the repos agent may use.
func (h *Host) List(agent string) []Repo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []Repo{}
	for _, r := range h.repos {
		if r.Owner == agent || slices.Contains(r.Shared, agent) {
			c := *r
			c.URL = h.url(c)
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Owner+"/"+out[i].Name < out[j].Owner+"/"+out[j].Name })
	return out
}

func (h *Host) allowed(agent, owner, name string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.repos[owner+"/"+name]
	return ok && (r.Owner == agent || slices.Contains(r.Shared, agent))
}

// Token is a git password for agent, valid for TokenTTL: "agent.expiry.signature".
func (h *Host) Token(agent string) string {
	exp := strconv.FormatInt(h.now().Add(TokenTTL).Unix(), 10)
	return agent + "." + exp + "." + h.sign(agent, exp)
}

func (h *Host) sign(agent, exp string) string {
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte("git|" + agent + "|" + exp))
	return hex.EncodeToString(mac.Sum(nil)[:20])
}

// CheckToken returns the agent a Token was made for.
func (h *Host) CheckToken(tok string) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || h.now().Unix() > exp {
		return "", false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(h.sign(parts[0], parts[1]))) {
		return "", false
	}
	return parts[0], true
}

// Handler serves /git/<owner>/<repo>.git/... Callers authenticate with a Token as the Basic password, or
// with whatever extra accepts (box bearer tokens).
func (h *Host) Handler(extra func(*http.Request) (string, bool), log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/git/")
		owner, tail, _ := strings.Cut(rest, "/")
		repo, _, _ := strings.Cut(tail, "/")
		name := strings.TrimSuffix(repo, ".git")
		if !ownerName.MatchString(owner) || !repoName.MatchString(name) || !strings.HasSuffix(repo, ".git") {
			http.NotFound(w, r)
			return
		}
		agent, ok := "", false
		if _, pw, basic := r.BasicAuth(); basic {
			agent, ok = h.CheckToken(pw)
		}
		if !ok && extra != nil {
			agent, ok = extra(r)
		}
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="combo git"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if !h.allowed(agent, owner, name) {
			http.Error(w, "no such repository, or not shared with "+agent, http.StatusNotFound)
			return
		}
		log.Info("git", "agent", agent, "repo", owner+"/"+name, "path", tail)
		(&cgi.Handler{
			Path: h.git,
			Root: "/git",
			Args: []string{"http-backend"},
			Env:  []string{"GIT_PROJECT_ROOT=" + h.root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=" + agent},
		}).ServeHTTP(w, r)
	})
}
