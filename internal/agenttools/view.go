package agenttools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ArulGandhi/devcontainer-mcp/internal/boxes"
	"github.com/ArulGandhi/devcontainer-mcp/internal/mcp"
	"github.com/ArulGandhi/devcontainer-mcp/internal/store"
)

const (
	viewMaxPages   = 8
	viewMaxImage   = 5 << 20
	viewMaxOffice  = 64 << 20
	viewBoxWait    = 40 * time.Second
	viewDefaultDPI = 80
)

var (
	viewImageTypes = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}
	viewOffice     = map[string]bool{".doc": true, ".docx": true, ".odt": true, ".rtf": true, ".ppt": true, ".pptx": true, ".odp": true,
		".xls": true, ".xlsx": true, ".ods": true}
)

// renderScript renders PDF pages to JPEGs as the agent's own user, so a hostile PDF only ever reaches
// poppler inside the agent's sandbox. $1 is a file path, or - for the PDF on stdin.
const renderScript = `set -e
f="$1"; first="$2"; last="$3"; dpi="$4"
d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
if [ "$f" = - ]; then cat > "$d/in.pdf"; f="$d/in.pdf"; else case "$f" in "~/"*) f="$HOME/${f#"~/"}";; esac; fi
command -v pdftoppm >/dev/null || { echo "pdftoppm is missing on the server (apt install poppler-utils)" >&2; exit 3; }
n=$(pdfinfo "$f" 2>/dev/null | awk '/^Pages:/{print $2}')
n=${n:-0}
echo "PAGES $n"
[ "$n" -gt 0 ] || exit 0
[ "$last" -le "$n" ] || last=$n
[ "$first" -le "$last" ] || exit 0
pdftoppm -jpeg -jpegopt quality=70 -r "$dpi" -f "$first" -l "$last" "$f" "$d/p"
for p in "$d"/p*.jpg; do [ -e "$p" ] || continue; echo "IMG"; base64 -w0 "$p"; echo; done`

// catScript prints a file of the agent's (in base64), with ~/ meaning its home.
const catScript = `f="$1"; case "$f" in "~/"*) f="$HOME/${f#"~/"}";; esac
s=$(stat -c %s -- "$f") || exit 2
[ "$s" -le "$2" ] || { echo "file is $s bytes, over the limit" >&2; exit 4; }
base64 -w0 -- "$f"`

// convertScript turns Office files into PDFs on a box with LibreOffice.
const convertScript = `set -e
if ! command -v soffice >/dev/null; then
  sudo apt-get -o DPkg::Lock::Timeout=600 update -qq >/dev/null && sudo DEBIAN_FRONTEND=noninteractive apt-get -o DPkg::Lock::Timeout=600 install -y -qq --no-install-recommends \
    libreoffice-writer libreoffice-calc libreoffice-impress fonts-dejavu fonts-liberation >/dev/null
fi
mkdir -p out
HOME=$(pwd) soffice --headless --convert-to pdf --outdir out in/* >&2
ls out`

func (t *T) viewTool(str func(string) map[string]any, integer func(string) map[string]any, obj func(map[string]any, ...string) map[string]any) mcp.Tool {
	return mcp.Tool{Name: "view", Description: "LOOK at a document or image as pictures: PDF, Word, PowerPoint, Excel, OpenDocument, PNG/JPEG. " +
		"Use it to check what a file you made really looks like (layout, tables, charts, fonts) before handing it over, as you would by rendering it yourself. " +
		"path is a store path (report/out.pdf) or a file in your server workspace (~/work/report.pdf). " +
		"PDFs render on the server; Office files are first converted to PDF on one of your boxes (the first time can take a minute or two). " +
		"Returns up to 8 pages per call; ask for more with pages.",
		Annotations: map[string]any{"readOnlyHint": true},
		InputSchema: obj(map[string]any{"path": str("Store path, or ~/... for a file in your server workspace"),
			"pages": str("Pages to show, e.g. 1-4 or 7 (default 1-4)"), "dpi": integer("Resolution, 50-150 (default 80); higher to read small print")}, "path"),
		Call: t.view}
}

