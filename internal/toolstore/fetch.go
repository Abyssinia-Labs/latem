package toolstore

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Bounds on what a broken or hostile server can do: Rust's compiler is about
// 110 MB packed and 400 unpacked.
const (
	sumsLimit     = 1 << 20
	archiveLimit  = 1 << 30
	unpackedLimit = 4 << 30
)

// makers asks the makers' addresses, over HTTPS wherever they send it on to: a
// checksum read over anything less would prove nothing.
var makers = &http.Client{
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("sent on to %s, which is not HTTPS", req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("sent on too many times")
		}
		return nil
	},
}

// do is one request to a maker, whatever it answers.
func (s Store) do(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.address(url), nil)
	if err != nil {
		return nil, err
	}
	client := s.Client
	if client == nil {
		client = makers
	}
	return client.Do(req)
}

func (s Store) get(ctx context.Context, url string) (io.ReadCloser, int64, error) {
	resp, err := s.do(ctx, url)
	if err != nil {
		return nil, 0, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.Body, resp.ContentLength, nil
	case http.StatusNotFound, http.StatusForbidden:
		// Google's storage answers 403 or 404 for a name it does not have.
		_ = resp.Body.Close()
		return nil, 0, fmt.Errorf("%w (%s: %s)", ErrNoVersion, url, resp.Status)
	}
	_ = resp.Body.Close()
	return nil, 0, fmt.Errorf("%s: %s", url, resp.Status)
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// sum reads a's checksum from its maker's file: "<sum>  <file>" lines, or one
// bare sum.
func (s Store) sum(ctx context.Context, a archive) (string, error) {
	body, _, err := s.get(ctx, a.sums)
	if err != nil {
		return "", err
	}
	defer func() { _ = body.Close() }()
	sc := bufio.NewScanner(io.LimitReader(body, sumsLimit))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 || !sha256Pattern.MatchString(f[0]) {
			continue
		}
		if len(f) == 1 || strings.TrimPrefix(f[1], "*") == a.file {
			return strings.ToLower(f[0]), nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s names no checksum for %s", a.sums, a.file)
}

// download fetches a to path, and keeps it only if it is what its maker says.
func (s Store) download(ctx context.Context, w io.Writer, a archive, path string) error {
	want, err := s.sum(ctx, a)
	if err != nil {
		return err
	}
	body, size, err := s.get(ctx, a.url)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	mb := ""
	if size > 0 {
		mb = fmt.Sprintf(" (%d MB)", (size+1<<20-1)>>20)
	}
	_, _ = fmt.Fprintf(w, "downloading %s%s\n", a.url, mb)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600) //nolint:gosec // in a folder place made
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(body, archiveLimit+1))
	if err != nil {
		return fmt.Errorf("downloading %s: %w", a.file, err)
	}
	if n > archiveLimit {
		return fmt.Errorf("%s is larger than any of these are", a.file)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != want {
		return fmt.Errorf("%s is not what its maker published: its SHA-256 is %s, not %s", a.file, got, want)
	}
	return f.Close()
}

// rel is where an archive's entry goes, or "" for one that is left out.
func (a archive) rel(name string) (string, error) {
	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/"), "/")
	if len(parts) <= a.strip {
		return "", nil
	}
	p := strings.Join(parts[a.strip:], "/")
	if a.under != "" {
		rest, ok := strings.CutPrefix(p, a.under+"/")
		if !ok || rest == "manifest.in" {
			return "", nil
		}
		p = rest
	}
	if a.zip && !strings.Contains(p, "/") {
		// Bun's zip is its one program, with no bin folder.
		p = "bin/" + p
	}
	if !filepath.IsLocal(p) {
		return "", fmt.Errorf("it names a path outside itself: %q", name)
	}
	return p, nil
}

// unpack writes an archive's files under dir. os.Root keeps each write
// inside it, through whatever links the archive made before; anything but a
// file, a folder and a link that stays inside is refused.
func unpack(file, dir string, a archive) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	u := &unpacker{root: root}
	if a.zip {
		return u.zip(file, a)
	}
	return u.tar(file, a)
}

type unpacker struct {
	root *os.Root
	size int64
}

func (u *unpacker) tar(file string, a archive) error {
	f, err := os.Open(file) //nolint:gosec // the archive download just wrote
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		p, err := a.rel(h.Name)
		if err != nil {
			return err
		}
		if p == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			err = u.root.MkdirAll(p, 0o755)
		case tar.TypeReg:
			err = u.file(p, h.FileInfo().Mode(), tr)
		case tar.TypeSymlink:
			err = u.link(p, h.Linkname)
		case tar.TypeXGlobalHeader:
		default:
			err = fmt.Errorf("it holds something that is not a file: %q", h.Name)
		}
		if err != nil {
			return err
		}
	}
}

func (u *unpacker) zip(file string, a archive) error {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return err
	}
	defer func() { _ = zr.Close() }()
	for _, zf := range zr.File {
		p, err := a.rel(zf.Name)
		if err != nil {
			return err
		}
		if p == "" || zf.Mode().IsDir() {
			continue
		}
		if !zf.Mode().IsRegular() {
			return fmt.Errorf("it holds something that is not a file: %q", zf.Name)
		}
		in, err := zf.Open()
		if err != nil {
			return err
		}
		err = u.file(p, zf.Mode(), in)
		_ = in.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (u *unpacker) file(p string, mode os.FileMode, r io.Reader) error {
	if err := u.root.MkdirAll(path.Dir(p), 0o755); err != nil {
		return err
	}
	perm := os.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	// Rust's components each bring a README and licences to the same place.
	out, err := u.root.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	n, err := io.Copy(out, io.LimitReader(r, unpackedLimit-u.size+1))
	if err != nil {
		return err
	}
	if u.size += n; u.size > unpackedLimit {
		return errors.New("it unpacks to more than it should")
	}
	return out.Close()
}

func (u *unpacker) link(p, target string) error {
	if path.IsAbs(target) || !filepath.IsLocal(path.Join(path.Dir(p), target)) {
		return fmt.Errorf("it holds a link that leaves it: %q to %q", p, target)
	}
	if err := u.root.MkdirAll(path.Dir(p), 0o755); err != nil {
		return err
	}
	return u.root.Symlink(target, p)
}
