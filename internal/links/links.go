// Package links makes short-lived signed URLs for one file, so a sandbox (Claude's code execution, a
// box, a Kaggle run) can move it with plain curl and the bytes never pass through a model. Ported from
// claude-connectors: GET or PUT /f/<expires>/<signature>/<path>, one method and one path per link.
package links

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
)

const (
	MinMinutes     = 1
	MaxMinutes     = 24 * 60
	DefaultMinutes = 15
	prefix         = "/f/"
)

type Signer struct {
	key  []byte
	base string // public origin, no trailing slash
	now  func() time.Time
}

// NewSigner derives its own key from the instance key, so links can't be confused with other signatures.
func NewSigner(instanceKey []byte, base string) *Signer {
	mac := hmac.New(sha256.New, instanceKey)
	mac.Write([]byte("combo file links v1"))
	return &Signer{key: mac.Sum(nil), base: strings.TrimSuffix(base, "/"), now: time.Now}
}

func (s *Signer) sig(method string, exp int64, path string) string {
	mac := hmac.New(sha256.New, s.key)
	fmt.Fprintf(mac, "%s\n%d\n%s", method, exp, path)
	return hex.EncodeToString(mac.Sum(nil))
}

// Link is a signed URL and how to use it.
type Link struct {
	URL     string    `json:"url"`
	Method  string    `json:"method"`
	Expires time.Time `json:"expires"`
	Curl    string    `json:"curl"`
}

// Make signs a link for method (GET or PUT) on a store path, valid for minutes.
func (s *Signer) Make(method, path string, minutes int) (Link, error) {
	if method != http.MethodGet && method != http.MethodPut {
		return Link{}, errors.New("method must be GET or PUT")
	}
	if minutes == 0 {
		minutes = DefaultMinutes
	}
	if minutes < MinMinutes || minutes > MaxMinutes {
		return Link{}, fmt.Errorf("minutes must be %d to %d", MinMinutes, MaxMinutes)
	}
	clean, _, err := store.Clean(path)
	if err != nil {
		return Link{}, err
	}
	exp := s.now().Add(time.Duration(minutes) * time.Minute).Unix()
	segs := strings.Split(clean, "/")
	for i, seg := range segs {
		segs[i] = strings.ReplaceAll(url.PathEscape(seg), "'", "%27")
	}
	u := fmt.Sprintf("%s%s%d/%s/%s", s.base, prefix, exp, s.sig(method, exp, clean), strings.Join(segs, "/"))
	l := Link{URL: u, Method: method, Expires: time.Unix(exp, 0).UTC()}
	name := segs[len(segs)-1]
	if method == http.MethodGet {
		l.Curl = fmt.Sprintf("curl -fsS -o '%s' '%s'", strings.ReplaceAll(name, "'", ""), u)
	} else {
		l.Curl = fmt.Sprintf(`curl -fsS -T FILE -H "X-Content-SHA256: $(sha256sum FILE | cut -d' ' -f1)" '%s'`, u)
	}
	return l, nil
}