func (t *T) view(ctx context.Context, raw json.RawMessage) (mcp.Result, error) {
	a, err := decode[struct {
		Path, Pages, Thread string
		DPI                 int
	}](raw)
	if err != nil {
		return mcp.Result{}, err
	}
	first, last, err := pageRange(a.Pages)
	if err != nil {
		return mcp.Result{}, fmt.Errorf("%w: %v", mcp.ErrInvalidParams, err)
	}
	dpi := a.DPI
	if dpi == 0 {
		dpi = viewDefaultDPI
	}
	dpi = max(50, min(150, dpi))
	run := t.w.Runners[t.agent]
	if run == nil {
		return mcp.Result{}, fmt.Errorf("view is not available on this instance")
	}
	p := strings.TrimSpace(a.Path)
	local := strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "/")
	ext := strings.ToLower(path.Ext(p))

	switch {
	case viewImageTypes[ext] != "":
		data, err := t.viewBytes(ctx, p, local, viewMaxImage)
		if err != nil {
			return mcp.Result{}, err
		}
		return mcp.Result{Text: fmt.Sprintf("%s (%d bytes)", p, len(data)),
			Content: []map[string]any{{"type": "image", "data": base64.StdEncoding.EncodeToString(data), "mimeType": viewImageTypes[ext]}}}, nil
	case ext == ".pdf":
		return t.render(ctx, p, p, local, first, last, dpi)
	case viewOffice[ext]:
		pdf, pending, err := t.officePDF(ctx, p, local)
		if err != nil || pending != "" {
			return mcp.Result{Text: pending}, err
		}
		return t.render(ctx, p, pdf, false, first, last, dpi)
	}
	return mcp.Result{}, fmt.Errorf("%w: view shows PDF, Office documents and images; read %q as text instead", mcp.ErrInvalidParams, p)
}

func pageRange(s string) (int, int, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if s == "" {
		return 1, 4, nil
	}
	lo, hi, isRange := strings.Cut(s, "-")
	a, err := strconv.Atoi(lo)
	if err != nil || a < 1 {
		return 0, 0, fmt.Errorf("pages %q: use 3 or 2-5", s)
	}
	b := a
	if isRange {
		if b, err = strconv.Atoi(hi); err != nil || b < a {
			return 0, 0, fmt.Errorf("pages %q: use 3 or 2-5", s)
		}
	}
	return a, min(b, a+viewMaxPages-1), nil
}

// viewBytes reads a store file, or a file of the agent's own (as the agent).
func (t *T) viewBytes(ctx context.Context, p string, local bool, limit int64) ([]byte, error) {
	if !local {
		f, e, err := t.w.Store.Open(p)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if e.Size > limit {
			return nil, fmt.Errorf("%s is %d MB, over the %d MB limit for view", p, e.Size>>20, limit>>20)
		}
		return io.ReadAll(io.LimitReader(f, limit))
	}
	res, err := t.w.Runners[t.agent].Exec(ctx, nil, "bash", "-c", catScript, "_", p, strconv.FormatInt(limit, 10))
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("can't read %s: %s", p, strings.TrimSpace(res.Stderr))
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
}

// render returns pages of a PDF as images. src is a store path, or (local) the agent's own file.
func (t *T) render(ctx context.Context, shown, src string, local bool, first, last, dpi int) (mcp.Result, error) {
	var stdin io.Reader
	arg := src
	if !local {
		f, e, err := t.w.Store.Open(src)
		if err != nil {
			return mcp.Result{}, err
		}
		defer f.Close()
		if e.Size > viewMaxOffice {
			return mcp.Result{}, fmt.Errorf("%s is %d MB, over the %d MB limit for view", src, e.Size>>20, viewMaxOffice>>20)
		}
		stdin, arg = f, "-"
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, err := t.w.Runners[t.agent].Exec(ctx, stdin, "bash", "-c", renderScript, "_", arg, strconv.Itoa(first), strconv.Itoa(last), strconv.Itoa(dpi))
	if err != nil {
		return mcp.Result{}, err
	}
	if res.ExitCode != 0 {
		return mcp.Result{}, fmt.Errorf("can't render %s: %s", shown, lastLines(res.Stderr, 3))
	}
	if res.Truncated {
		return mcp.Result{}, fmt.Errorf("the pages of %s are too big together; ask for fewer pages or a lower dpi", shown)
	}
	pages := 0
	var imgs []map[string]any
	sc := bufio.NewScanner(strings.NewReader(res.Stdout))
	sc.Buffer(make([]byte, 0, 1<<20), 32<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "PAGES "):
			pages, _ = strconv.Atoi(strings.TrimPrefix(line, "PAGES "))
		case line == "IMG":
			if sc.Scan() {
				imgs = append(imgs, map[string]any{"type": "image", "data": sc.Text(), "mimeType": "image/jpeg"})
			}
		}
	}
	if pages == 0 {
		return mcp.Result{}, fmt.Errorf("%s doesn't look like a readable PDF", shown)
	}
	if len(imgs) == 0 {
		return mcp.Result{Text: fmt.Sprintf("%s has %d pages; page %d doesn't exist.", shown, pages, first)}, nil
	}
	end := first + len(imgs) - 1
	text := fmt.Sprintf("%s: %d page(s); showing %d-%d below.", shown, pages, first, end)
	if end < pages {
		text += fmt.Sprintf(" More: view pages=%d-%d.", end+1, min(pages, end+viewMaxPages))
	}
	return mcp.Result{Text: text, Content: imgs}, nil
}

