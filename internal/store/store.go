// Package store keeps the agents' files on the instance: one directory per project, shared by every agent,
// with an append-only log of who did what so any thread can catch up on a project in one call.
//
// Paths are "project/dir/file.ext". Writes never overwrite: a new version gets a new name.
package store

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
	ErrTooLarge = errors.New("too large")
	ErrFull     = errors.New("storage full")
	ErrChecksum = errors.New("checksum mismatch")
	ErrBadPath  = errors.New("bad path")
)

const (
	maxSegments = 12
	maxPathLen  = 300
	logName     = ".log.jsonl"
)

var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Entry describes one file.
type Entry struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Dir      bool      `json:"dir,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
	Type     string    `json:"type,omitempty"`
}

// LogEntry is one line of a project's log.
type LogEntry struct {
	At     time.Time `json:"at"`
	Who    string    `json:"who"`    // agent or agent/thread
	Action string    `json:"action"` // put, import, copy, move, delete, note, task, compute, ...
	Paths  []string  `json:"paths,omitempty"`
	Note   string    `json:"note,omitempty"`
	Bytes  int64     `json:"bytes,omitempty"`
	SHA256 string    `json:"sha256,omitempty"`
}

type Options struct {
	MaxFile int64 // largest single file; default 1 GiB
	MinFree int64 // refuse writes that would leave less free space; default 1 GiB
}

type Store struct {
	root string
	opt  Options
	mu   sync.Mutex // serializes logs and moves
	now  func() time.Time
	// OnChange, if set, is called after every logged change.
	OnChange func(LogEntry)
}

func Open(root string, opt Options) (*Store, error) {
	if opt.MaxFile <= 0 {
		opt.MaxFile = 1 << 30
	}
	if opt.MinFree <= 0 {
		opt.MinFree = 1 << 30
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, err
	}
	abs, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	return &Store{root: abs, opt: opt, now: time.Now}, nil
}

func (s *Store) Root() string { return s.root }

// Clean checks a store path and returns it normalized, with its project.
func Clean(p string) (clean, project string, err error) {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" || len(p) > maxPathLen || strings.ContainsAny(p, "\\\x00") {
		return "", "", fmt.Errorf("%w: %q", ErrBadPath, p)
	}
	segs := strings.Split(p, "/")
	if len(segs) > maxSegments {
		return "", "", fmt.Errorf("%w: more than %d parts", ErrBadPath, maxSegments)
	}
	for _, seg := range segs {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.IndexFunc(seg, unicode.IsControl) >= 0 {
			return "", "", fmt.Errorf("%w: %q (no empty parts, nothing starting with a dot)", ErrBadPath, p)
		}
	}
	if !projectName.MatchString(segs[0]) {
		return "", "", fmt.Errorf("%w: project %q: letters, digits, . _ -", ErrBadPath, segs[0])
	}
	return strings.Join(segs, "/"), segs[0], nil
}

// abs resolves a clean path and makes sure it stays inside the root after symlinks.
func (s *Store) abs(p string, mustExist bool) (string, error) {
	full := filepath.Join(s.root, filepath.FromSlash(p))
	check := full
	if !mustExist {
		// The file may not exist yet: check the deepest existing parent.
		for {
			if _, err := os.Lstat(check); err == nil || check == s.root {
				break
			}
			check = filepath.Dir(check)
		}
	}
	real, err := filepath.EvalSymlinks(check)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrNotFound, p)
		}
		return "", err
	}
	if real != s.root && !strings.HasPrefix(real, s.root+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %s leaves the store", ErrBadPath, p)
	}
	return full, nil
}

// Stat describes a file or directory.
func (s *Store) Stat(p string, withHash bool) (Entry, error) {
	p, _, err := Clean(p)
	if err != nil {
		return Entry{}, err
	}
	full, err := s.abs(p, true)
	if err != nil {
		return Entry{}, err
	}
	fi, err := os.Stat(full)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %s", ErrNotFound, p)
	}
	e := Entry{Path: p, Size: fi.Size(), Modified: fi.ModTime().UTC(), Dir: fi.IsDir()}
	if !e.Dir {
		e.Type = TypeOf(p)
		if withHash {
			e.SHA256, err = hashFile(full)
		}
	}
	return e, err
}

// TypeOf guesses a MIME type from the name.
func TypeOf(p string) string {
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	return "application/octet-stream"
}

func hashFile(full string) (string, error) {
	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Open opens a regular file for reading.
func (s *Store) Open(p string) (*os.File, Entry, error) {
	e, err := s.Stat(p, false)
	if err != nil {
		return nil, e, err
	}
	if e.Dir {
		return nil, e, fmt.Errorf("%w: %s is a folder", ErrBadPath, e.Path)
	}
	full, _ := s.abs(e.Path, true)
	f, err := os.Open(full)
	return f, e, err
}

// List returns what is under prefix ("" lists the projects). With deep, it walks the whole subtree.
func (s *Store) List(prefix string, deep bool) ([]Entry, error) {
	dir := s.root
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		p, _, err := Clean(prefix)
		if err != nil {
			return nil, err
		}
		if dir, err = s.abs(p, true); err != nil {
			return nil, err
		}
		prefix = p
	}
	var out []Entry
	err := filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if full == dir {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(s.root, full)
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		e := Entry{Path: filepath.ToSlash(rel), Size: fi.Size(), Modified: fi.ModTime().UTC(), Dir: d.IsDir()}
		if !e.Dir {
			e.Type = TypeOf(e.Path)
		}
		out = append(out, e)
		if d.IsDir() && !deep {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, prefix)
		}
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// Put stores a new file from r. size is the declared length (-1 when unknown); wantSHA, if set, must match.
// The bytes go to a hidden temp file first and are published with a hard link, so an existing file is
// never replaced and a failed upload leaves nothing behind.
func (s *Store) Put(p string, r io.Reader, size int64, wantSHA string) (Entry, error) {
	p, _, err := Clean(p)
	if err != nil {
		return Entry{}, err
	}
	if size > s.opt.MaxFile {
		return Entry{}, fmt.Errorf("%w: limit is %d MB", ErrTooLarge, s.opt.MaxFile>>20)
	}
	if err := s.room(max(size, 0)); err != nil {
		return Entry{}, err
	}
	full, err := s.abs(p, false)
	if err != nil {
		return Entry{}, err
	}
	if _, err := os.Lstat(full); err == nil {
		return Entry{}, fmt.Errorf("%w: %s (choose a new name; files are never overwritten)", ErrExists, p)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return Entry{}, err
	}
	if _, err := s.abs(p, false); err != nil { // the new parents must not have escaped either
		return Entry{}, err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(full), ".tmp-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return Entry{}, err
	}
	defer os.Remove(tmp)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, s.opt.MaxFile+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Entry{}, err
	}
	if n > s.opt.MaxFile {
		return Entry{}, fmt.Errorf("%w: limit is %d MB", ErrTooLarge, s.opt.MaxFile>>20)
	}
	if size >= 0 && n != size {
		return Entry{}, fmt.Errorf("got %d bytes, expected %d", n, size)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(wantSHA, sum) {
		return Entry{}, fmt.Errorf("%w: got %s", ErrChecksum, sum)
	}
	if err := s.room(0); err != nil {
		return Entry{}, err
	}
	if err := os.Link(tmp, full); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Entry{}, fmt.Errorf("%w: %s", ErrExists, p)
		}
		return Entry{}, err
	}
	return Entry{Path: p, Size: n, Modified: s.now().UTC(), SHA256: sum, Type: TypeOf(p)}, nil
}

func (s *Store) room(need int64) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.root, &st); err != nil {
		return nil
	}
	free := int64(st.Bavail) * int64(st.Bsize)
	if free-need < s.opt.MinFree {
		return fmt.Errorf("%w: %d MB free, %d MB must stay free", ErrFull, free>>20, s.opt.MinFree>>20)
	}
	return nil
}

// Copy copies a file (or a whole folder) to a new path on the server. Bytes never leave the instance.
func (s *Store) Copy(src, dst string) ([]Entry, error) {
	from, err := s.Stat(src, false)
	if err != nil {
		return nil, err
	}
	dst, _, err = Clean(dst)
	if err != nil {
		return nil, err
	}
	if !from.Dir {
		f, _, err := s.Open(from.Path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		e, err := s.Put(dst, f, from.Size, "")
		return []Entry{e}, err
	}
	files, err := s.List(from.Path, true)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, f := range files {
		if f.Dir {
			continue
		}
		got, err := s.Copy(f.Path, dst+strings.TrimPrefix(f.Path, from.Path))
		out = append(out, got...)
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Move renames a file or folder. The destination must not exist.
func (s *Store) Move(src, dst string) error {
	from, err := s.Stat(src, false)
	if err != nil {
		return err
	}
	dst, _, err = Clean(dst)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, _ := s.abs(from.Path, true)
	b, err := s.abs(dst, false)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(b); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, dst)
	}
	if err := os.MkdirAll(filepath.Dir(b), 0o750); err != nil {
		return err
	}
	return os.Rename(a, b)
}

// Delete moves a file or folder into the project's hidden trash, so a mistake can be undone by the owner.
func (s *Store) Delete(p string) error {
	e, err := s.Stat(p, false)
	if err != nil {
		return err
	}
	_, project, _ := Clean(e.Path)
	if e.Path == project {
		return fmt.Errorf("%w: delete files, not whole projects", ErrBadPath)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, _ := s.abs(e.Path, true)
	trash := filepath.Join(s.root, project, ".trash", s.now().UTC().Format("20060102T150405"), filepath.FromSlash(strings.TrimPrefix(e.Path, project+"/")))
	if err := os.MkdirAll(filepath.Dir(trash), 0o750); err != nil {
		return err
	}
	return os.Rename(a, trash)
}

// Log appends to the project's log (and the store-wide one).
func (s *Store) Log(project string, e LogEntry) error {
	if !projectName.MatchString(project) {
		return fmt.Errorf("%w: project %q", ErrBadPath, project)
	}
	if e.At.IsZero() {
		e.At = s.now().UTC()
	}
	line, _ := json.Marshal(e)
	line = append(line, '\n')
	s.mu.Lock()
	err := appendFile(filepath.Join(s.root, project, logName), line, true)
	if err == nil {
		err = appendFile(filepath.Join(s.root, logName), append([]byte(`{"project":"`+project+`",`), line[1:]...), false)
	}
	s.mu.Unlock()
	if err == nil && s.OnChange != nil {
		s.OnChange(e)
	}
	return err
}

func appendFile(path string, line []byte, mkdir bool) error {
	if mkdir {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ReadLog returns the last n entries of a project's log ("" for all projects), newest last, keeping only
// entries whose text contains query (case-insensitive) when query is set.
func (s *Store) ReadLog(project string, n int, query string) ([]map[string]any, error) {
	file := filepath.Join(s.root, logName)
	if project != "" {
		if !projectName.MatchString(project) {
			return nil, fmt.Errorf("%w: project %q", ErrBadPath, project)
		}
		file = filepath.Join(s.root, project, logName)
	}
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return []map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	q := strings.ToLower(query)
	var ring []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if q != "" && !strings.Contains(strings.ToLower(sc.Text()), q) {
			continue
		}
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		ring = append(ring, m)
		if len(ring) > n {
			ring = ring[1:]
		}
	}
	if ring == nil {
		ring = []map[string]any{}
	}
	return ring, sc.Err()
}

// Find returns files whose path contains every word of query (case-insensitive), newest first.
func (s *Store) Find(query string, limit int) ([]Entry, error) {
	all, err := s.List("", true)
	if err != nil {
		return nil, err
	}
	words := strings.Fields(strings.ToLower(query))
	var out []Entry
	for _, e := range all {
		if e.Dir {
			continue
		}
		lp := strings.ToLower(e.Path)
		ok := true
		for _, w := range words {
			if !strings.Contains(lp, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