// MakePrefix signs a PUT link for any new file under a folder: uploads go to <URL>/<relative path>.
// Boxes use it to send back outputs whose names aren't known in advance.
func (s *Signer) MakePrefix(folder string, minutes int) (string, error) {
	if minutes < MinMinutes || minutes > MaxMinutes {
		return "", fmt.Errorf("minutes must be %d to %d", MinMinutes, MaxMinutes)
	}
	clean, _, err := store.Clean(folder)
	if err != nil {
		return "", err
	}
	exp := s.now().Add(time.Duration(minutes) * time.Minute).Unix()
	segs := strings.Split(clean, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return fmt.Sprintf("%s/fp/%d/%d/%s/%s", s.base, exp, len(segs), s.sig("PUT-PREFIX", exp, clean+"/"), strings.Join(segs, "/")), nil
}

// Handler serves /f/... from st. onPut is called after a successful upload (to log it).
func (s *Signer) Handler(st *store.Store, onPut func(store.Entry), log *slog.Logger) http.Handler {
	var mu sync.Mutex
	var lastLog time.Time
	var refused int
	forbid := func(w http.ResponseWriter, r *http.Request) {
		// Anyone can send a bad link: log refusals at most once a minute.
		mu.Lock()
		refused++
		if time.Since(lastLog) > time.Minute {
			log.Warn("file link refused", "count", refused, "method", r.Method)
			lastLog, refused = time.Now(), 0
		}
		mu.Unlock()
		http.Error(w, "this link is not valid (expired, wrong method, or altered)", http.StatusForbidden)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fp/") {
			s.servePrefix(w, r, st, onPut, forbid)
			return
		}
		rest := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
		expS, rest, _ := strings.Cut(rest, "/")
		sig, rawPath, _ := strings.Cut(rest, "/")
		path, err := url.PathUnescape(rawPath)
		exp, perr := strconv.ParseInt(expS, 10, 64)
		method := r.Method
		if method == http.MethodHead {
			method = http.MethodGet
		}
		if err != nil || perr != nil || s.now().Unix() > exp || (method != http.MethodGet && method != http.MethodPut) {
			forbid(w, r)
			return
		}
		clean, _, err := store.Clean(path)
		if err != nil || !hmac.Equal([]byte(sig), []byte(s.sig(method, exp, clean))) {
			forbid(w, r)
			return
		}
		if method == http.MethodGet {
			f, e, err := st.Open(clean)
			if err != nil {
				status(w, err)
				return
			}
			defer f.Close()
			w.Header().Set("Content-Type", e.Type)
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename*=UTF-8''%s", url.PathEscape(e.Path[strings.LastIndex(e.Path, "/")+1:])))
			http.ServeContent(w, r, "", e.Modified, f)
			return
		}
		e, err := st.Put(clean, r.Body, r.ContentLength, r.Header.Get("X-Content-SHA256"))
		if err != nil {
			status(w, err)
			return
		}
		if onPut != nil {
			onPut(e)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"path":%q,"bytes":%d,"sha256":%q}`+"\n", e.Path, e.Size, e.SHA256)
	})
}

func status(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, store.ErrExists):
		code = http.StatusConflict
	case errors.Is(err, store.ErrTooLarge):
		code = http.StatusRequestEntityTooLarge
	case errors.Is(err, store.ErrChecksum):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, store.ErrFull):
		code = http.StatusInsufficientStorage
	case errors.Is(err, store.ErrBadPath):
		code = http.StatusBadRequest
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		code = http.StatusRequestEntityTooLarge
	}
	http.Error(w, err.Error(), code)
}

// servePrefix handles PUT /fp/<expires>/<n>/<signature>/<folder of n parts>/<rest>.
func (s *Signer) servePrefix(w http.ResponseWriter, r *http.Request, st *store.Store, onPut func(store.Entry), forbid func(http.ResponseWriter, *http.Request)) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.EscapedPath(), "/fp/"), "/", 4)
	if r.Method != http.MethodPut || len(parts) != 4 {
		forbid(w, r)
		return
	}
	exp, err1 := strconv.ParseInt(parts[0], 10, 64)
	n, err2 := strconv.Atoi(parts[1])
	full, err3 := url.PathUnescape(parts[3])
	if err1 != nil || err2 != nil || err3 != nil || n < 1 || s.now().Unix() > exp {
		forbid(w, r)
		return
	}
	clean, _, err := store.Clean(full)
	segs := strings.Split(clean, "/")
	if err != nil || len(segs) <= n {
		forbid(w, r)
		return
	}
	folder := strings.Join(segs[:n], "/")
	if !hmac.Equal([]byte(parts[2]), []byte(s.sig("PUT-PREFIX", exp, folder+"/"))) {
		forbid(w, r)
		return
	}
	e, err := st.Put(clean, r.Body, r.ContentLength, r.Header.Get("X-Content-SHA256"))
	if err != nil {
		status(w, err)
		return
	}
	if onPut != nil {
		onPut(e)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"path":%q,"bytes":%d,"sha256":%q}`+"\n", e.Path, e.Size, e.SHA256)
}