// officePDF returns a store path of a PDF made from an Office file, converting it on a box the first time.
// pending is set (with no error) when the conversion is still running.
func (t *T) officePDF(ctx context.Context, p string, local bool) (pdf, pending string, err error) {
	src := p
	if local {
		data, err := t.viewBytes(ctx, p, true, viewMaxOffice)
		if err != nil {
			return "", "", err
		}
		src = fmt.Sprintf("views/%s/%s", shortHash(data), path.Base(p))
		if _, err := t.w.PutBytes(t.caller(ctx, ""), src, data); err != nil && !errors.Is(err, store.ErrExists) {
			return "", "", err
		}
	}
	e, err := t.w.Store.Stat(src, true)
	if err != nil {
		return "", "", err
	}
	project, _, _ := strings.Cut(e.Path, "/")
	dir := fmt.Sprintf("%s/previews/%s", project, e.SHA256[:12])
	if got := t.findPDF(dir); got != "" {
		return got, "", nil
	}
	s := t.w.Sched
	if s == nil {
		return "", "", fmt.Errorf("Office files are converted on a box, and this instance has none")
	}
	online := false
	for _, b := range s.Boxes(t.agent) {
		online = online || b.Online
	}
	if !online {
		return "", "", fmt.Errorf("Office files are converted on one of your boxes, and none is online; export a PDF and view that instead")
	}
	// One conversion per file: a repeated view waits for the job already running instead of starting another.
	t.viewMu.Lock()
	job := t.viewJobs[dir]
	if job != "" {
		if tasks, err := s.Job(ctx, t.agent, job, 0); err != nil || len(tasks) == 0 || (tasks[0].State != boxes.Queued && tasks[0].State != boxes.Running) {
			job = ""
		}
	}
	if job == "" {
		job, _, err = s.Submit(t.agent, []boxes.Spec{{Script: convertScript, Label: "view " + path.Base(p), Timeout: 900,
			Inputs: []string{e.Path}, Outputs: []string{"out/*.pdf"}, OutputDir: dir}})
		if err != nil {
			t.viewMu.Unlock()
			return "", "", err
		}
		if t.viewJobs == nil {
			t.viewJobs = map[string]string{}
		}
		t.viewJobs[dir] = job
	}
	t.viewMu.Unlock()
	tasks, err := s.Job(ctx, t.agent, job, viewBoxWait)
	if err != nil {
		return "", "", err
	}
	for _, tk := range tasks {
		switch tk.State {
		case boxes.Queued, boxes.Running:
			return "", fmt.Sprintf("Converting %s to PDF on a box (job %s; the first time installs LibreOffice). Call view again in a minute, or wait(on=[\"job:%s\"]).", p, job, job), nil
		case boxes.Done:
			if tk.ExitCode != 0 {
				return "", "", fmt.Errorf("converting %s failed: %s", p, lastLines(tk.Stderr, 4))
			}
		default:
			return "", "", fmt.Errorf("converting %s: %s %s", p, tk.State, tk.Error)
		}
	}
	if got := t.findPDF(dir); got != "" {
		return got, "", nil
	}
	return "", "", fmt.Errorf("converting %s made no PDF", p)
}

func (t *T) findPDF(dir string) string {
	es, err := t.w.Store.List(dir, true)
	if err != nil {
		return ""
	}
	for _, e := range es {
		if !e.Dir && strings.HasSuffix(strings.ToLower(e.Path), ".pdf") {
			return e.Path
		}
	}
	return ""
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return string(bytes.TrimSpace([]byte(strings.Join(lines, " | "))))
}
